package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	officialmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type ServerStatus string

const (
	StatusStopped   ServerStatus = "stopped"
	StatusStarting  ServerStatus = "starting"
	StatusConnected ServerStatus = "connected"
	StatusFailed    ServerStatus = "failed"
)

// ServerRuntime represents a running instance of an MCP server connection.
type ServerRuntime struct {
	mu         sync.RWMutex
	cfg        ServerConfig
	status     ServerStatus
	lastError  string
	generation uint64
	cancel     context.CancelFunc
	retired    bool

	client  *officialmcp.Client
	session *officialmcp.ClientSession
	catalog *ToolCatalog

	// Transport constructor hook (allows injecting mock/in-memory transport for tests)
	transportFactory func(cfg TransportConfig) (officialmcp.Transport, error)
	// notificationSyncHook allows lifecycle tests to delay a real list_changed
	// callback after it has captured its originating session.
	notificationSyncHook func(context.Context, uint64, *officialmcp.ClientSession) error
}

type startReservation struct {
	generation      uint64
	lifecycleCtx    context.Context
	cancelLifecycle context.CancelFunc
	transportCfg    TransportConfig
}

func NewServerRuntime(cfg ServerConfig) *ServerRuntime {
	return NewServerRuntimeWithFactory(cfg, nil)
}

func NewServerRuntimeWithFactory(cfg ServerConfig, factory func(cfg TransportConfig) (officialmcp.Transport, error)) *ServerRuntime {
	if cfg.Tools == nil {
		cfg.Tools = make(map[string]ToolPolicy)
	}
	return &ServerRuntime{
		cfg:              cfg,
		status:           StatusStopped,
		catalog:          NewToolCatalog(),
		transportFactory: factory,
	}
}

func (s *ServerRuntime) ID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.ID
}

func (s *ServerRuntime) Name() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Name
}

func (s *ServerRuntime) Config() ServerConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	copied := s.cfg
	copied.Tools = maps.Clone(s.cfg.Tools)
	if copied.Tools == nil {
		copied.Tools = make(map[string]ToolPolicy)
	}
	return copied
}

func (s *ServerRuntime) Status() ServerStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.status
}

func (s *ServerRuntime) LastError() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastError
}

func (s *ServerRuntime) IsEnabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Enabled
}

func (s *ServerRuntime) IsAvailable() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.retired && s.cfg.Enabled && s.status == StatusConnected && s.session != nil
}

func (s *ServerRuntime) Catalog() *ToolCatalog {
	return s.catalog
}

func (s *ServerRuntime) IsToolEnabled(remoteName string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.retired || !s.cfg.Enabled {
		return false
	}
	item, ok := s.catalog.Get(remoteName)
	if !ok {
		return false
	}
	return item.Enabled
}

// reserveStart claims a generation before any asynchronous startup work is queued.
// Any subsequent Stop/Restart/SetEnabled/Retire advances the generation and makes
// this reservation stale before it can touch a transport or replace a newer session.
func (s *ServerRuntime) reserveStart() (*startReservation, error) {
	s.mu.Lock()
	if s.retired {
		s.mu.Unlock()
		return nil, errors.New("server runtime has been retired")
	}
	if !s.cfg.Enabled {
		s.status = StatusStopped
		s.mu.Unlock()
		return nil, nil
	}

	s.generation++
	gen := s.generation
	s.status = StatusStarting
	s.lastError = ""

	oldSession := s.session
	s.session = nil
	s.client = nil
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}

	lifecycleCtx, cancelLifecycle := context.WithCancel(context.Background())
	s.cancel = cancelLifecycle
	transportCfg := s.cfg.Transport
	s.mu.Unlock()

	if oldSession != nil {
		go func(sess *officialmcp.ClientSession) { _ = sess.Close() }(oldSession)
	}

	return &startReservation{
		generation:      gen,
		lifecycleCtx:    lifecycleCtx,
		cancelLifecycle: cancelLifecycle,
		transportCfg:    transportCfg,
	}, nil
}

func (s *ServerRuntime) isStartReservationCurrent(gen uint64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.retired && s.cfg.Enabled && s.generation == gen
}

// startReservedAsync executes a previously claimed startup reservation in the
// background. The synchronous preflight is intentional: if persistence or another
// caller delayed submission until a newer lifecycle operation already won, no stale
// goroutine is queued at all. runReservedStart still re-checks generation after spawn.
func (s *ServerRuntime) startReservedAsync(reservation *startReservation) {
	if reservation == nil {
		return
	}
	if !s.isStartReservationCurrent(reservation.generation) {
		reservation.cancelLifecycle()
		return
	}

	go func(r *startReservation) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = s.runReservedStart(ctx, r)
	}(reservation)
}

// StartAsync reserves startup ownership synchronously, then performs the MCP handshake
// in the background. Reserving before spawning prevents queued startup work from
// arriving late and superseding a newer explicit lifecycle operation.
func (s *ServerRuntime) StartAsync() {
	reservation, err := s.reserveStart()
	if err != nil || reservation == nil {
		return
	}
	s.startReservedAsync(reservation)
}

// Retire permanently revokes this runtime's ownership. A retired runtime can
// never be started again, which prevents an AddServer startup goroutine from
// resurrecting a server after RemoveServer/UpdateServer detached it.
func (s *ServerRuntime) Retire() {
	s.mu.Lock()
	if s.retired {
		s.mu.Unlock()
		return
	}
	s.retired = true
	s.cfg.Enabled = false
	s.generation++
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.status = StatusStopped
	session := s.session
	s.session = nil
	s.client = nil
	s.mu.Unlock()

	if session != nil {
		go func() { _ = session.Close() }()
	}
}

// Start connects to the MCP server, initializes protocol, and syncs the tool catalog.
// Uses generation reservations and a decoupled lifecycle context to ensure long-lived
// streaming connections survive short-lived startup/RPC request contexts while stale
// startup attempts cannot supersede newer lifecycle operations.
func (s *ServerRuntime) Start(ctx context.Context) error {
	reservation, err := s.reserveStart()
	if err != nil {
		return err
	}
	if reservation == nil {
		return nil
	}
	return s.runReservedStart(ctx, reservation)
}

func (s *ServerRuntime) runReservedStart(ctx context.Context, reservation *startReservation) error {
	if reservation == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	gen := reservation.generation
	cancelLifecycle := reservation.cancelLifecycle

	// A queued asynchronous start may have been superseded before its goroutine ran.
	// Check before constructing the transport so stale work cannot spawn a stdio process.
	if !s.isStartReservationCurrent(gen) {
		cancelLifecycle()
		return errors.New("server start was aborted or superseded")
	}

	transport, err := s.createTransport(reservation.transportCfg)
	if err != nil {
		cancelLifecycle()
		s.mu.Lock()
		if s.generation == gen && !s.retired {
			s.status = StatusFailed
			s.lastError = err.Error()
		}
		s.mu.Unlock()
		return fmt.Errorf("transport creation failed: %w", err)
	}

	// A test/custom transport factory may itself block. Re-check after it returns
	// and before Connect can start a process or network session.
	if !s.isStartReservationCurrent(gen) {
		cancelLifecycle()
		return errors.New("server start was aborted or superseded")
	}

	impl := &officialmcp.Implementation{
		Name:    "FrostAgent",
		Version: "0.1.0",
	}
	client := officialmcp.NewClient(impl, &officialmcp.ClientOptions{
		ToolListChangedHandler: func(changedCtx context.Context, req *officialmcp.ToolListChangedRequest) {
			notifiedSession, ok := req.GetSession().(*officialmcp.ClientSession)
			if !ok || notifiedSession == nil {
				return
			}
			go func() {
				syncCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				syncNotification := s.syncCatalogForNotification
				if s.notificationSyncHook != nil {
					syncNotification = s.notificationSyncHook
				}
				_ = syncNotification(syncCtx, gen, notifiedSession)
			}()
		},
	})

	type connResult struct {
		session *officialmcp.ClientSession
		err     error
	}
	failStart := func(msg string) {
		cancelLifecycle()
		s.mu.Lock()
		if s.generation == gen && !s.retired {
			s.status = StatusFailed
			s.lastError = msg
		}
		s.mu.Unlock()
	}
	startStale := func() bool {
		return !s.isStartReservationCurrent(gen) || reservation.lifecycleCtx.Err() != nil || ctx.Err() != nil
	}

	// Attempt 0 registers the list-changed handler, which makes the SDK open a
	// SEP-2575 subscriptions/listen stream. Some stateful servers (e.g. GitHub's
	// MCP endpoint) reject that stream and tear the connection down, either
	// during Connect or on the first request. Attempt 1 retries once with a fresh
	// transport and no handlers; the catalog is then only synced at connect time.
	var (
		session  *officialmcp.ClientSession
		toolsRes *officialmcp.ListToolsResult
	)
	for attempt := 0; ; attempt++ {
		attemptClient, attemptTransport := client, transport
		if attempt > 0 {
			// The retry must not start a process for a stopped or superseded attempt.
			if startStale() {
				failStart("server start was aborted or superseded")
				return errors.New("server start was aborted or superseded")
			}
			attemptClient = officialmcp.NewClient(impl, nil)
			var terr error
			attemptTransport, terr = s.createTransport(reservation.transportCfg)
			if terr != nil {
				failStart(terr.Error())
				return fmt.Errorf("transport creation failed: %w", terr)
			}
			// createTransport may block; re-check before Connect can start a process.
			if startStale() {
				failStart("server start was aborted or superseded")
				return errors.New("server start was aborted or superseded")
			}
		}

		tracked := &connTrackingTransport{Transport: attemptTransport}
		connCh := make(chan connResult, 1)
		go func() {
			sess, err := attemptClient.Connect(reservation.lifecycleCtx, tracked, nil)
			connCh <- connResult{session: sess, err: err}
		}()

		select {
		case <-ctx.Done():
			// Close the raw connection now so a handshake blocked on a silent
			// peer unblocks, and so a connection opened after this point is
			// closed on arrival. The handshake goroutine may still finish after
			// we return; it must not leave a session behind with no owner.
			// Closing can block (a stdio child may take seconds to exit), so
			// hand it to the background and let the caller's timeout return.
			if conn := tracked.detach(); conn != nil {
				go func() { _ = conn.Close() }()
			}
			go func() {
				res := <-connCh
				if res.session != nil {
					_ = res.session.Close()
				}
				tracked.closeConn()
			}()
			failStart(fmt.Sprintf("mcp connect timed out: %v", ctx.Err()))
			return fmt.Errorf("mcp connect timed out: %w", ctx.Err())
		case res := <-connCh:
			if res.err != nil {
				// The SDK drops its session when Connect fails, so release the
				// connection it may have left open.
				tracked.closeConn()
				if attempt == 0 && isSubscriptionUnsupported(res.err) {
					continue
				}
				failStart(fmt.Sprintf("mcp connect failed: %v", res.err))
				return fmt.Errorf("mcp connect failed: %w", res.err)
			}
			session = res.session
		}

		// Initial catalog sync (guarded by caller's ctx)
		var err error
		toolsRes, err = session.ListTools(ctx, nil)
		if err != nil {
			_ = session.Close()
			if attempt == 0 && isSubscriptionUnsupported(err) {
				continue
			}
			failStart(fmt.Sprintf("tools/list failed: %v", err))
			return fmt.Errorf("tools/list failed: %w", err)
		}
		client = attemptClient
		break
	}

	s.mu.Lock()
	// Re-check generation, ownership, and enabled flag; abort if Stop/Retire or
	// a newer Restart superseded this reserved start in the meantime.
	if s.generation != gen || s.retired || !s.cfg.Enabled {
		s.mu.Unlock()
		_ = session.Close()
		cancelLifecycle()
		return errors.New("server start was aborted or superseded")
	}

	// Publish with live policies while the startup generation is protected by s.mu.
	s.catalog.UpdateRemote(toolsRes.Tools, s.cfg.Tools)
	s.client = client
	s.session = session
	s.status = StatusConnected
	s.lastError = ""
	s.mu.Unlock()

	// Launch background watcher to detect server process termination or connection drop
	go func(g uint64, sess *officialmcp.ClientSession) {
		waitErr := sess.Wait()
		s.handleTermination(g, sess, waitErr)
	}(gen, session)

	return nil
}

func (s *ServerRuntime) handleTermination(gen uint64, sess *officialmcp.ClientSession, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.retired && s.generation == gen && s.session == sess {
		s.status = StatusFailed
		if err != nil && !errors.Is(err, context.Canceled) {
			s.lastError = fmt.Sprintf("server process or connection terminated: %v", err)
		} else {
			s.lastError = "server connection closed unexpectedly"
		}
		s.session = nil
	}
}

func (s *ServerRuntime) Stop() error {
	s.mu.Lock()
	s.generation++
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	s.status = StatusStopped
	session := s.session
	s.session = nil
	s.client = nil
	s.mu.Unlock()

	if session != nil {
		return session.Close()
	}
	return nil
}

func (s *ServerRuntime) Restart(ctx context.Context) error {
	_ = s.Stop()
	return s.Start(ctx)
}

func (s *ServerRuntime) SyncCatalog(ctx context.Context) error {
	s.mu.RLock()
	status := s.status
	session := s.session
	generation := s.generation
	enabled := s.cfg.Enabled
	retired := s.retired
	s.mu.RUnlock()

	if retired {
		return errors.New("cannot sync catalog: server runtime has been retired")
	}
	if !enabled {
		return errors.New("cannot sync catalog: server is disabled")
	}

	// If server failed or disconnected, trigger true reconnect/restart
	if status != StatusConnected || session == nil {
		return s.Restart(ctx)
	}

	return s.refreshCatalog(ctx, generation, session)
}

// syncCatalogForNotification refreshes only the connection that emitted the
// notification. Unlike an explicit management sync, it must never reconnect:
// Stop, Restart, or instance deactivation advances the generation and makes
// delayed work from the previous session stale.
func (s *ServerRuntime) syncCatalogForNotification(ctx context.Context, generation uint64, session *officialmcp.ClientSession) error {
	s.mu.RLock()
	current := s.isCurrentSessionLocked(generation, session)
	s.mu.RUnlock()
	if !current {
		return errors.New("tool catalog notification belongs to a stale session")
	}

	return s.refreshCatalog(ctx, generation, session)
}

func (s *ServerRuntime) isCurrentSessionLocked(generation uint64, session *officialmcp.ClientSession) bool {
	return !s.retired && s.cfg.Enabled && s.status == StatusConnected &&
		s.generation == generation && s.session == session && session != nil
}

func (s *ServerRuntime) refreshCatalog(ctx context.Context, generation uint64, session *officialmcp.ClientSession) error {
	toolsRes, err := session.ListTools(ctx, nil)

	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.isCurrentSessionLocked(generation, session)
	if err != nil {
		if current {
			s.lastError = fmt.Sprintf("sync catalog failed: %v", err)
		}
		return err
	}
	if !current {
		return errors.New("tool catalog sync was superseded")
	}
	// A tool policy may have changed while ListTools was in flight.
	s.catalog.UpdateRemote(toolsRes.Tools, s.cfg.Tools)
	return nil
}

func (s *ServerRuntime) SetEnabled(ctx context.Context, enabled bool) error {
	return s.SetEnabledForRuntime(ctx, enabled, true)
}

// SetEnabledForRuntime updates the desired persisted state while allowing an
// inactive owning instance to keep the connection stopped.
func (s *ServerRuntime) SetEnabledForRuntime(ctx context.Context, enabled, runtimeActive bool) error {
	s.mu.Lock()
	if s.retired {
		s.mu.Unlock()
		return errors.New("server runtime has been retired")
	}
	if s.cfg.Enabled == enabled {
		if !enabled && s.status == StatusStopped {
			s.mu.Unlock()
			return nil
		}
		if enabled && runtimeActive && (s.status == StatusStarting || s.status == StatusConnected) {
			s.mu.Unlock()
			return nil
		}
	}
	s.cfg.Enabled = enabled
	s.mu.Unlock()

	if enabled && runtimeActive {
		if ctx == nil {
			ctx = context.Background()
		}
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
		}
		return s.Start(ctx)
	}
	return s.Stop()
}

func (s *ServerRuntime) SetToolEnabled(remoteName string, enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retired {
		return
	}
	if s.cfg.Tools == nil {
		s.cfg.Tools = make(map[string]ToolPolicy)
	}
	s.cfg.Tools[remoteName] = ToolPolicy{Enabled: enabled}
	s.catalog.SetPolicy(remoteName, enabled)
}

func (s *ServerRuntime) CallTool(ctx context.Context, remoteName string, args string) (string, error) {
	return s.callTool(ctx, remoteName, args, false)
}

func (s *ServerRuntime) callTool(ctx context.Context, remoteName, args string, readOnly bool) (string, error) {
	return s.callBoundTool(ctx, remoteName, args, readOnly, nil)
}

// admitTool is the last admission point before the RPC. Never resolve the
// name to another server, session or catalog entry on behalf of an old call.
func (s *ServerRuntime) admitTool(remoteName string, readOnly bool, binding *runtimeBinding) (*officialmcp.ClientSession, string, string, string) {
	if binding != nil {
		m := binding.manager
		m.mu.RLock()
		defer m.mu.RUnlock()
		if m.closed || !m.active || m.servers[binding.target.ServerID] != s {
			return nil, binding.target.ServerID, "MCP 工具调用失败：服务器已禁用或已替换", "请从当前提供的工具中选择"
		}
		if _, reserved := m.builtinNames[binding.name]; reserved || m.exposedToTarget[binding.name] != binding.target {
			return nil, binding.target.ServerID, "MCP 工具调用失败：工具已替换", "请从当前提供的工具中选择"
		}
	}
	// Admit the call against the live policy and catalog for the session it will use.
	s.mu.RLock()
	serverID, session := s.cfg.ID, s.session
	item, exists := s.catalog.Get(remoteName)
	policy, configured := s.cfg.Tools[remoteName]
	var rejection, detail string
	switch {
	case s.retired || !s.cfg.Enabled:
		rejection, detail = "MCP 工具调用失败：服务器已禁用", "请改用其他工具，或等待管理员启用服务器"
	case !exists:
		rejection, detail = "MCP 工具调用失败：工具未找到", "请从当前提供的工具中选择"
	case !item.Enabled || (configured && !policy.Enabled):
		rejection, detail = "MCP 工具调用失败：工具已禁用", "请改用其他工具，或等待管理员启用该工具"
	case binding != nil && (binding.generation != s.generation || binding.revision != item.revision):
		rejection, detail = "MCP 工具调用失败：工具已更新", "请从当前提供的工具中选择"
	case readOnly && !item.ReadOnly:
		rejection = "MCP 工具已撤销只读能力"
	case s.status != StatusConnected || session == nil:
		rejection, detail = "MCP 工具调用失败：服务器未连接", "请改用其他工具，或等待服务器恢复连接"
	}
	s.mu.RUnlock()
	return session, serverID, rejection, detail
}

func (s *ServerRuntime) callBoundTool(ctx context.Context, remoteName, args string, readOnly bool, binding *runtimeBinding) (string, error) {
	fail := func(summary string, kind core.ToolFailureKind, detail string, err error) (string, error) {
		if readOnly {
			// Failures in background tasks have their own run status. Do not
			// send tool errors (which may include connector secrets) to a chat.
			return "", errors.New(summary)
		}
		return reportToolError(ctx, summary, core.NewToolFailure(kind, detail, err)), nil
	}
	var argMap map[string]any
	var parseErr error
	if args != "" && args != "{}" {
		var rawArgs json.RawMessage
		parseErr = json.Unmarshal([]byte(args), &rawArgs)
		if parseErr == nil {
			decoder := json.NewDecoder(strings.NewReader(args))
			decoder.UseNumber()
			parseErr = decoder.Decode(&argMap)
		}
	}
	if argMap == nil {
		argMap = map[string]any{}
	}

	callParams := &officialmcp.CallToolParams{
		Name:      remoteName,
		Arguments: argMap,
	}

	session, serverID, rejection, detail := s.admitTool(remoteName, readOnly, binding)
	if rejection != "" {
		return fail(rejection, core.ToolUnavailable, detail, fmt.Errorf("server=%s tool=%s", serverID, remoteName))
	}
	if parseErr != nil {
		return fail("MCP 工具调用失败：参数 JSON 解析失败", core.ToolInvalidArguments, "请按工具参数定义提供有效的 JSON 对象", parseErr)
	}

	result, err := session.CallTool(ctx, callParams)
	if err != nil {
		kind := core.ToolUnknownOutcome
		var transportErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) ||
			(errors.As(err, &transportErr) && transportErr.Timeout()) {
			kind = core.ToolTimeout
		}
		return fail("MCP 工具执行失败", kind, "服务器调用失败，请先确认操作是否已生效，再决定是否重试", fmt.Errorf("server=%s tool=%s: %w", serverID, remoteName, err))
	}
	if readOnly && (result == nil || result.IsError) {
		return "", errors.New("MCP 工具返回错误或空响应")
	}
	if data, marshalErr := json.Marshal(result); marshalErr == nil {
		core.CaptureRawToolResult(ctx, string(data))
	}

	if result != nil && result.IsError {
		return fail("MCP 工具执行失败", core.ToolUnknownOutcome, "服务器报告操作失败，请核对参数及操作状态后再决定是否重试", errors.New(FormatToolResult(result)))
	}
	return FormatToolResult(result), nil
}

func reportToolError(ctx context.Context, summary string, err error) string {
	core.RestrictToolHistory(ctx)
	return runtimescope.FromContext(ctx).Log().ReportToolError(logs.TOOL, summary, err)
}

func (s *ServerRuntime) createTransport(cfg TransportConfig) (officialmcp.Transport, error) {
	if s.transportFactory != nil {
		return s.transportFactory(cfg)
	}
	return CreateTransport(cfg)
}

// connTrackingTransport remembers the connection it produced so a connect that
// fails after the transport is established can still release it.
type connTrackingTransport struct {
	officialmcp.Transport
	mu     sync.Mutex
	conn   officialmcp.Connection
	closed bool
}

func (t *connTrackingTransport) Connect(ctx context.Context) (officialmcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return conn, err
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		_ = conn.Close()
		return nil, context.Canceled
	}
	t.conn = conn
	t.mu.Unlock()
	return conn, nil
}

// detach marks the transport closed and takes ownership of its current
// connection, if any, without closing it. Connections opened later are closed
// on arrival.
func (t *connTrackingTransport) detach() officialmcp.Connection {
	t.mu.Lock()
	defer t.mu.Unlock()
	conn := t.conn
	t.conn = nil
	t.closed = true
	return conn
}

func (t *connTrackingTransport) closeConn() {
	if conn := t.detach(); conn != nil {
		_ = conn.Close()
	}
}

// isSubscriptionUnsupported reports whether err means the server cannot serve
// the subscriptions/listen stream (session missing or method not found), as
// opposed to a transient failure such as HTTP 503 or a network timeout.
func isSubscriptionUnsupported(err error) bool {
	if !strings.Contains(err.Error(), "subscriptions/listen") {
		return false
	}
	if errors.Is(err, officialmcp.ErrSessionMissing) || strings.Contains(err.Error(), "session not found") {
		return true
	}
	var rpcErr *jsonrpc.Error
	return errors.As(err, &rpcErr) && rpcErr.Code == jsonrpc.CodeMethodNotFound
}
