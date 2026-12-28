package balancequery

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestQueryRejectsUnavailableProviderWithoutLeakingDetails(t *testing.T) {
	const secret = "synthetic-provider-secret"
	get := func(string) string {
		return `{"provider_id":"fixture-provider","curl":"curl https://example.invalid/balance"}`
	}
	unavailable := func(id string) (ProviderCredential, error) {
		if id != "fixture-provider" {
			t.Fatal("resolved a provider other than the saved selection")
		}
		return ProviderCredential{}, errors.New("synthetic backend detail: " + secret)
	}
	for _, resolve := range []KeyResolver{nil, unavailable} {
		if Configured(get, resolve) {
			t.Fatal("unavailable provider was advertised")
		}
		if result, err := Query(t.Context(), get, resolve); err == nil || result != "" || strings.Contains(err.Error(), secret) {
			t.Fatal("provider details leaked from a failed query")
		}
	}
}

func TestProviderKeyIsNeverSentToAChangedOrigin(t *testing.T) {
	raw, _ := json.Marshal(Config{Curl: "curl https://old.example/v1/user/balance -H 'Authorization: Bearer {{API_KEY}}'", ProviderID: "provider-a"})
	get := func(string) string { return string(raw) }
	// The provider's published base URL moved to another origin after the reference was saved.
	moved := func(string) (ProviderCredential, error) {
		return ProviderCredential{APIKey: "synthetic-provider-key", BaseURL: "https://new.example/v1"}, nil
	}
	if _, err := LoadResolved(get, moved); err == nil {
		t.Fatal("provider key must not be used against a different origin")
	}
	sameOrigin := func(string) (ProviderCredential, error) {
		return ProviderCredential{APIKey: "synthetic-provider-key", BaseURL: "https://old.example/anything"}, nil
	}
	cfg, err := LoadResolved(get, sameOrigin)
	if err != nil || cfg.APIKey != "synthetic-provider-key" {
		t.Fatalf("same origin must resolve the provider key, got %v", err)
	}
}
