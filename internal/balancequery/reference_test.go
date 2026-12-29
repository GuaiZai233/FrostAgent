package balancequery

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

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

func TestReferenceServiceRequiresNativeInputAndHidesResult(t *testing.T) {
	const key = "synthetic-reference-key"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"balance":"42"}`)
	}))
	defer server.Close()
	cfg := Config{
		ProviderID: "fixture-provider",
		Curl:       `curl ` + server.URL + `/v1/user/balance -H 'Authorization: Bearer {{API_KEY}}'`,
	}
	g := pluginlife.New(t.Context(), nil)
	t.Cleanup(func() { _ = g.Close() })
	var provider *pluginlife.Run
	var consumer *pluginlife.Run
	var consumerHandle pluginlife.Service
	var resolved atomic.Int32
	providerDef := pluginlife.Definition{
		ID: "reference", Version: "1", Source: pluginlife.Native,
		ProvidesServices: []string{ReferenceService},
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			provider = r
			return ProvideReferences(r, func(_ context.Context, id string) (ProviderCredential, error) {
				resolved.Add(1)
				if id != "fixture-provider" {
					return ProviderCredential{}, errors.New("missing synthetic fixture provider")
				}
				return ProviderCredential{APIKey: key, BaseURL: server.URL + "/v1"}, nil
			})
		},
	}
	consumerDef := pluginlife.Definition{
		ID: "tools", Version: "1", Source: pluginlife.Native,
		OptionalServices: []string{ReferenceService},
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			consumer = r
			consumerHandle = r.ServiceByName(ReferenceService)
			return nil
		},
	}
	if err := g.Register(t.Context(), consumerDef, true); err != nil {
		t.Fatal(err)
	}
	// A missing optional provider fails closed without affecting manual balance.
	get := func(name string) string {
		if name != ConfigKey {
			return ""
		}
		raw, _ := json.Marshal(cfg)
		return string(raw)
	}
	if body, err := ConfiguredRequest(t.Context(), consumer, get, false); err == nil || body != "" {
		t.Fatalf("missing reference provider was accepted: %q, %v", body, err)
	}
	if err := g.Register(t.Context(), providerDef, true); err != nil {
		t.Fatal(err)
	}
	if provider == nil || consumer == nil {
		t.Fatal("activation did not capture runs")
	}
	if got, err := consumerHandle.CallOperation(t.Context(), "request", nil); !errors.Is(err, pluginlife.ErrRetired) || got != nil {
		t.Fatalf("handle captured before provider activation: %#v, %v", got, err)
	}
	consumerHandle = consumer.ServiceByName(ReferenceService)
	// A JSON-shaped call cannot supply a native reference request.
	resolved.Store(0)
	if value, err := consumerHandle.CallOperation(t.Context(), "request", map[string]any{"provider_id": "fixture-provider"}); !errors.Is(err, pluginlife.ErrOperation) || value != nil {
		t.Fatalf("JSON reference call: %v, %v", value, err)
	}
	if resolved.Load() != 0 {
		t.Fatal("invalid operation reached the credential resolver")
	}
	if raw, err := json.Marshal(referenceRequest{config: cfg}); !errors.Is(err, pluginlife.ErrOperation) || raw != nil {
		t.Fatalf("reference request marshaled: %s, %v", raw, err)
	}
	// The native host operation returns only command output and never exposes
	// its result field to JSON.
	if body, err := ConfiguredRequest(t.Context(), consumer, get, false); err != nil || body != "" {
		t.Fatalf("reference validation failed: %q, %v", body, err)
	}
	if resolved.Load() != 1 {
		t.Fatalf("validation resolutions = %d", resolved.Load())
	}
	body, err := ConfiguredRequest(t.Context(), consumer, get, true)
	if err != nil || body != `{"balance":"42"}` {
		t.Fatalf("reference execution failed: %q, %v", body, err)
	}
	value, err := consumerHandle.CallOperation(t.Context(), "request", referenceRequest{config: cfg, execute: false})
	result, ok := value.(referenceResult)
	if err != nil || !ok || result.body != "" {
		t.Fatalf("native validation result: %#v, %v", value, err)
	}
	encoded, err := json.Marshal(result)
	if string(encoded) != "{}" {
		t.Fatalf("reference result exposed JSON fields: %s", encoded)
	}
	// The pinned handle, disabled provider and consumer requests fail closed.
	oldHandle := consumerHandle
	if err := g.Disable("reference"); err != nil {
		t.Fatal(err)
	}
	if got, callErr := oldHandle.CallOperation(t.Context(), "request", referenceRequest{config: cfg}); !errors.Is(callErr, pluginlife.ErrRetired) || got != nil {
		t.Fatalf("retired reference handle: %#v, %v", got, callErr)
	}
	before := resolved.Load()
	if body, err := ConfiguredRequest(t.Context(), consumer, get, true); err == nil || body != "" {
		t.Fatalf("disabled reference provider executed: %q, %v", body, err)
	}
	if resolved.Load() != before {
		t.Fatal("disabled reference provider reached the credential resolver")
	}
	if provider.Active() {
		t.Fatal("disabled provider run stayed active")
	}
}

func TestRequestWithProviderCredentialAndOriginBoundaries(t *testing.T) {
	const key = "synthetic-reference-boundary-key"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"balance":"7"}`)
	}))
	defer server.Close()
	sameOrigin := Config{
		ProviderID: "fixture-provider",
		Curl:       `curl ` + server.URL + `/v1/user/balance -H 'Authorization: Bearer {{API_KEY}}'`,
	}
	resolver := func(_ context.Context, id string) (ProviderCredential, error) {
		if id != "fixture-provider" {
			return ProviderCredential{}, errors.New("synthetic resolve failure: " + key)
		}
		return ProviderCredential{APIKey: key, BaseURL: server.URL + "/v1"}, nil
	}
	for _, tc := range []struct {
		name     string
		cfg      Config
		resolve  func(context.Context, string) (ProviderCredential, error)
		execute  bool
		wantBody string
	}{
		{"nil resolver", sameOrigin, nil, true, ""},
		{"missing provider", Config{Curl: sameOrigin.Curl}, resolver, false, ""},
		{"manual key with provider", Config{ProviderID: "fixture-provider", APIKey: "synthetic-other", Curl: sameOrigin.Curl}, resolver, false, ""},
		{"unknown provider", Config{ProviderID: "other", Curl: sameOrigin.Curl}, resolver, false, ""},
		{"empty provider credential", sameOrigin, func(context.Context, string) (ProviderCredential, error) {
			return ProviderCredential{BaseURL: server.URL + "/v1"}, nil
		}, false, ""},
		{"provider failure", sameOrigin, func(context.Context, string) (ProviderCredential, error) {
			return ProviderCredential{}, errors.New("synthetic resolve failure: " + key)
		}, false, ""},
		{"cross-origin", Config{ProviderID: "fixture-provider", Curl: `curl https://other.invalid/v1/user/balance -H 'Authorization: Bearer {{API_KEY}}'`}, resolver, false, ""},
		{"same-origin validation", sameOrigin, resolver, false, ""},
		{"same-origin execute", sameOrigin, resolver, true, `{"balance":"7"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls.Load()
			body, err := RequestWithProvider(t.Context(), tc.cfg, tc.execute, tc.resolve)
			if tc.wantBody != "" {
				if err != nil || body != tc.wantBody {
					t.Fatalf("RequestWithProvider() = %q, %v", body, err)
				}
				if calls.Load() != before+1 {
					t.Fatal("same-origin execution did not reach its endpoint")
				}
				return
			}
			if tc.name == "same-origin validation" {
				if err != nil || body != "" {
					t.Fatalf("validation failed: %q, %v", body, err)
				}
				return
			}
			if err == nil || body != "" {
				t.Fatalf("invalid request was accepted: %q, %v", body, err)
			}
			if strings.Contains(err.Error(), key) {
				t.Fatalf("error exposed credential: %v", err)
			}
			if calls.Load() != before {
				t.Fatal("invalid request contacted the provider endpoint")
			}
		})
	}
	if calls.Load() != 1 {
		t.Fatalf("endpoint calls = %d, want 1", calls.Load())
	}
}

func TestConfiguredRequestLeavesManualAndKeylessUnchangedWithoutReferences(t *testing.T) {
	const key = "synthetic-manual-key"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "" && auth != "Bearer "+key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer server.Close()
	g := pluginlife.New(t.Context(), nil)
	t.Cleanup(func() { _ = g.Close() })
	var run *pluginlife.Run
	def := pluginlife.Definition{
		ID: "tools", Version: "1", Source: pluginlife.Native,
		OptionalServices: []string{ReferenceService},
		Activate: func(_ context.Context, r *pluginlife.Run) error {
			run = r
			return nil
		},
	}
	if err := g.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"manual", Config{APIKey: key, Curl: `curl ` + server.URL + ` -H 'Authorization: Bearer {{API_KEY}}'`}, `{"ok":true}`},
		{"keyless", Config{Keyless: true, Curl: `curl ` + server.URL + ` -H 'Authorization: Bearer {{API_KEY}}'`}, `{"ok":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.cfg)
			get := func(name string) string {
				if name == ConfigKey {
					return string(raw)
				}
				return ""
			}
			if body, err := ConfiguredRequest(t.Context(), run, get, false); err != nil || body != "" {
				t.Fatalf("validation failed: %q, %v", body, err)
			}
			if body, err := ConfiguredRequest(t.Context(), run, get, true); err != nil || body != tc.want {
				t.Fatalf("manual execution failed: %q, %v", body, err)
			}
		})
	}
}
