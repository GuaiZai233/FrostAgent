//go:build plugins

package modelts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
)

var fixtureOwner = pluginpoc.ExtensionIdentity{Instance: "test-instance", PluginID: "fixture-model", ArtifactID: "extension-model", ArtifactDigest: "fixture-digest"}

func scopedCalls(t *testing.T, endpoint string, emit func(context.Context, string) error, grants ...string) (*Capabilities, *pluginpoc.CapabilityAccess, string, func()) {
	t.Helper()
	h, err := NewCapabilities(fixtureOwner, Config{Endpoint: endpoint, APIKey: "fixture-credential", Model: "synthetic-model"})
	if err != nil {
		t.Fatal(err)
	}
	id := pluginpoc.CapabilityIdentity(fixtureOwner)
	id.Generation = 1
	access, err := h.Gate().Issue(id, grants)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(access.Revoke)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	t.Cleanup(cancel)
	call, release, err := h.begin(ctx, id, h.snapshot(), emit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return h, access, call.token, release
}

func httpInput(token, target string, headers map[string]string) string {
	raw, _ := json.Marshal(map[string]any{"token": token, "url": target, "method": "POST", "headers": headers, "body": "{}"})
	return string(raw)
}

func TestModelExtensionCapabilityScopeAndOriginBoundaries(t *testing.T) {
	var officialCalls, localCalls, emitted atomic.Int32
	official := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { officialCalls.Add(1) }))
	defer official.Close()
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localCalls.Add(1)
		if r.URL.Path == "/api/redirect" {
			http.Redirect(w, r, official.URL, http.StatusTemporaryRedirect)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture-credential" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer local.Close()
	h, access, token, release := scopedCalls(t, local.URL+"/api", func(context.Context, string) error { emitted.Add(1); return nil }, "model.config", "model.emit", "network.http")
	ctx := t.Context()
	get := `{"token":"` + token + `"}`
	out, err := access.CallRaw(ctx, "model.config", "get", get)
	if err != nil || !strings.Contains(out, "fixture-credential") || strings.Contains(out, official.URL) {
		t.Fatalf("private config unavailable or mixed: %v", err)
	}
	headers := map[string]string{"Authorization": "Bearer fixture-credential"}
	for _, path := range []string{official.URL, local.URL + "/api-other", local.URL + "/api/../other", local.URL + "/api/%2e%2e/other", local.URL + "/api/%252e%252e/other"} {
		if out, err := access.CallRaw(ctx, "network.http", "request", httpInput(token, path, headers)); out != "" || !errors.Is(err, pluginpoc.ErrDenied) {
			t.Errorf("unapproved URL accepted: %v", err)
		}
	}
	if out, err := access.CallRaw(ctx, "network.http", "request", httpInput(token, local.URL+"/api/list", map[string]string{"Host": "foreign"})); out != "" || !errors.Is(err, pluginpoc.ErrDenied) {
		t.Errorf("host override: %v", err)
	}
	if localCalls.Load() != 0 || officialCalls.Load() != 0 {
		t.Fatal("denied network request reached a server")
	}
	for path, status := range map[string]string{"/api/list": `"status":200`, "/api/redirect": `"status":307`} {
		out, err := access.CallRaw(ctx, "network.http", "request", httpInput(token, local.URL+path, headers))
		if err != nil || !strings.Contains(out, status) {
			t.Fatalf("%s: %v", path, err)
		}
	}
	if localCalls.Load() != 2 || officialCalls.Load() != 0 {
		t.Fatal("request escaped authorized origin")
	}
	other := pluginpoc.CapabilityIdentity(fixtureOwner)
	other.PluginID, other.Generation = "other", 1
	foreign, err := h.Gate().Issue(other, []string{"model.config", "model.emit", "network.http"})
	if err != nil {
		t.Fatal(err)
	}
	defer foreign.Revoke()
	emit := `{"token":"` + token + `","text":"hello"}`
	if _, err := access.CallRaw(ctx, "model.emit", "emit", emit); err != nil {
		t.Fatal(err)
	}
	checkDenied := func(a *pluginpoc.CapabilityAccess) {
		t.Helper()
		for _, op := range [][3]string{{"model.config", "get", get}, {"model.emit", "emit", emit}, {"network.http", "request", httpInput(token, local.URL+"/api/list", headers)}} {
			if out, err := a.CallRaw(ctx, op[0], op[1], op[2]); out != "" || !errors.Is(err, pluginpoc.ErrDenied) {
				t.Errorf("accepted stale/foreign %s: %v", op[0], err)
			}
		}
	}
	checkDenied(foreign)
	release()
	checkDenied(access)
	access.Revoke()
	checkDenied(access)
	if emitted.Load() != 1 || localCalls.Load() != 2 {
		t.Fatal("late callback or HTTP request was delivered")
	}
}

func TestModelExtensionConfigAndNetworkGrantsAreIndependent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("missing network approval reached upstream") }))
	defer server.Close()
	h, access, token, _ := scopedCalls(t, server.URL, nil, "model.config")
	if _, err := access.CallRaw(t.Context(), "network.http", "request", httpInput(token, server.URL+"/v1", nil)); !errors.Is(err, pluginpoc.ErrDenied) {
		t.Fatalf("implicit network grant: %v", err)
	}
	old := h.snapshot()
	cfg := old.Config
	cfg.Endpoint += "/unapproved"
	if err := h.Update(cfg); !errors.Is(err, pluginpoc.ErrDenied) {
		t.Fatalf("changed network grant: %v", err)
	}
	cfg = old.Config
	cfg.APIKey = "rotated"
	if err := h.Update(cfg); err != nil {
		t.Fatal(err)
	}
	if next := h.snapshot(); next.Revision <= old.Revision || next.Fingerprint != old.Fingerprint {
		t.Fatal("key rotation changed vector space or reused revision")
	}
	cfg.Model = "another-model"
	if err := h.Update(cfg); err != nil {
		t.Fatal(err)
	}
	if next := h.snapshot(); next.Fingerprint == old.Fingerprint {
		t.Fatal("new model reused old vector space")
	}
	out, err := access.CallRaw(t.Context(), "model.config", "get", `{"token":"`+token+`"}`)
	if err != nil || !strings.Contains(out, old.APIKey) || strings.Contains(out, cfg.APIKey) {
		t.Fatal("active call lost pinned credentials")
	}
}

func TestModelExtensionDependencyBudgets(t *testing.T) {
	c := &consumer{}
	for _, op := range []string{"snapshot", "resolve"} {
		if !c.WaitsForProvider(op) || c.AllowsLargePayload(op) {
			t.Fatalf("%s must wait for the provider without gaining a large envelope", op)
		}
	}
	if c.WaitsForProvider("unknown") || c.AllowsLargePayload("unknown") {
		t.Fatal("unrecognized operations must not opt into service budgets")
	}
}

func TestModelExtensionHTTPChunkLimits(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/long":
			_, _ = io.WriteString(w, strings.Repeat("a", (512<<10)+1))
		case "/line":
			_, _ = io.WriteString(w, strings.Repeat("a", 2049))
		default:
			t.Error("an oversized upload reached upstream")
		}
	}))
	defer server.Close()
	_, access, token, _ := scopedCalls(t, server.URL, func(context.Context, string) error { return nil }, "network.http")
	call := func(op, input string, want error) {
		t.Helper()
		out, err := access.CallRaw(t.Context(), "network.http", op, input)
		if !errors.Is(err, want) || (want != nil && out != "") {
			t.Fatalf("%s: got %v, want %v", op, err, want)
		}
	}
	call("request", httpInput(token, server.URL+"/long", nil), pluginpoc.ErrQuota)
	call("receive", `{"token":"`+token+`"}`, pluginpoc.ErrInvalid)
	call("open", httpInput(token, server.URL+"/line", nil), nil)
	call("read", `{"token":"`+token+`"}`, pluginpoc.ErrQuota)
	chunk := func(size int) string { return `{"token":"` + token + `","chunk":"` + strings.Repeat("a", size) + `"}` }
	call("write", chunk(4096), pluginpoc.ErrQuota)
	const uploadLimit, block = 1 << 20, 3 << 10
	for range uploadLimit / block {
		call("write", chunk(block), nil)
	}
	call("write", chunk(uploadLimit%block), nil)
	call("write", chunk(1), pluginpoc.ErrQuota)
	call("request", httpInput(token, server.URL, nil), pluginpoc.ErrQuota)
	if calls.Load() != 2 {
		t.Fatalf("requests = %d", calls.Load())
	}
}

func TestModelExtensionStreamLineChunks(t *testing.T) {
	// The first chunk ends inside the emoji unless rounded to a rune boundary.
	line := strings.Repeat("<", 660) + "🦊" + strings.Repeat("&", 1383) + "\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, line+"next\ncr\rcrlf\r\n\r\nno-terminator")
	}))
	defer server.Close()
	_, access, token, _ := scopedCalls(t, server.URL, func(context.Context, string) error { return nil }, "network.http")
	call := func(op string, want error) string {
		t.Helper()
		input := `{"token":"` + token + `"}`
		if op == "open" {
			input = httpInput(token, server.URL, nil)
		}
		out, err := access.CallRaw(t.Context(), "network.http", op, input)
		if len(out) > 4096 || !errors.Is(err, want) {
			t.Fatalf("%s: %d bytes, err=%v, want %v", op, len(out), err, want)
		}
		return out
	}
	call("open", nil)
	call("read", nil)
	call("receive", pluginpoc.ErrInvalid)
	call("close", nil)
	call("read", pluginpoc.ErrDenied)
	call("receive", pluginpoc.ErrInvalid)
	call("open", nil)
	for _, want := range []string{line, "next\n", "cr\r", "crlf\r", "\r"} {
		var got strings.Builder
		for {
			var part struct {
				Line string `json:"line"`
				More bool   `json:"more"`
			}
			if json.Unmarshal([]byte(call("read", nil)), &part) != nil || part.Line == "" {
				t.Fatal("empty or malformed line fragment")
			}
			got.WriteString(part.Line)
			if !part.More {
				break
			}
		}
		if got.String() != want {
			t.Fatalf("line changed: %d bytes, want %d", got.Len(), len(want))
		}
	}
	var end struct {
		Done bool `json:"done"`
	}
	if json.Unmarshal([]byte(call("read", nil)), &end) != nil || !end.Done {
		t.Fatal("unterminated bytes reported as a complete line")
	}
	call("close", nil)
}

func TestModelExtensionCancelWhileOpeningStream(t *testing.T) {
	for _, mode := range []string{"revoke", "cancel"} {
		t.Run(mode, func(t *testing.T) { cancelOpeningStream(t, mode == "revoke") })
	}
}

func cancelOpeningStream(t *testing.T, revoke bool) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	arrived, stopped := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(arrived)
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-time.After(4 * time.Second):
			t.Error("open call was not canceled")
		}
	}))
	defer server.Close()
	_, access, token, _ := scopedCalls(t, server.URL, func(context.Context, string) error { return nil }, "network.http")
	result := make(chan error, 1)
	go func() {
		_, err := access.CallRaw(ctx, "network.http", "open", httpInput(token, server.URL+"/stream", nil))
		result <- err
	}()
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		t.Fatal("open never arrived")
	}
	want := context.Canceled
	if revoke {
		access.Revoke()
		want = pluginpoc.ErrDenied
	} else {
		cancel()
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP request still open before headers")
	}
	if err := <-result; !errors.Is(err, want) {
		t.Fatalf("opening stream: %v, want %v", err, want)
	}
}
