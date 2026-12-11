package frostctl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const wantLocalIPCFailure = "local IPC request failed; check that FrostAgent is running, the local management endpoint is enabled, and permissions and timeout are correct"

func TestUnknownWriteAndRejectedWrite(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reject" {
			http.Error(w, "rejected", 400)
			return
		}
		connection, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		connection.Close()
	}))
	defer server.Close()
	c := &client{base: server.URL, http: server.Client()}
	for _, tc := range []struct {
		path   string
		write  bool
		status string
	}{{"/write", true, "unknown"}, {"/read", false, "failed"}, {"/reject", true, "failed"}} {
		_, err := c.call(context.Background(), "POST", tc.path, map[string]string{"synthetic": "value"}, tc.write)
		var failure *commandError
		if !errors.As(err, &failure) || failure.Status != tc.status {
			t.Fatalf("%s: %v", tc.path, err)
		}
	}

	t.Run("local write after headers", func(t *testing.T) {
		ctx := context.Background()
		c, err := newClient(ctx, Invocation{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.close)
		c.dialLocal = func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
		}
		_, err = c.call(ctx, "POST", "/write", map[string]string{"synthetic": "value"}, true)
		var failure *commandError
		if !errors.As(err, &failure) || failure.Code != "transport" || failure.Status != "unknown" || failure.Message != wantLocalIPCFailure {
			t.Fatalf("transport error = %#v, want unknown with %q", failure, wantLocalIPCFailure)
		}
	})
}
func TestCredentialNeverSentToDifferentOrigin(t *testing.T) {
	c := &client{base: "https://different.test", origin: "https://expected.test:443", token: "synthetic-secret", http: http.DefaultClient}
	if _, err := c.request(context.Background(), "GET", "/api/version", nil, false); err == nil {
		t.Fatal("origin check failed")
	}
}

func useInvalidLocalEndpoint(t *testing.T) string {
	t.Helper()
	t.Setenv("FROSTAGENT_IPC_PATH", "synthetic-relative-endpoint")
	switch runtime.GOOS {
	case "windows":
		return "remote named pipes are forbidden"
	case "linux":
		if os.Geteuid() != 0 {
			return "local management requires UID 0"
		}
		return "IPC path must be absolute"
	default:
		return "local management requires Linux or Windows; use --remote"
	}
}

func TestLocalIPCRequestPreservesDialDiagnostic(t *testing.T) {
	want := useInvalidLocalEndpoint(t)
	ctx := context.Background()
	c, err := newClient(ctx, Invocation{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.close)
	_, err = c.request(ctx, "GET", "/api/version", nil, false)
	var failure *commandError
	if !errors.As(err, &failure) || failure.Code != "transport" || failure.Status != "failed" || failure.Message != want {
		t.Fatalf("transport error = %#v, want failed with %q", failure, want)
	}
}

func TestLocalIPCDialTimeoutKeepsTransportFailureRedacted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c, err := newClient(ctx, Invocation{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.close)
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	c.dialLocal = func(ctx context.Context) (net.Conn, error) {
		close(started)
		select {
		case <-ctx.Done():
		case <-release:
		}
		return nil, errors.New("synthetic local dial failure")
	}

	_, err = c.call(ctx, "POST", "/write", nil, true)
	select {
	case <-started:
	default:
		t.Fatal("request timed out before it entered the dial")
	}
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("request returned before its deadline: %v", err)
	}
	var failure *commandError
	if !errors.As(err, &failure) || failure.Code != "transport" || failure.Status != "failed" || failure.Message != wantLocalIPCFailure {
		t.Fatalf("transport error = %#v, want failed with %q", failure, wantLocalIPCFailure)
	}
}

func TestRemoteSecretWriteKeepsTransportFailureRedacted(t *testing.T) {
	useInvalidLocalEndpoint(t)
	t.Setenv("FROSTCTL_CONFIG_DIR", t.TempDir())
	ctx := context.Background()
	const token = "synthetic-remote-token"
	_, err := withRemotes(ctx, func(store *remoteStore) (any, error) {
		store.Entries["lab"] = Remote{Name: "lab", URL: "https://endpoint.test", TokenConfigured: true, Credential: "synthetic", Store: "file"}
		data, err := json.Marshal(credential{Origin: "https://endpoint.test:443", Token: token})
		if err != nil {
			return nil, err
		}
		if err := privateWrite(filepath.Join(store.dir, "synthetic.secret"), data); err != nil {
			return nil, err
		}
		return nil, store.save()
	})
	if err != nil {
		t.Fatal(err)
	}
	inv, err := Parse([]string{"config", "secret", "set", "SYNTHETIC_KEY", "--scope", "global", "--stdin", "--remote", "lab"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := newClient(ctx, inv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.close)
	in := strings.NewReader("synthetic-secret\n")
	requests := 0
	c.http.Transport.(*http.Transport).Proxy = func(req *http.Request) (*url.URL, error) {
		requests++
		if in.Len() != 0 {
			t.Error("remote request started before stdin was read")
		}
		if req.Header.Get("Authorization") != "Bearer "+token {
			t.Error("remote request missing saved credential")
		}
		return nil, errors.New("cannot connect through https://proxy.test using " + token)
	}
	_, err = execute(ctx, c, inv, in, io.Discard)
	const want = "management request failed; check endpoint, permissions, TLS, token, and timeout"
	var failure *commandError
	if requests != 1 || !errors.As(err, &failure) || failure.Code != "transport" || failure.Status != "failed" || failure.Message != want {
		t.Fatalf("requests = %d, transport error = %#v, want one request with %q", requests, failure, want)
	}
}

type unreadSecret struct{ t *testing.T }

func (r unreadSecret) Read([]byte) (int, error) {
	r.t.Fatal("stdin was read before the failing local preflight")
	return 0, io.EOF
}

type delayedSecretInput struct {
	*strings.Reader
	delay    time.Duration
	complete atomic.Bool
}

func (r *delayedSecretInput) Read(p []byte) (int, error) {
	time.Sleep(r.delay)
	r.delay = 0
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		r.complete.Store(true)
	}
	return n, err
}

func TestLocalSecretWritesWithBusyPipe(t *testing.T) {
	for _, tc := range []struct {
		args []string
		path string
	}{
		{[]string{"config", "secret", "set", "SYNTHETIC_KEY"}, "/frostagent.v1.SettingsService/UpdateEnvVars"},
		{[]string{"model", "endpoint", "secret", "set", "synthetic-endpoint"}, "/frostagent.v1.ModelRouterService/SetEndpointSecret"},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const secret = "synthetic-secret"
				in := &delayedSecretInput{Reader: strings.NewReader(secret + "\n"), delay: 300 * time.Millisecond}
				pipeReadyAt := time.Now().Add(800 * time.Millisecond)
				var dials, requests atomic.Int32
				probes := 0
				previous := openClient
				defer func() { openClient = previous }()
				openClient = func(ctx context.Context, inv Invocation) (*client, error) {
					c, err := newClient(ctx, inv)
					if err != nil {
						return nil, err
					}
					c.probeLocal = func(context.Context) error {
						probes++
						if in.Len() == 0 || !time.Now().Before(pipeReadyAt) {
							t.Error("probe must see a busy pipe before stdin is read")
						}
						return nil // The probe confirmed the pipe was busy and could not check its peer.
					}
					c.dialLocal = func(ctx context.Context) (net.Conn, error) {
						dials.Add(1)
						if !in.complete.Load() {
							t.Error("write dial started before stdin reached EOF")
						}
						timer := time.NewTimer(time.Until(pipeReadyAt))
						defer timer.Stop()
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-timer.C:
						}
						conn, peer := net.Pipe()
						go func() {
							defer peer.Close()
							req, err := http.ReadRequest(bufio.NewReader(peer))
							if errors.Is(err, io.EOF) {
								return
							}
							if err != nil {
								t.Error(err)
								return
							}
							requests.Add(1)
							defer req.Body.Close()
							body, err := io.ReadAll(req.Body)
							if err != nil || req.Method != "POST" || req.URL.Path != tc.path || !bytes.Contains(body, []byte(secret)) {
								t.Errorf("expected a secret write to %s, got %s %s (body read error %v)", tc.path, req.Method, req.URL.Path, err)
							}
							io.WriteString(peer, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}")
						}()
						return conn, nil
					}
					return c, nil
				}

				args := append(tc.args, "--scope", "global", "--stdin", "--timeout", "1s", "--output", "json")
				var stdout, diagnostics bytes.Buffer
				code := Run(context.Background(), args, in, &stdout, &diagnostics)
				if code != 0 || probes != 1 || dials.Load() != 1 || requests.Load() != 1 {
					t.Fatalf("exit = %d, probes = %d, dials = %d, requests = %d, output = %s, diagnostics = %s", code, probes, dials.Load(), requests.Load(), &stdout, &diagnostics)
				}
			})
		})
	}
}

func TestLocalSecretWritesPreflightBeforeStdin(t *testing.T) {
	want := useInvalidLocalEndpoint(t)
	for _, args := range [][]string{
		{"config", "secret", "set", "SYNTHETIC_KEY", "--scope", "global", "--stdin", "--output", "json"},
		{"model", "endpoint", "secret", "set", "synthetic-endpoint", "--scope", "global", "--stdin", "--output", "json"},
	} {
		t.Run(args[0], func(t *testing.T) {
			var stdout, diagnostics bytes.Buffer
			code := Run(context.Background(), args, unreadSecret{t}, &stdout, &diagnostics)
			var result Result
			if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if code != 1 || result.Status != "failed" || result.Error == nil || result.Error.Code != "transport" || result.Error.Message != want {
				t.Fatalf("exit = %d, output = %s, diagnostics = %s", code, &stdout, &diagnostics)
			}
		})
	}
}
