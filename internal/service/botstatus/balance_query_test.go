package botstatus

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestBalanceQueryConfigCredentialLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "instance.env")
	config, err := instanceconfig.Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := runtimescope.New(config, nil, nil)
	t.Cleanup(scope.Cancel)
	service := New(&llm.Engine{Scope: scope}, "test", "")
	ctx := context.Background()
	const firstKey = "synthetic-first-balance-key"
	const nextKey = "synthetic-next-balance-key"
	const customCurl = "curl http://127.0.0.1:12345/balance -H 'Authorization: Bearer {{API_KEY}}'"
	checkResponse := func(response *connect.Response[v1.BalanceQueryConfigResponse], err error, curl string, configured bool) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if response.Msg.Curl != curl || response.Msg.ApiKeyConfigured != configured {
			t.Fatalf("unexpected public configuration: %v", response.Msg)
		}
		raw, err := protojson.Marshal(response.Msg)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), firstKey) || strings.Contains(string(raw), nextKey) {
			t.Fatal("configuration response exposed a credential")
		}
	}
	get := func(curl string, configured bool) {
		t.Helper()
		response, err := service.GetBalanceQueryConfig(ctx, connect.NewRequest(&v1.GetBalanceQueryConfigRequest{}))
		checkResponse(response, err, curl, configured)
	}
	save := func(request *v1.SaveBalanceQueryConfigRequest, configured bool) {
		t.Helper()
		response, err := service.SaveBalanceQueryConfig(ctx, connect.NewRequest(request))
		checkResponse(response, err, request.Curl, configured)
	}
	checkStored := func(t *testing.T, key string) {
		t.Helper()
		reopened, err := instanceconfig.Open(path, false)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := balancequery.Load(reopened.Get)
		if err != nil {
			t.Fatal(err)
		}
		if stored.Curl != customCurl || stored.APIKey != key {
			t.Fatal("persisted configuration does not match the accepted edit")
		}
	}
	get(balancequery.DefaultCurl, false)
	save(&v1.SaveBalanceQueryConfigRequest{Curl: customCurl, ApiKey: firstKey}, true)
	get(customCurl, true)
	checkStored(t, firstKey)
	save(&v1.SaveBalanceQueryConfigRequest{Curl: customCurl}, true)
	checkStored(t, firstKey)
	save(&v1.SaveBalanceQueryConfigRequest{Curl: customCurl, ClearApiKey: true}, false)
	get(customCurl, false)
	checkStored(t, "")
	save(&v1.SaveBalanceQueryConfigRequest{Curl: customCurl, ApiKey: firstKey}, true)
	checkStored(t, firstKey)
	for _, tc := range []struct {
		name    string
		request *v1.SaveBalanceQueryConfigRequest
	}{
		{"provider and manual key", &v1.SaveBalanceQueryConfigRequest{Curl: customCurl, ApiKey: nextKey, ProviderId: "fixture-provider"}},
		{"clear and manual key", &v1.SaveBalanceQueryConfigRequest{Curl: customCurl, ClearApiKey: true, ApiKey: nextKey}},
		{"clear and provider", &v1.SaveBalanceQueryConfigRequest{Curl: customCurl, ClearApiKey: true, ProviderId: "fixture-provider"}},
		{"literal credential", &v1.SaveBalanceQueryConfigRequest{Curl: "curl https://example.invalid/" + firstKey}},
		{"redirect option", &v1.SaveBalanceQueryConfigRequest{Curl: customCurl + " -L"}},
		{"invalid credential", &v1.SaveBalanceQueryConfigRequest{Curl: customCurl, ApiKey: nextKey + "\n"}},
		{"blank key reused for a different endpoint", &v1.SaveBalanceQueryConfigRequest{Curl: "curl http://127.0.0.1:9001/other -H 'X-API-Key: {{API_KEY}}'"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := config.Get(balancequery.ConfigKey)
			response, err := service.SaveBalanceQueryConfig(ctx, connect.NewRequest(tc.request))
			if connect.CodeOf(err) != connect.CodeInvalidArgument || response != nil {
				t.Fatalf("invalid edit returned %v, %v", response, err)
			}
			if strings.Contains(err.Error(), firstKey) || strings.Contains(err.Error(), nextKey) {
				t.Fatal("validation error exposed a credential")
			}
			if config.Get(balancequery.ConfigKey) != before {
				t.Fatal("invalid edit changed the live configuration")
			}
			checkStored(t, firstKey)
		})
	}
	save(&v1.SaveBalanceQueryConfigRequest{Curl: customCurl, ApiKey: nextKey}, true)
	get(customCurl, true)
	checkStored(t, nextKey)
}

func TestBalanceQueryConfigUnavailableOrCorrupt(t *testing.T) {
	for _, name := range []string{"missing scope", "missing store", "corrupt config"} {
		t.Run(name, func(t *testing.T) {
			engine := &llm.Engine{}
			if name != "missing scope" {
				engine.Scope = runtimescope.New(nil, nil, nil)
				t.Cleanup(engine.Scope.Cancel)
			}
			if name == "corrupt config" {
				config, err := instanceconfig.Open(filepath.Join(t.TempDir(), "instance.env"), false)
				if err != nil {
					t.Fatal(err)
				}
				if err := config.Update(balancequery.ConfigKey, "{invalid-synthetic-config", false); err != nil {
					t.Fatal(err)
				}
				engine.Config = config
			}
			service := New(engine, "test", "")
			get, err := service.GetBalanceQueryConfig(context.Background(), connect.NewRequest(&v1.GetBalanceQueryConfigRequest{}))
			if connect.CodeOf(err) != connect.CodeFailedPrecondition || get != nil {
				t.Fatalf("unavailable get returned %v, %v", get, err)
			}
			saved, err := service.SaveBalanceQueryConfig(context.Background(), connect.NewRequest(&v1.SaveBalanceQueryConfigRequest{Curl: balancequery.DefaultCurl}))
			if connect.CodeOf(err) != connect.CodeFailedPrecondition || saved != nil {
				t.Fatalf("unavailable save returned %v, %v", saved, err)
			}
			if engine.Scope != nil && engine.Config != nil && engine.Config.Get(balancequery.ConfigKey) != "{invalid-synthetic-config" {
				t.Fatal("unavailable save overwrote the corrupt configuration")
			}
		})
	}
}

func TestBalanceQueryConfigReferencesProviderWithoutCopyingKey(t *testing.T) {
	dir := t.TempDir()
	config, err := instanceconfig.Open(filepath.Join(dir, "instance.env"), false)
	if err != nil {
		t.Fatal(err)
	}
	scope := runtimescope.New(config, nil, nil)
	t.Cleanup(scope.Cancel)
	router := modelrouter.New(filepath.Join(dir, "router.json"), scope)
	catalog := router.Draft()
	catalog.Endpoints = []modelrouter.Endpoint{
		{ID: "fixture-provider", DisplayName: "Fixture provider", BaseURL: "https://example.invalid/v1", Enabled: true},
		{ID: "no-key", DisplayName: "No key", BaseURL: "https://example.invalid/v1", Enabled: true},
		{ID: "disabled", DisplayName: "Disabled", BaseURL: "https://example.invalid/v1"},
	}
	if err := router.SaveDraft(catalog); err != nil {
		t.Fatal(err)
	}
	const key = "synthetic-reused-provider-key"
	if _, err := router.SetDraftEndpointSecret("fixture-provider", key); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Publish(); err != nil {
		t.Fatal(err)
	}
	service := catalogService(t, &llm.Engine{Scope: scope}, router)
	ctx := context.Background()
	for _, id := range []string{"no-key", "disabled", "missing"} {
		response, err := service.SaveBalanceQueryConfig(ctx, connect.NewRequest(&v1.SaveBalanceQueryConfigRequest{Curl: balancequery.DefaultCurl, ProviderId: id}))
		if response != nil || connect.CodeOf(err) != connect.CodeInvalidArgument || config.Get(balancequery.ConfigKey) != "" {
			t.Fatalf("invalid provider selection changed config: %v", err)
		}
	}
	const sameOriginCurl = "curl https://example.invalid/v1/user/balance -H 'Authorization: Bearer {{API_KEY}}'"
	if response, err := service.SaveBalanceQueryConfig(ctx, connect.NewRequest(&v1.SaveBalanceQueryConfigRequest{Curl: balancequery.DefaultCurl, ProviderId: "fixture-provider"})); connect.CodeOf(err) != connect.CodeInvalidArgument || response != nil {
		t.Fatalf("provider key must not be sent to a different origin: %v", err)
	}
	response, err := service.SaveBalanceQueryConfig(ctx, connect.NewRequest(&v1.SaveBalanceQueryConfigRequest{Curl: sameOriginCurl, ProviderId: "fixture-provider"}))
	if err != nil {
		t.Fatal(err)
	}
	if response.Msg.ProviderId != "fixture-provider" || !response.Msg.ApiKeyConfigured || len(response.Msg.Providers) != 3 {
		t.Fatalf("provider metadata missing: %v", response.Msg)
	}
	for _, provider := range response.Msg.Providers {
		if provider.Available != (provider.Id == "fixture-provider") {
			t.Fatal("provider selection did not preserve availability")
		}
	}
	public, _ := protojson.Marshal(response.Msg)
	if strings.Contains(string(public), key) || strings.Contains(config.Get(balancequery.ConfigKey), key) {
		t.Fatal("provider credential copied into response or balance configuration")
	}
	stored, err := balancequery.Load(config.Get)
	if err != nil || stored.ProviderID != "fixture-provider" || stored.APIKey != "" {
		t.Fatal("provider reference was not persisted without its credential")
	}
	for _, request := range []*v1.SaveBalanceQueryConfigRequest{
		{Curl: balancequery.DefaultCurl},
		{Curl: "curl https://example.invalid/" + key, ProviderId: "fixture-provider"},
	} {
		before := config.Get(balancequery.ConfigKey)
		if _, err := service.SaveBalanceQueryConfig(ctx, connect.NewRequest(request)); connect.CodeOf(err) != connect.CodeInvalidArgument || strings.Contains(err.Error(), key) {
			t.Fatalf("invalid provider edit was accepted or exposed key: %v", err)
		}
		if config.Get(balancequery.ConfigKey) != before {
			t.Fatal("invalid edit changed the provider reference")
		}
	}
	if _, err := service.SaveBalanceQueryConfig(ctx, connect.NewRequest(&v1.SaveBalanceQueryConfigRequest{Curl: balancequery.DefaultCurl, ApiKey: "synthetic-manual-key"})); err != nil {
		t.Fatal(err)
	}
	stored, _ = balancequery.Load(config.Get)
	if stored.ProviderID != "" || stored.APIKey != "synthetic-manual-key" {
		t.Fatal("switching to manual credentials retained the provider reference")
	}
}

func TestTestBalanceQueryConfigNeverReusesKeyForChangedEndpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "instance.env")
	config, err := instanceconfig.Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := runtimescope.New(config, nil, nil)
	t.Cleanup(scope.Cancel)
	service := New(&llm.Engine{Scope: scope}, "test", "")
	ctx := context.Background()
	const storedCurl = "curl http://127.0.0.1:12345/balance -H 'Authorization: Bearer {{API_KEY}}'"
	const storedKey = "synthetic-stored-test-key"
	if _, err := service.SaveBalanceQueryConfig(ctx, connect.NewRequest(&v1.SaveBalanceQueryConfigRequest{Curl: storedCurl, ApiKey: storedKey})); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		request *v1.TestBalanceQueryConfigRequest
		message string
	}{
		{"blank key on a changed endpoint is refused", &v1.TestBalanceQueryConfigRequest{Curl: "curl http://127.0.0.1:12345/other -H 'Authorization: Bearer {{API_KEY}}'"}, "请求地址已变更"},
		{"provider and key together", &v1.TestBalanceQueryConfigRequest{Curl: storedCurl, ApiKey: "k", ProviderId: "p"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response, err := service.TestBalanceQueryConfig(ctx, connect.NewRequest(tc.request))
			if tc.message == "" {
				if connect.CodeOf(err) != connect.CodeInvalidArgument {
					t.Fatalf("expected invalid argument, got %v", err)
				}
				return
			}
			if err != nil || response.Msg.Ok || !strings.Contains(response.Msg.Message, tc.message) {
				t.Fatalf("expected failure containing %q, got %v, %v", tc.message, response, err)
			}
			if strings.Contains(response.Msg.Message, storedKey) {
				t.Fatal("test response leaked the stored key")
			}
		})
	}
	response, err := service.TestBalanceQueryConfig(ctx, connect.NewRequest(&v1.TestBalanceQueryConfigRequest{Curl: "curl http://127.0.0.1:1/x -H 'Authorization: Bearer {{API_KEY}}'", ApiKey: "synthetic-typed-key"}))
	if err != nil || response.Msg.Ok {
		t.Fatalf("unreachable endpoint must report failure, got %v, %v", response, err)
	}
	if strings.Contains(response.Msg.Message, "synthetic-typed-key") {
		t.Fatal("test response leaked the typed key")
	}
}

// Non-finite or negative exchange rates must be rejected by both Save and Test.
// Save must never ignore json.Marshal errors and overwrite a valid configuration with an empty value.
func TestBalanceQueryRejectsInvalidExchangeRatesWithoutLosingConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "instance.env")
	config, err := instanceconfig.Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := runtimescope.New(config, nil, nil)
	t.Cleanup(scope.Cancel)
	service := New(&llm.Engine{Scope: scope}, "test", "")
	ctx := context.Background()
	const curl = "curl http://127.0.0.1:12345/balance -H 'Authorization: Bearer {{API_KEY}}'"
	const key = "synthetic-preserved-balance-key"
	if _, err := service.SaveBalanceQueryConfig(ctx, connect.NewRequest(&v1.SaveBalanceQueryConfigRequest{Curl: curl, ApiKey: key})); err != nil {
		t.Fatal(err)
	}
	before := config.Get(balancequery.ConfigKey)
	cases := []struct {
		name        string
		usd, custom float64
	}{
		{"USD NaN", math.NaN(), 0}, {"USD +Inf", math.Inf(1), 0}, {"USD -Inf", math.Inf(-1), 0},
		{"CUSTOM NaN", 0, math.NaN()}, {"CUSTOM +Inf", 0, math.Inf(1)}, {"CUSTOM -Inf", 0, math.Inf(-1)},
		{"negative USD", -1, 0}, {"negative CUSTOM", 0, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			saveReq := &v1.SaveBalanceQueryConfigRequest{Curl: curl, UsdExchangeRate: tc.usd, CustomCurrencyExchangeRate: tc.custom}
			if response, err := service.SaveBalanceQueryConfig(ctx, connect.NewRequest(saveReq)); response != nil || connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("invalid rate Save returned %v, %v", response, err)
			}
			if config.Get(balancequery.ConfigKey) != before {
				t.Fatal("invalid rate Save modified existing config")
			}
			testReq := &v1.TestBalanceQueryConfigRequest{Curl: curl, ApiKey: key, UsdExchangeRate: tc.usd, CustomCurrencyExchangeRate: tc.custom}
			if response, err := service.TestBalanceQueryConfig(ctx, connect.NewRequest(testReq)); err != nil || response.Msg.Ok || !strings.Contains(response.Msg.Message, "汇率必须是有限的非负数") {
				t.Fatalf("invalid rate Test returned %v, %v", response, err)
			}
			if config.Get(balancequery.ConfigKey) != before {
				t.Fatal("invalid rate Test modified existing config")
			}
		})
	}
	stored, err := balancequery.Load(config.Get)
	if err != nil || stored.Curl != curl || stored.APIKey != key {
		t.Fatal("original template or key was lost")
	}
}

type unavailableBalanceReferences struct{ err error }

func (r unavailableBalanceReferences) BalanceProviders(context.Context) []balancequery.Provider {
	return nil
}

func (r unavailableBalanceReferences) BalanceRequest(context.Context, balancequery.Config, bool) (string, error) {
	return "", r.err
}

func TestBalanceQueryConfigReportsDisabledModelProviderAsUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name string
		refs balancequery.References
	}{
		{"retired lifecycle", unavailableBalanceReferences{err: pluginlife.ErrRetired}},
		{"missing operation", unavailableBalanceReferences{err: pluginlife.ErrOperation}},
		{"missing references", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "instance.env")
			config, err := instanceconfig.Open(path, false)
			if err != nil {
				t.Fatal(err)
			}
			scope := runtimescope.New(config, nil, nil)
			t.Cleanup(scope.Cancel)
			const providerCurl = "curl https://example.invalid/v1/user/balance -H 'Authorization: Bearer {{API_KEY}}'"
			raw, _ := json.Marshal(balancequery.Config{ProviderID: "fixture-provider", Curl: providerCurl})
			if err := config.Update(balancequery.ConfigKey, string(raw), false); err != nil {
				t.Fatal(err)
			}
			service := New(&llm.Engine{Scope: scope}, "test", "").WithCatalog(nil, tc.refs)
			ctx := context.Background()
			response, err := service.GetBalanceQueryConfig(ctx, connect.NewRequest(&v1.GetBalanceQueryConfigRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			if response.Msg.ApiKeyConfigured || len(response.Msg.Providers) != 0 || response.Msg.ProviderId != "fixture-provider" {
				t.Fatalf("unavailable provider metadata: %v", response.Msg)
			}
			public, _ := protojson.Marshal(response.Msg)
			if strings.Contains(string(public), pluginlife.ErrRetired.Error()) || strings.Contains(string(public), pluginlife.ErrOperation.Error()) {
				t.Fatalf("lifecycle internals leaked: %s", public)
			}
			if _, err := service.SaveBalanceQueryConfig(ctx, connect.NewRequest(&v1.SaveBalanceQueryConfigRequest{Curl: providerCurl, ProviderId: "fixture-provider"})); connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), balancequery.ErrProviderUnavailable.Error()) || strings.Contains(err.Error(), pluginlife.ErrRetired.Error()) || strings.Contains(err.Error(), pluginlife.ErrOperation.Error()) {
				t.Fatalf("save unavailable provider error: %v", err)
			}
			tested, err := service.TestBalanceQueryConfig(ctx, connect.NewRequest(&v1.TestBalanceQueryConfigRequest{Curl: providerCurl, ProviderId: "fixture-provider"}))
			if err != nil || tested.Msg.Ok || tested.Msg.Message != balancequery.ErrProviderUnavailable.Error() {
				t.Fatalf("test unavailable provider: %v, %v", tested, err)
			}
			// Returning to manual credentials never consults the model provider.
			const manualCurl = "curl http://127.0.0.1:1/balance -H 'Authorization: Bearer {{API_KEY}}'"
			saved, err := service.SaveBalanceQueryConfig(ctx, connect.NewRequest(&v1.SaveBalanceQueryConfigRequest{Curl: manualCurl, ApiKey: "synthetic-manual-key"}))
			if err != nil || !saved.Msg.ApiKeyConfigured || saved.Msg.ProviderId != "" {
				t.Fatalf("manual credentials depended on references: %v, %v", saved, err)
			}
		})
	}
}
