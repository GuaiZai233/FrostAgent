package codeinterpreter

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
)

var bearerTokenPattern = regexp.MustCompile(`(?i)bearer\s+[a-zA-Z0-9_\-\.\:\=\+\/]+`)

const (
	// maxResponseBodyBytes bounds gateway response bodies. Sized to 16 MiB to safely
	// accommodate up to 1 MiB per stream (Worker limit) under worst-case JSON control
	// character escaping (e.g. control char expansion => ~12 MiB total).
	maxResponseBodyBytes = 16 << 20 // 16 MiB
	maxErrorBodyBytes    = 4096     // 4 KiB limit on error bodies
	httpTimeoutEnvelope  = 10 * time.Second
)

// Default fixed project namespace UUID bytes (RFC 4122 namespace).
// Used as the seed for deterministic UUIDv5 derivation.
var defaultProjectNamespace = [16]byte{
	0x9b, 0x98, 0x6a, 0x76, 0x6c, 0x17, 0x48, 0xf8,
	0xb3, 0xd4, 0x72, 0x2a, 0x46, 0x69, 0xf9, 0x39,
}

// Client implements sandbox.Backend via the code-interpreter Gateway HTTP API.
type Client struct {
	baseURL          string
	authToken        string
	sessionNamespace string
	allowNetwork     bool
	owner            string
	networkPolicy    func() bool
	httpClient       *http.Client
	projectNamespace [16]byte
	logger           *logs.Store
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient overrides the default HTTP client (useful for testing with httptest).
func WithHTTPClient(client *http.Client) Option {
	return func(c *Client) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// WithProjectNamespace sets a custom fixed project namespace UUID.
func WithProjectNamespace(ns [16]byte) Option {
	return func(c *Client) {
		c.projectNamespace = ns
	}
}

// WithLogger routes sandbox audit metadata to the owning instance log store.
func WithLogger(logger *logs.Store) Option {
	return func(c *Client) { c.logger = logger }
}

// WithNetworkPolicy makes the client read the network switch live instead of from
// the configuration snapshot it was built with. Every command re-reads it after
// provisioning, so a client created before the switch changed cannot keep
// provisioning public workers once access has been revoked.
func WithNetworkPolicy(allow func() bool) Option {
	return func(c *Client) { c.networkPolicy = allow }
}

// New creates a new code-interpreter sandbox Backend client.
func New(cfg sandbox.Config, opts ...Option) *Client {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")

	c := &Client{
		baseURL:          baseURL,
		authToken:        cfg.AuthToken,
		sessionNamespace: cfg.SessionNamespace,
		allowNetwork:     cfg.AllowNetwork,
		owner:            cfg.Owner(),
		httpClient: &http.Client{
			Timeout: cfg.ClientTimeout,
		},
		projectNamespace: defaultProjectNamespace,
	}

	for _, opt := range opts {
		opt(c)
	}

	return c
}

// doGatewayRequest guards only destination-bound requests. Apply the check at
// RoundTrip so redirects pass admission too and the shared HTTP client stays
// unchanged. A request that has already entered the transport can finish.
func (c *Client) doGatewayRequest(req *http.Request) (*http.Response, error) {
	check := sandbox.GatewayRequestGuard(req.Context())
	if check == nil {
		return c.httpClient.Do(req)
	}
	client := *c.httpClient
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = guardedGatewayTransport{transport: transport, check: check}
	return client.Do(req)
}

type guardedGatewayTransport struct {
	transport http.RoundTripper
	check     func() error
}

func (t guardedGatewayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	err := t.check()
	if err == nil {
		err = req.Context().Err()
	}
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return t.transport.RoundTrip(req)
}

// SessionIDToUUID derives a deterministic RFC4122 v5 UUID from the FrostAgent session ID
// and configured session namespace.
func (c *Client) SessionIDToUUID(sessionID string) string {
	// fixed project namespace + SANDBOX_SESSION_NAMESPACE + "\x00" + SessionID
	// -> SHA-1 namespace UUID -> RFC4122 version/variant bits -> UUID string
	h := sha1.New()
	h.Write(c.projectNamespace[:])
	h.Write([]byte(c.sessionNamespace))
	h.Write([]byte{0x00})
	h.Write([]byte(sessionID))
	sum := h.Sum(nil)

	// RFC 4122 UUIDv5 bits
	sum[6] = (sum[6] & 0x0f) | 0x50 // version 5
	sum[8] = (sum[8] & 0x3f) | 0x80 // variant RFC 4122

	return fmt.Sprintf(
		"%08x-%04x-%04x-%04x-%012x",
		sum[0:4],
		sum[4:6],
		sum[6:8],
		sum[8:10],
		sum[10:16],
	)
}

// Health checks if the code-interpreter gateway is reachable and authenticated.
func (c *Client) Health(ctx context.Context) error {
	statusURL, err := url.Parse(c.baseURL + "/api/v1/status")
	if err != nil {
		return fmt.Errorf("invalid status URL: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, statusURL.String(), nil)
	if err != nil {
		return fmt.Errorf("failed to build health request: %w", err)
	}
	req.Header.Set("X-Auth-Token", c.authToken)

	resp, err := c.doGatewayRequest(req)
	if err != nil {
		return fmt.Errorf("sandbox gateway health check failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody := readBoundedString(resp.Body, maxErrorBodyBytes)
		return fmt.Errorf("sandbox gateway status check returned HTTP %d: %s", resp.StatusCode, sanitizeError(errBody, c.authToken))
	}

	return nil
}

// Release terminates and cleans up the worker instance for the session.
func (c *Client) Release(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("cannot release sandbox without sessionID")
	}

	userUUID := c.SessionIDToUUID(sessionID)
	entry, done := c.acquireSession(userUUID)
	defer done()
	entry.mu.Lock()
	defer entry.mu.Unlock()
	releaseURL, err := url.Parse(c.baseURL + "/api/v1/release")
	if err != nil {
		return fmt.Errorf("invalid release URL: %w", err)
	}
	q := releaseURL.Query()
	q.Set("user_uuid", userUUID)
	releaseURL.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, releaseURL.String(), nil)
	if err != nil {
		return fmt.Errorf("failed to build release request: %w", err)
	}
	req.Header.Set("X-Auth-Token", c.authToken)

	resp, err := c.doGatewayRequest(req)
	if err != nil {
		return fmt.Errorf("sandbox gateway release request failed: %w", err)
	}
	defer resp.Body.Close()

	// 204 No Content -> success
	// 404 Not Found specifically for "no active session" -> idempotent success
	// Generic 404s (e.g. wrong base URL or reverse proxy 404) and HTTP 200 are rejected.
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}

	errBody := readBoundedString(resp.Body, maxErrorBodyBytes)
	if resp.StatusCode == http.StatusNotFound {
		lowerErr := strings.ToLower(errBody)
		if strings.Contains(lowerErr, "no active session") || strings.Contains(lowerErr, "session not found") {
			return nil
		}
		return fmt.Errorf("sandbox gateway release returned unexpected 404 (endpoint or route not found): %s", sanitizeError(errBody, c.authToken))
	}

	return fmt.Errorf("sandbox gateway release returned HTTP %d: %s", resp.StatusCode, sanitizeError(errBody, c.authToken))
}

// sessionProfile is the gateway profile FrostAgent sessions use; the network
// policy is scoped to it so other gateway tenants are never affected.
const sessionProfile = "minimal"

const (
	networkModePublic   = "public"
	networkModeIsolated = "isolated"
)

type gatewaySessionRequest struct {
	UserUUID string `json:"user_uuid"`
	Profile  string `json:"profile"`
	Network  string `json:"network"`
	Owner    string `json:"owner"`
}

func (c *Client) allowsNetwork() bool {
	if c.networkPolicy != nil {
		return c.networkPolicy()
	}
	return c.allowNetwork
}

func (c *Client) currentNetworkMode() string {
	if c.allowsNetwork() {
		return networkModePublic
	}
	return networkModeIsolated
}

// sessionEntry serializes provisioning and release of one gateway session.
type sessionEntry struct {
	mu   sync.Mutex
	refs int
}

// sessionRegistry is shared by every client in the process so that clients built
// for different instances or configuration generations coordinate on the same
// gateway session.
var sessionRegistry = struct {
	mu      sync.Mutex
	entries map[string]*sessionEntry
}{entries: map[string]*sessionEntry{}}

func (c *Client) sessionKey(userUUID string) string { return c.baseURL + "|" + userUUID }

// acquireSession returns the shared entry for the session. The returned function
// must be called once the caller is done; unused entries are dropped.
func (c *Client) acquireSession(userUUID string) (*sessionEntry, func()) {
	key := c.sessionKey(userUUID)
	sessionRegistry.mu.Lock()
	entry := sessionRegistry.entries[key]
	if entry == nil {
		entry = &sessionEntry{}
		sessionRegistry.entries[key] = entry
	}
	entry.refs++
	sessionRegistry.mu.Unlock()
	return entry, func() {
		sessionRegistry.mu.Lock()
		defer sessionRegistry.mu.Unlock()
		entry.refs--
		if entry.refs == 0 && sessionRegistry.entries[key] == entry {
			delete(sessionRegistry.entries, key)
		}
	}
}

// maxPolicyAttempts bounds how often provisioning is repeated when the switch
// keeps flipping while a command is being prepared.
const maxPolicyAttempts = 3

// ensureSession binds the session to a worker whose network mode matches the
// switch and does so before every command. The gateway chooses the worker
// firewall from the mode given when a session is created, an implicit session is
// always isolated, and it only replaces a worker whose policy differs when a
// session is requested. A previous success therefore proves nothing about the
// current worker (it may have been recycled, or provisioned under an older
// policy), so the policy is reasserted each time; the gateway reuses a matching
// worker. The switch is read again after provisioning so that a change racing the
// request is applied before the command runs.
func (c *Client) ensureSession(ctx context.Context, userUUID string) error {
	entry, done := c.acquireSession(userUUID)
	defer done()
	entry.mu.Lock()
	defer entry.mu.Unlock()

	for attempt := 0; attempt < maxPolicyAttempts; attempt++ {
		mode := c.currentNetworkMode()
		if mode == networkModePublic {
			if c.owner == sandbox.DefaultSessionNamespace {
				return sandbox.ErrSharedOwner
			}
			if err := c.requirePublicNetworkAllowed(ctx); err != nil {
				return err
			}
		}
		if err := c.postSession(ctx, userUUID, mode, entry); err != nil {
			return err
		}
		if c.currentNetworkMode() == mode {
			return nil
		}
	}
	return errors.New("sandbox network policy changed repeatedly while preparing the session")
}

// postSession provisions the session in the given mode. entry.mu must be held.
// Every failure, including a gateway that has no sessions endpoint, is an error:
// without the endpoint the requested mode cannot be enforced or verified, so the
// command is not run.
func (c *Client) postSession(ctx context.Context, userUUID, mode string, _ *sessionEntry) error {
	body, err := json.Marshal(gatewaySessionRequest{UserUUID: userUUID, Profile: sessionProfile, Network: mode, Owner: c.owner})
	if err != nil {
		return fmt.Errorf("failed to marshal session payload: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/v1/sessions", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to build session request: %w", err)
	}
	httpReq.Header.Set("X-Auth-Token", c.authToken)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.doGatewayRequest(httpReq)
	if err != nil {
		return fmt.Errorf("sandbox session request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		errBody := readBoundedString(resp.Body, maxErrorBodyBytes)
		return fmt.Errorf("sandbox gateway session setup (network=%s) returned HTTP %d: %s", mode, resp.StatusCode, sanitizeError(errBody, c.authToken))
	}
	return nil
}

type gatewayNetworkPolicyRequest struct {
	Profile       string `json:"profile"`
	Owner         string `json:"owner"`
	PublicAllowed bool   `json:"public_allowed"`
}

// requirePublicNetworkAllowed confirms with the gateway that public networking is
// currently allowed for this FrostAgent before a public session is requested. A
// gateway that cannot answer (no policy endpoint, an error, a lost policy) or that
// has not been told to allow networking refuses the command, so a failed policy
// sync never leaves public networking silently enabled.
func (c *Client) requirePublicNetworkAllowed(ctx context.Context) error {
	q := url.Values{"profile": {sessionProfile}, "owner": {c.owner}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/network-policy?"+q.Encode(), nil)
	if err != nil {
		return fmt.Errorf("failed to build network policy request: %w", err)
	}
	req.Header.Set("X-Auth-Token", c.authToken)
	resp, err := c.doGatewayRequest(req)
	if err != nil {
		return fmt.Errorf("sandbox network policy check failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		errBody := readBoundedString(resp.Body, maxErrorBodyBytes)
		return fmt.Errorf("sandbox gateway network policy check returned HTTP %d: %s (the gateway must support GET /api/v1/network-policy)", resp.StatusCode, sanitizeError(errBody, c.authToken))
	}
	var policy struct {
		PublicAllowed bool `json:"public_allowed"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxErrorBodyBytes)).Decode(&policy); err != nil {
		return fmt.Errorf("sandbox gateway network policy response is invalid: %w", err)
	}
	if !policy.PublicAllowed {
		return errors.New("sandbox gateway has not acknowledged public network access; the policy is applied when the setting is saved, retry after saving it again")
	}
	return nil
}

// SetPublicNetwork tells the gateway whether FrostAgent sessions may use public
// networking. Denying is authoritative on the gateway: it destroys every live
// public worker of the profile, including sessions this process never saw (other
// replicas, sessions from before a restart), and rejects further public session
// requests, so a command that was already being prepared cannot create a new one.
// Unrelated profiles and isolated workers are untouched. A gateway without the
// endpoint is an error; the caller must not treat it as revoked.
func (c *Client) SetPublicNetwork(ctx context.Context, allowed bool) error {
	body, err := json.Marshal(gatewayNetworkPolicyRequest{Profile: sessionProfile, Owner: c.owner, PublicAllowed: allowed})
	if err != nil {
		return fmt.Errorf("failed to marshal network policy payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.baseURL+"/api/v1/network-policy", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to build network policy request: %w", err)
	}
	req.Header.Set("X-Auth-Token", c.authToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("sandbox network policy request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		errBody := readBoundedString(resp.Body, maxErrorBodyBytes)
		return fmt.Errorf("sandbox gateway network policy (public_allowed=%t) returned HTTP %d: %s (the gateway must support PUT /api/v1/network-policy)", allowed, resp.StatusCode, sanitizeError(errBody, c.authToken))
	}
	return nil
}

type gatewayExecRequest struct {
	Command string  `json:"command"`
	Cwd     string  `json:"cwd"`
	Timeout float64 `json:"timeout"`
}

type gatewayExecResponse struct {
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	ExitCode        *int   `json:"exit_code"`
	TimedOut        bool   `json:"timed_out"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
	DurationMs      int64  `json:"duration_ms"`
}

type pythonExecuteRequest struct {
	Code string `json:"code"`
}

type pythonExecuteResponse struct {
	ResultText   *string `json:"result_text"`
	ResultBase64 *string `json:"result_base64"`
}

// Exec executes a command inside the isolated sandbox for the given session.
func (c *Client) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	if strings.TrimSpace(req.SessionID) == "" {
		return sandbox.ExecResult{}, errors.New("sandbox execution requires non-empty SessionID")
	}
	if strings.TrimSpace(req.Command) == "" {
		return sandbox.ExecResult{}, errors.New("command cannot be empty")
	}
	if utf8.RuneCountInString(req.Command) > sandbox.MaxCommandLength {
		return sandbox.ExecResult{}, fmt.Errorf("command exceeds maximum allowed length (%d characters)", sandbox.MaxCommandLength)
	}
	if req.Cwd != "" && utf8.RuneCountInString(req.Cwd) > sandbox.MaxCwdLength {
		return sandbox.ExecResult{}, fmt.Errorf("cwd exceeds maximum allowed length (%d characters)", sandbox.MaxCwdLength)
	}
	if req.Timeout <= 0 {
		return sandbox.ExecResult{}, errors.New("timeout must be greater than 0")
	}
	if req.Timeout > sandbox.MaxExecutionTimeout {
		return sandbox.ExecResult{}, fmt.Errorf("timeout exceeds maximum allowed duration (%s)", sandbox.MaxExecutionTimeout)
	}

	userUUID := c.SessionIDToUUID(req.SessionID)
	if err := c.ensureSession(ctx, userUUID); err != nil {
		return sandbox.ExecResult{}, err
	}
	execURL, err := url.Parse(c.baseURL + "/api/v1/shell/exec")
	if err != nil {
		return sandbox.ExecResult{}, fmt.Errorf("invalid exec URL: %w", err)
	}
	q := execURL.Query()
	q.Set("user_uuid", userUUID)
	execURL.RawQuery = q.Encode()

	timeoutSec := req.Timeout.Seconds()
	if timeoutSec <= 0 {
		timeoutSec = 1.0
	}

	payload := gatewayExecRequest{
		Command: req.Command,
		Cwd:     req.Cwd,
		Timeout: timeoutSec,
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return sandbox.ExecResult{}, fmt.Errorf("failed to marshal exec payload: %w", err)
	}

	// Give the HTTP request a safety margin over the command execution timeout
	// so that Worker timeout cleanup has time to return a clean timed_out response.
	httpTimeout := req.Timeout + httpTimeoutEnvelope
	execCtx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(execCtx, http.MethodPost, execURL.String(), bytes.NewReader(bodyBytes))
	if err != nil {
		return sandbox.ExecResult{}, fmt.Errorf("failed to create exec request: %w", err)
	}
	httpReq.Header.Set("X-Auth-Token", c.authToken)
	httpReq.Header.Set("Content-Type", "application/json")

	// Audit logging: command length, command sha256 hash, session uuid short hash.
	// Raw command and auth token are never logged.
	cmdHash := sha256.Sum256([]byte(req.Command))
	uuidShort := userUUID
	if len(uuidShort) > 8 {
		uuidShort = uuidShort[:8]
	}
	startTime := time.Now()

	resp, err := c.doGatewayRequest(httpReq)
	if err != nil {
		c.log().Warn(logs.SYSTEM, fmt.Sprintf(
			"沙箱命令执行网络失败 [session: %s, cmd_len: %d, cmd_hash: %s]: %v",
			uuidShort, len(req.Command), hex.EncodeToString(cmdHash[:4]), err,
		))
		return sandbox.ExecResult{}, fmt.Errorf("sandbox execution request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody := readBoundedString(resp.Body, maxErrorBodyBytes)
		if resp.StatusCode == http.StatusNotFound {
			// /api/v1/shell/exec was not found on this gateway (e.g. upstream Foxerine/code-interpreter).
			// Fall back to /api/v1/execute using a thin Python subprocess runner.
			c.log().Info(logs.SYSTEM, fmt.Sprintf(
				"沙箱网关 /api/v1/shell/exec 返回 404，回退至 /api/v1/execute [session: %s]: %s",
				uuidShort, sanitizeError(errBody, c.authToken),
			))
			return c.execViaPythonExecute(ctx, req, userUUID, uuidShort, startTime)
		}
		safeErr := sanitizeGatewayExecError(resp.StatusCode, errBody, req, c.authToken)
		c.log().Warn(logs.SYSTEM, fmt.Sprintf(
			"沙箱网关返回错误状态 [status: %d, session: %s, cmd_len: %d]: %s",
			resp.StatusCode, uuidShort, len(req.Command), safeErr,
		))
		return sandbox.ExecResult{}, fmt.Errorf(
			"sandbox gateway returned HTTP %d: %s",
			resp.StatusCode,
			safeErr,
		)
	}

	limitedReader := io.LimitReader(resp.Body, maxResponseBodyBytes)
	var gatewayResp gatewayExecResponse
	if err := json.NewDecoder(limitedReader).Decode(&gatewayResp); err != nil {
		return sandbox.ExecResult{}, fmt.Errorf("failed to decode sandbox gateway response: %w", err)
	}

	// Validate execution-state invariants according to adapter contract:
	// 1. Completed: exit_code != nil && timed_out == false
	// 2. Timed out: exit_code == nil && timed_out == true
	// Reject impossible or incomplete combinations as gateway protocol failures.
	if gatewayResp.TimedOut {
		if gatewayResp.ExitCode != nil {
			return sandbox.ExecResult{}, fmt.Errorf(
				"malformed gateway response: timed_out is true but exit_code is non-nil (%d)",
				*gatewayResp.ExitCode,
			)
		}
	} else {
		if gatewayResp.ExitCode == nil {
			return sandbox.ExecResult{}, errors.New(
				"malformed gateway response: exit_code is null but timed_out is false",
			)
		}
	}

	execDuration := time.Since(startTime)
	if gatewayResp.DurationMs > 0 {
		execDuration = time.Duration(gatewayResp.DurationMs) * time.Millisecond
	}

	exitCodeStr := "null"
	if gatewayResp.ExitCode != nil {
		exitCodeStr = fmt.Sprintf("%d", *gatewayResp.ExitCode)
	}

	c.log().Info(logs.SYSTEM, fmt.Sprintf(
		"✓ 沙箱命令执行完成 [session: %s, exit_code: %s, timed_out: %t, duration: %s]",
		uuidShort, exitCodeStr, gatewayResp.TimedOut, execDuration,
	))

	return sandbox.ExecResult{
		Stdout:          gatewayResp.Stdout,
		Stderr:          gatewayResp.Stderr,
		ExitCode:        gatewayResp.ExitCode,
		TimedOut:        gatewayResp.TimedOut,
		StdoutTruncated: gatewayResp.StdoutTruncated,
		StderrTruncated: gatewayResp.StderrTruncated,
		Duration:        execDuration,
	}, nil
}

func (c *Client) execViaPythonExecute(
	ctx context.Context,
	req sandbox.ExecRequest,
	userUUID, uuidShort string,
	startTime time.Time,
) (sandbox.ExecResult, error) {
	executeURL, err := url.Parse(c.baseURL + "/api/v1/execute")
	if err != nil {
		return sandbox.ExecResult{}, fmt.Errorf("invalid execute URL: %w", err)
	}
	q := executeURL.Query()
	q.Set("user_uuid", userUUID)
	executeURL.RawQuery = q.Encode()

	timeoutSec := req.Timeout.Seconds()
	if timeoutSec <= 0 {
		timeoutSec = 1.0
	}

	cmdJSON, err := json.Marshal(req.Command)
	if err != nil {
		return sandbox.ExecResult{}, fmt.Errorf("failed to marshal command for python execute: %w", err)
	}

	var cwdExpr string
	if req.Cwd != "" {
		cwdJSON, err := json.Marshal(req.Cwd)
		if err != nil {
			return sandbox.ExecResult{}, fmt.Errorf("failed to marshal cwd for python execute: %w", err)
		}
		cwdExpr = string(cwdJSON)
	} else {
		cwdExpr = "None"
	}

	pythonScript := fmt.Sprintf(`import subprocess, json, sys

cmd = %s
cwd = %s
timeout = %f

try:
    p = subprocess.run(cmd, shell=True, cwd=cwd, capture_output=True, text=True, timeout=timeout)
    print(json.dumps({
        "stdout": p.stdout,
        "stderr": p.stderr,
        "exit_code": p.returncode,
        "timed_out": False
    }))
except subprocess.TimeoutExpired as e:
    out = e.stdout if isinstance(e.stdout, str) else (e.stdout.decode('utf-8', 'replace') if e.stdout else "")
    err = e.stderr if isinstance(e.stderr, str) else (e.stderr.decode('utf-8', 'replace') if e.stderr else "")
    print(json.dumps({
        "stdout": out,
        "stderr": err,
        "exit_code": None,
        "timed_out": True
    }))
except Exception as e:
    print(json.dumps({
        "stdout": "",
        "stderr": str(e),
        "exit_code": 1,
        "timed_out": False
    }))
`, string(cmdJSON), cwdExpr, timeoutSec)

	payload := pythonExecuteRequest{
		Code: pythonScript,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return sandbox.ExecResult{}, fmt.Errorf("failed to marshal python execute payload: %w", err)
	}

	httpTimeout := req.Timeout + httpTimeoutEnvelope
	execCtx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(execCtx, http.MethodPost, executeURL.String(), bytes.NewReader(bodyBytes))
	if err != nil {
		return sandbox.ExecResult{}, fmt.Errorf("failed to create python execute request: %w", err)
	}
	httpReq.Header.Set("X-Auth-Token", c.authToken)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.doGatewayRequest(httpReq)
	if err != nil {
		c.log().Warn(logs.SYSTEM, fmt.Sprintf(
			"沙箱 Python 执行网络失败 [session: %s, cmd_len: %d]: %v",
			uuidShort, len(req.Command), err,
		))
		return sandbox.ExecResult{}, fmt.Errorf("sandbox python execution request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody := readBoundedString(resp.Body, maxErrorBodyBytes)
		safeErr := sanitizeGatewayExecError(resp.StatusCode, errBody, req, c.authToken)
		c.log().Warn(logs.SYSTEM, fmt.Sprintf(
			"沙箱网关 /api/v1/execute 返回错误状态 [status: %d, session: %s]: %s",
			resp.StatusCode, uuidShort, safeErr,
		))
		return sandbox.ExecResult{}, fmt.Errorf(
			"sandbox gateway /api/v1/execute returned HTTP %d: %s",
			resp.StatusCode,
			safeErr,
		)
	}

	limitedReader := io.LimitReader(resp.Body, maxResponseBodyBytes)
	var apiResp pythonExecuteResponse
	if err := json.NewDecoder(limitedReader).Decode(&apiResp); err != nil {
		return sandbox.ExecResult{}, fmt.Errorf("failed to decode python execute response: %w", err)
	}

	if apiResp.ResultText == nil {
		return sandbox.ExecResult{}, errors.New("malformed execute response: result_text is null")
	}

	resultText := strings.TrimSpace(*apiResp.ResultText)
	var gatewayResp gatewayExecResponse

	if err := json.Unmarshal([]byte(resultText), &gatewayResp); err != nil {
		parsed := false
		for _, line := range strings.Split(resultText, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "{") && strings.HasSuffix(line, "}") {
				if err := json.Unmarshal([]byte(line), &gatewayResp); err == nil {
					parsed = true
					break
				}
			}
		}
		if !parsed {
			exitCode := 1
			return sandbox.ExecResult{
				Stderr:   resultText,
				ExitCode: &exitCode,
				Duration: time.Since(startTime),
			}, nil
		}
	}

	if gatewayResp.TimedOut {
		if gatewayResp.ExitCode != nil {
			return sandbox.ExecResult{}, fmt.Errorf(
				"malformed gateway response: timed_out is true but exit_code is non-nil (%d)",
				*gatewayResp.ExitCode,
			)
		}
	} else {
		if gatewayResp.ExitCode == nil {
			return sandbox.ExecResult{}, errors.New(
				"malformed gateway response: exit_code is null but timed_out is false",
			)
		}
	}

	execDuration := time.Since(startTime)
	if gatewayResp.DurationMs > 0 {
		execDuration = time.Duration(gatewayResp.DurationMs) * time.Millisecond
	}

	exitCodeStr := "null"
	if gatewayResp.ExitCode != nil {
		exitCodeStr = fmt.Sprintf("%d", *gatewayResp.ExitCode)
	}

	c.log().Info(logs.SYSTEM, fmt.Sprintf(
		"✓ 沙箱命令执行完成 (via /api/v1/execute fallback) [session: %s, exit_code: %s, timed_out: %t, duration: %s]",
		uuidShort, exitCodeStr, gatewayResp.TimedOut, execDuration,
	))

	return sandbox.ExecResult{
		Stdout:          gatewayResp.Stdout,
		Stderr:          gatewayResp.Stderr,
		ExitCode:        gatewayResp.ExitCode,
		TimedOut:        gatewayResp.TimedOut,
		StdoutTruncated: gatewayResp.StdoutTruncated,
		StderrTruncated: gatewayResp.StderrTruncated,
		Duration:        execDuration,
	}, nil
}

func (c *Client) log() *logs.Store {
	if c.logger != nil {
		return c.logger
	}
	return logs.General
}

func readBoundedString(r io.Reader, limit int64) string {
	lr := io.LimitReader(r, limit)
	b, err := io.ReadAll(lr)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func sanitizeError(msg, token string) string {
	trimmed := strings.TrimSpace(msg)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(trimmed, "<") || strings.Contains(lower, "<html") || strings.Contains(lower, "<!doctype") {
		return "[HTML error response suppressed]"
	}
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "[REDACTED]")
	}
	msg = bearerTokenPattern.ReplaceAllString(msg, "Bearer [REDACTED]")
	// Also prevent control character leaks or overlong strings
	if len(msg) > 512 {
		msg = msg[:512] + "..."
	}
	return msg
}

// sanitizeGatewayExecError extracts a safe, redacted summary from non-200 Gateway response bodies.
// It treats error bodies as untrusted: drops FastAPI/Pydantic validation "input" fields,
// scrubs known sensitive tokens (auth token, command, cwd, bearer credentials), suppresses HTML error pages, and
// falls back to safe HTTP status text for unparseable bodies.
func sanitizeGatewayExecError(statusCode int, rawBody string, req sandbox.ExecRequest, authToken string) string {
	trimmed := strings.TrimSpace(rawBody)
	if trimmed == "" {
		statusText := http.StatusText(statusCode)
		if statusText == "" {
			return fmt.Sprintf("HTTP %d", statusCode)
		}
		return statusText
	}

	scrub := func(s string) string {
		if authToken != "" {
			s = strings.ReplaceAll(s, authToken, "[REDACTED]")
		}
		if req.Command != "" {
			s = strings.ReplaceAll(s, req.Command, "[REDACTED command]")
		}
		if req.Cwd != "" && req.Cwd != "/sandbox" {
			s = strings.ReplaceAll(s, req.Cwd, "[REDACTED cwd]")
		}
		s = bearerTokenPattern.ReplaceAllString(s, "Bearer [REDACTED]")
		if len(s) > 512 {
			s = s[:512] + "..."
		}
		return s
	}

	// 1. Suppress HTML / XML error pages (e.g. 502/504 Bad Gateway from proxies)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(trimmed, "<") || strings.Contains(lower, "<html") || strings.Contains(lower, "<!doctype") {
		statusText := http.StatusText(statusCode)
		if statusText == "" {
			return fmt.Sprintf("HTTP %d", statusCode)
		}
		return statusText
	}

	// 2. Try to parse as FastAPI/Pydantic validation error:
	// {"detail": [{"loc": [...], "msg": "...", "type": "..."}]}
	// "input" is deliberately omitted from this struct so it is discarded by the JSON decoder.
	var pydanticErr struct {
		Detail []struct {
			Loc  []any  `json:"loc"`
			Msg  string `json:"msg"`
			Type string `json:"type"`
		} `json:"detail"`
	}
	if err := json.Unmarshal([]byte(trimmed), &pydanticErr); err == nil && len(pydanticErr.Detail) > 0 {
		var items []string
		for _, d := range pydanticErr.Detail {
			var locStrs []string
			for _, loc := range d.Loc {
				locStrs = append(locStrs, fmt.Sprint(loc))
			}
			locStr := strings.Join(locStrs, ".")
			if locStr == "" {
				locStr = "request"
			}
			msg := scrub(d.Msg)
			typeStr := scrub(d.Type)
			if typeStr != "" {
				items = append(items, fmt.Sprintf("%s: %s (type=%s)", locStr, msg, typeStr))
			} else {
				items = append(items, fmt.Sprintf("%s: %s", locStr, msg))
			}
		}
		return "validation error: " + strings.Join(items, "; ")
	}

	// For 422 Unprocessable Entity, if it didn't match the standard Pydantic error list,
	// do NOT trust raw unvalidated content that might reflect user input.
	if statusCode == http.StatusUnprocessableEntity {
		var simpleErr struct {
			Detail *string `json:"detail"`
		}
		if err := json.Unmarshal([]byte(trimmed), &simpleErr); err == nil && simpleErr.Detail != nil && *simpleErr.Detail != "" {
			return "validation error: " + scrub(*simpleErr.Detail)
		}
		return "validation error (unprocessable entity)"
	}

	// 3. Try to parse as simple JSON error: {"detail": "..."} or {"message": "..."} or {"error": "..."}
	var simpleErr struct {
		Detail  *string `json:"detail"`
		Message *string `json:"message"`
		Error   *string `json:"error"`
	}
	if err := json.Unmarshal([]byte(trimmed), &simpleErr); err == nil {
		var msg string
		if simpleErr.Detail != nil && *simpleErr.Detail != "" {
			msg = *simpleErr.Detail
		} else if simpleErr.Message != nil && *simpleErr.Message != "" {
			msg = *simpleErr.Message
		} else if simpleErr.Error != nil && *simpleErr.Error != "" {
			msg = *simpleErr.Error
		}
		if msg != "" {
			return scrub(msg)
		}
	}

	// 4. Fallback for plain text: scrub and bound length
	return scrub(trimmed)
}
