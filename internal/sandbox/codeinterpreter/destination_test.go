package codeinterpreter

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
)

type destinationFixtureTransport func(*http.Request) (*http.Response, error)

func (f destinationFixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return f(req)
}

func TestBoundSandboxExecRechecksGatewayAfterProvisioning(t *testing.T) {
	for _, moved := range []bool{false, true} {
		name := "credential rotation"
		if moved {
			name = "gateway replacement"
		}
		t.Run(name, func(t *testing.T) {
			const provision, exec = "/api/v1/sessions", "/api/v1/shell/exec"
			old := sandbox.Config{
				Enabled: true, BaseURL: "https://original.invalid", SessionNamespace: "fixture", AuthToken: "original-fixture-token",
			}
			current := old
			current.AuthToken = "current-fixture-token"
			if moved {
				current.BaseURL = "https://replacement.invalid"
			}
			manager := sandbox.NewConfigManager(old)
			type send struct{ url, token string }
			var sends []send
			httpClient := &http.Client{Transport: destinationFixtureTransport(func(req *http.Request) (*http.Response, error) {
				sends = append(sends, send{req.URL.Scheme + "://" + req.URL.Host + req.URL.Path, req.Header.Get("X-Auth-Token")})
				if len(sends) == 1 {
					// Provisioning was admitted under the old configuration.
					// Rotate before its response reaches the client.
					manager.ApplySnapshot(current)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"exit_code":0}`))}, nil
			})}
			dynamic := sandbox.NewDynamicBackend(manager.Get, func(cfg sandbox.Config) sandbox.Backend {
				return New(cfg, WithHTTPClient(httpClient))
			})
			bound := sandbox.BindDestination(dynamic)
			req := sandbox.ExecRequest{SessionID: "fixture-exec", Command: "true", Timeout: time.Second}
			_, err := bound.Exec(t.Context(), req)
			if err == nil || errors.Is(err, sandbox.ErrSandboxDestinationChanged) != moved {
				t.Fatalf("exec with changed configuration = %v (gateway moved: %t)", err, moved)
			}
			if want := []send{{old.BaseURL + provision, old.AuthToken}}; !slices.Equal(sends, want) {
				t.Fatalf("first operation sent %v, want %v", sends, want)
			}

			if moved {
				bound = sandbox.BindDestination(dynamic)
			}
			res, err := bound.Exec(t.Context(), req)
			if err != nil || res.ExitCode == nil || *res.ExitCode != 0 {
				t.Fatalf("fresh operation = %+v, %v", res, err)
			}
			if want := []send{{current.BaseURL + provision, current.AuthToken}, {current.BaseURL + exec, current.AuthToken}}; !slices.Equal(sends[1:], want) {
				t.Fatalf("fresh operation sent %v, want %v", sends[1:], want)
			}
		})
	}
}

func TestBoundSandboxReleaseRechecksGatewayAfterSessionLock(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{{"gateway replacement", sandbox.ErrSandboxDestinationChanged}, {"cancellation", context.Canceled}} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "fixture-release"
			cfg := sandbox.Config{
				Enabled: true, BaseURL: "https://original.invalid", SessionNamespace: "fixture", AuthToken: "original-fixture-token",
			}
			manager := sandbox.NewConfigManager(cfg)
			var sends int
			client := New(cfg, WithHTTPClient(&http.Client{Transport: destinationFixtureTransport(func(*http.Request) (*http.Response, error) {
				sends++
				return &http.Response{StatusCode: http.StatusNoContent}, nil
			})}))
			dynamic := sandbox.NewDynamicBackend(manager.Get, func(sandbox.Config) sandbox.Backend { return client })
			bound := sandbox.BindDestination(dynamic)
			entry, done := client.acquireSession(client.SessionIDToUUID(id))
			defer done()
			entry.mu.Lock()
			locked := true
			defer func() {
				if locked {
					entry.mu.Unlock()
				}
			}()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- bound.Release(ctx, id) }()
			// Observe the release acquiring its entry reference after resolution
			// while we still hold the lock required to send the request.
			deadline := time.After(5 * time.Second)
			for {
				sessionRegistry.mu.Lock()
				waiting := entry.refs == 2
				sessionRegistry.mu.Unlock()
				if waiting {
					break
				}
				select {
				case err := <-result:
					t.Fatalf("release returned before waiting: %v", err)
				case <-deadline:
					t.Fatal("release did not reach the session lock")
				default:
					runtime.Gosched()
				}
			}
			if tc.want == context.Canceled {
				cancel()
			} else {
				cfg.BaseURL = "https://replacement.invalid"
				cfg.AuthToken = "replacement-fixture-token"
				manager.ApplySnapshot(cfg)
			}
			entry.mu.Unlock()
			locked = false
			if err := <-result; !errors.Is(err, tc.want) {
				t.Fatalf("release = %v, want %v", err, tc.want)
			}
			if sends != 0 {
				t.Fatalf("release sent %d requests after losing admission", sends)
			}
		})
	}
}
