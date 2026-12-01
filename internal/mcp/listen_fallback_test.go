package mcp

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	officialmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type closeCountingTransport struct {
	officialmcp.Transport
	closed *atomic.Int32
	opened *atomic.Int32
}

func (t closeCountingTransport) Connect(ctx context.Context) (officialmcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	t.opened.Add(1)
	return &closeCountingConn{Connection: conn, closed: t.closed}, nil
}

type closeCountingConn struct {
	officialmcp.Connection
	closed *atomic.Int32
	// closeGate, when set, makes Close announce itself and wait to be released.
	closeEntered chan struct{}
	closeGate    chan struct{}
	mu           sync.Mutex
	failure      error
}

// Write fails subscriptions/listen the way the streamable HTTP client does when
// a stateful endpoint has no session for the request: the connection is
// poisoned and every later read reports the failure.
func (c *closeCountingConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	if req, ok := msg.(*jsonrpc.Request); ok && req.Method == "subscriptions/listen" {
		err := fmt.Errorf("sending %q: failed to connect (session ID: ): %w", req.Method, officialmcp.ErrSessionMissing)
		c.mu.Lock()
		c.failure = err
		c.mu.Unlock()
		_ = c.Connection.Close()
		return err
	}
	return c.Connection.Write(ctx, msg)
}

func (c *closeCountingConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	c.mu.Lock()
	failure := c.failure
	c.mu.Unlock()
	if failure != nil {
		return nil, failure
	}
	return msg, err
}

func (c *closeCountingConn) Close() error {
	if c.closeGate != nil {
		select {
		case c.closeEntered <- struct{}{}:
		default:
		}
		<-c.closeGate
	}
	c.closed.Add(1)
	return c.Connection.Close()
}

type failingConnectTransport struct{ err error }

func (t failingConnectTransport) Connect(context.Context) (officialmcp.Connection, error) {
	return nil, t.err
}

func newListenTestManager(t *testing.T, factory func(TransportConfig) (officialmcp.Transport, error)) *ServerRuntime {
	t.Helper()
	srv, manager := newListenTestServer(t, factory)
	if err := manager.SetRuntimeActive(true); err != nil {
		t.Fatal(err)
	}
	return srv
}

func newListenTestManagerInactive(t *testing.T, factory func(TransportConfig) (officialmcp.Transport, error)) *ServerRuntime {
	t.Helper()
	srv, _ := newListenTestServer(t, factory)
	return srv
}

func newListenTestServer(t *testing.T, factory func(TransportConfig) (officialmcp.Transport, error)) (*ServerRuntime, *Manager) {
	t.Helper()
	manager := newManager(NewConfigStore(filepath.Join(t.TempDir(), "mcp.json")), nil, factory, false)
	t.Cleanup(func() { _ = manager.Close() })
	if err := manager.AddServer(context.Background(), ServerConfig{
		ID:        "stateful",
		Name:      "stateful",
		Enabled:   true,
		Transport: TransportConfig{Type: TransportStdio, Command: "stateful"},
	}); err != nil {
		t.Fatal(err)
	}
	srv, ok := manager.GetServer("stateful")
	if !ok {
		t.Fatal("server not registered")
	}
	return srv, manager
}

func waitStatus(t *testing.T, srv *ServerRuntime, want ServerStatus) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for srv.Status() != want {
		if time.Now().After(deadline) {
			t.Fatalf("status=%s err=%s, want %s", srv.Status(), srv.LastError(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newPingServer() *officialmcp.Server {
	server := officialmcp.NewServer(&officialmcp.Implementation{Name: "stateful", Version: "1.0"}, nil)
	server.AddTool(&officialmcp.Tool{
		Name:        "ping",
		InputSchema: map[string]any{"type": "object"},
	}, func(context.Context, *officialmcp.CallToolRequest) (*officialmcp.CallToolResult, error) {
		return &officialmcp.CallToolResult{}, nil
	})
	return server
}

func TestIsSubscriptionUnsupported(t *testing.T) {
	cases := map[string]struct {
		err  error
		want bool
	}{
		"closing after rejected listen": {fmt.Errorf("tools/list failed: connection closed: calling %q: client is closing: sending %q: failed to connect (session ID: ): session not found", "tools/list", "subscriptions/listen"), true},
		"session missing":               {fmt.Errorf("opening subscriptions/listen: %w", officialmcp.ErrSessionMissing), true},
		"method not found":              {fmt.Errorf("opening subscriptions/listen: %w", &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound}), true},
		"transient":                     {errors.New("opening subscriptions/listen: Service Unavailable"), false},
		"other phase":                   {fmt.Errorf("discover: %w", officialmcp.ErrSessionMissing), false},
	}
	for name, tc := range cases {
		if got := isSubscriptionUnsupported(tc.err); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

func TestStartFallsBackWhenSubscriptionsListenRejected(t *testing.T) {
	server := newPingServer()
	var calls, opened, closed atomic.Int32
	factory := func(TransportConfig) (officialmcp.Transport, error) {
		calls.Add(1)
		serverTransport, clientTransport := officialmcp.NewInMemoryTransports()
		if _, err := server.Connect(context.Background(), serverTransport, nil); err != nil {
			return nil, err
		}
		return closeCountingTransport{Transport: clientTransport, opened: &opened, closed: &closed}, nil
	}

	srv := newListenTestManager(t, factory)
	waitStatus(t, srv, StatusConnected)

	if got := calls.Load(); got != 2 {
		t.Fatalf("transport factory calls = %d, want 2", got)
	}
	if opened.Load() != 2 || closed.Load() != 1 {
		t.Fatalf("connections opened=%d closed=%d, want 2 opened and the first closed", opened.Load(), closed.Load())
	}
}

func TestStartDoesNotFallBackOnTransientListenError(t *testing.T) {
	var calls atomic.Int32
	factory := func(TransportConfig) (officialmcp.Transport, error) {
		calls.Add(1)
		return failingConnectTransport{err: errors.New("opening subscriptions/listen: Service Unavailable")}, nil
	}

	srv := newListenTestManager(t, factory)
	waitStatus(t, srv, StatusFailed)

	if got := calls.Load(); got != 1 {
		t.Fatalf("transport factory calls = %d, want 1 (no fallback for transient errors)", got)
	}
}

func TestSubscriptionFallbackSkippedWhenStartIsStale(t *testing.T) {
	var calls atomic.Int32
	retryCreating := make(chan struct{})
	releaseRetry := make(chan struct{})
	var retryConnected atomic.Bool
	factory := func(TransportConfig) (officialmcp.Transport, error) {
		if calls.Add(1) == 1 {
			return failingConnectTransport{err: fmt.Errorf("opening subscriptions/listen: %w", officialmcp.ErrSessionMissing)}, nil
		}
		close(retryCreating)
		<-releaseRetry
		return connectFlagTransport{flag: &retryConnected}, nil
	}

	srv := newListenTestManager(t, factory)
	select {
	case <-retryCreating:
	case <-time.After(3 * time.Second):
		t.Fatal("fallback transport was never requested")
	}
	if err := srv.Stop(); err != nil {
		t.Fatal(err)
	}
	close(releaseRetry)
	time.Sleep(200 * time.Millisecond)

	if retryConnected.Load() {
		t.Fatal("fallback connected after the start attempt was stopped")
	}
}

type connectFlagTransport struct{ flag *atomic.Bool }

func (t connectFlagTransport) Connect(context.Context) (officialmcp.Connection, error) {
	t.flag.Store(true)
	return nil, errors.New("unexpected connect")
}

func TestSubscriptionFallbackSkippedWhenCallerCancelsDuringTransportCreation(t *testing.T) {
	var calls atomic.Int32
	retryCreating := make(chan struct{})
	releaseRetry := make(chan struct{})
	var retryConnected atomic.Bool
	factory := func(TransportConfig) (officialmcp.Transport, error) {
		if calls.Add(1) == 1 {
			return failingConnectTransport{err: fmt.Errorf("opening subscriptions/listen: %w", officialmcp.ErrSessionMissing)}, nil
		}
		close(retryCreating)
		<-releaseRetry
		return connectFlagTransport{flag: &retryConnected}, nil
	}

	srv := newListenTestManagerInactive(t, factory)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()

	select {
	case <-retryCreating:
	case <-time.After(3 * time.Second):
		t.Fatal("fallback transport was never requested")
	}
	cancel()
	close(releaseRetry)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Start succeeded after the caller canceled")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return")
	}
	if retryConnected.Load() {
		t.Fatal("fallback connected after the caller canceled")
	}
}

type gatedTransport struct {
	officialmcp.Transport
	release chan struct{}
	entered chan struct{}
}

func (t gatedTransport) Connect(ctx context.Context) (officialmcp.Connection, error) {
	close(t.entered)
	<-t.release
	return t.Transport.Connect(context.WithoutCancel(ctx))
}

func TestStartClosesConnectionOpenedAfterCallerCancels(t *testing.T) {
	server := newPingServer()
	var opened, closed atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	factory := func(TransportConfig) (officialmcp.Transport, error) {
		serverTransport, clientTransport := officialmcp.NewInMemoryTransports()
		if _, err := server.Connect(context.Background(), serverTransport, nil); err != nil {
			return nil, err
		}
		return gatedTransport{
			Transport: closeCountingTransport{Transport: clientTransport, opened: &opened, closed: &closed},
			release:   release,
			entered:   entered,
		}, nil
	}

	srv := newListenTestManagerInactive(t, factory)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()

	<-entered
	cancel()
	if err := <-done; err == nil {
		t.Fatal("Start succeeded after the caller canceled")
	}
	close(release)

	deadline := time.Now().Add(3 * time.Second)
	for opened.Load() == 0 || closed.Load() < opened.Load() {
		if time.Now().After(deadline) {
			t.Fatalf("connection leaked: opened=%d closed=%d", opened.Load(), closed.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartClosesConnectionImmediatelyWhenPeerIsSilent(t *testing.T) {
	var opened, closed atomic.Int32
	factory := func(TransportConfig) (officialmcp.Transport, error) {
		// Nothing serves the other end, so the handshake never gets a reply.
		_, clientTransport := officialmcp.NewInMemoryTransports()
		return closeCountingTransport{Transport: clientTransport, opened: &opened, closed: &closed}, nil
	}

	srv := newListenTestManagerInactive(t, factory)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := srv.Start(ctx); err == nil {
		t.Fatal("Start succeeded against a silent peer")
	}

	deadline := time.Now().Add(3 * time.Second)
	for opened.Load() == 0 || closed.Load() < opened.Load() {
		if time.Now().After(deadline) {
			t.Fatalf("connection leaked: opened=%d closed=%d", opened.Load(), closed.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type slowCloseTransport struct {
	officialmcp.Transport
	entered chan struct{}
	gate    chan struct{}
	closed  *atomic.Int32
}

func (t slowCloseTransport) Connect(ctx context.Context) (officialmcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &closeCountingConn{Connection: conn, closed: t.closed, closeEntered: t.entered, closeGate: t.gate}, nil
}

func TestStartTimeoutDoesNotWaitForSlowConnectionClose(t *testing.T) {
	var closed atomic.Int32
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	factory := func(TransportConfig) (officialmcp.Transport, error) {
		_, clientTransport := officialmcp.NewInMemoryTransports()
		return slowCloseTransport{Transport: clientTransport, entered: entered, gate: gate, closed: &closed}, nil
	}

	srv := newListenTestManagerInactive(t, factory)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("connection Close never started")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Start succeeded against a silent peer")
		}
	case <-time.After(time.Second):
		t.Fatal("Start did not return while Close was blocked")
	}

	close(gate)
	deadline := time.Now().Add(3 * time.Second)
	for closed.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("connection was not closed after Close was released")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
