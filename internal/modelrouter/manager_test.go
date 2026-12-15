package modelrouter

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveDraftPreservesGlobalReflectionFollowDialogue(t *testing.T) {
	manager := New(filepath.Join(t.TempDir(), "model_router.json"))

	if err := manager.SaveDraft(manager.Draft()); err != nil {
		t.Fatalf("save default draft: %v", err)
	}

	binding := manager.Draft().GlobalBindings[WorkloadReflection]
	if binding.Mode != BindingFollowDialogue {
		t.Fatalf("reflection mode = %q, want %q", binding.Mode, BindingFollowDialogue)
	}
}

func TestFollowDialogueUsesEffectiveGroupDialogue(t *testing.T) {
	cfg := defaultConfiguration()
	cfg.Endpoints = []Endpoint{{ID: "endpoint", DisplayName: "Endpoint", BaseURL: "https://example.com/v1", Enabled: true}}
	cfg.Models = []Model{
		{ID: "global", DisplayName: "Global", EndpointID: "endpoint", UpstreamModel: "global", Enabled: true},
		{ID: "group", DisplayName: "Group", EndpointID: "endpoint", UpstreamModel: "group", Enabled: true},
	}
	cfg.GlobalBindings[WorkloadDialogue] = Binding{Mode: BindingModel, ModelID: "global"}
	cfg.GlobalBindings[WorkloadVision] = Binding{Mode: BindingFollowDialogue}
	cfg.GroupOverrides = []GroupOverride{{
		Platform: "onebot",
		GroupID:  "123",
		Bindings: map[Workload]Binding{WorkloadDialogue: {Mode: BindingModel, ModelID: "group"}},
	}}

	target, err := resolveConfiguration(cfg, WorkloadVision, Scope{Platform: "onebot", GroupID: "123"})
	if err != nil {
		t.Fatalf("resolve vision: %v", err)
	}
	if target.ModelID != "group" {
		t.Fatalf("vision model = %q, want group dialogue model", target.ModelID)
	}
}

func TestModelDisplayNamesAreScopedToEndpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model_router.json")
	manager := New(path)
	cfg := manager.Draft()
	cfg.Endpoints = []Endpoint{
		{ID: "a", DisplayName: "Alpha", BaseURL: "https://alpha.invalid", Enabled: true},
		{ID: "b", DisplayName: "Beta", BaseURL: "https://beta.invalid", Enabled: true},
	}
	cfg.Models = []Model{
		{ID: "first", DisplayName: "Flash", EndpointID: "a", UpstreamModel: "vendor/flash", Enabled: true},
		{ID: "second", DisplayName: "Flash", EndpointID: "b", UpstreamModel: "vendor/flash", Enabled: true},
	}
	cfg.GlobalBindings[WorkloadDialogue] = Binding{Mode: BindingModel, ModelID: "first"}
	group := Scope{Platform: "qq", GroupID: "fixture-group"}
	cfg.GroupOverrides = []GroupOverride{{Platform: group.Platform, GroupID: group.GroupID,
		Bindings: map[Workload]Binding{WorkloadDialogue: {Mode: BindingModel, ModelID: "second"}}}}
	if err := manager.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Publish(); err != nil {
		t.Fatal(err)
	}
	reloaded := New(path)
	for scope, want := range map[Scope]Model{{}: cfg.Models[0], group: cfg.Models[1]} {
		got, err := reloaded.Resolve(WorkloadDialogue, scope)
		if err != nil || got.ModelID != want.ID || got.EndpointID != want.EndpointID || got.UpstreamModel != want.UpstreamModel || got.ModelDisplayName != want.DisplayName {
			t.Fatalf("scope %+v resolved to %+v, %v, want %+v", scope, got, err, want)
		}
	}

	cfg = reloaded.Draft()
	cfg.Models[1].EndpointID = "a"
	cfg.Models[1].DisplayName = " flash "
	cfg.Models[1].UpstreamModel = "different"
	if err := reloaded.SaveDraft(cfg); err == nil || !strings.Contains(err.Error(), "Alpha/flash") {
		t.Fatalf("expected duplicate name on Alpha, got %v", err)
	}
	cfg = reloaded.Draft()
	cfg.Endpoints[1].DisplayName = " alpha "
	if err := reloaded.SaveDraft(cfg); err == nil || !strings.Contains(err.Error(), "endpoint display name") {
		t.Fatalf("expected global endpoint name conflict, got %v", err)
	}
}

func TestResolveModelDisplayName(t *testing.T) {
	names := make(ModelDisplayNames)
	names.add("fixture-chat[1m]", "Fixture Chat")
	names.add("fixture-retired", "Retired Model")
	for _, label := range []string{"First", "Second", "Third"} {
		names.add("fixture-shared", label)
	}
	for upstream, want := range map[string]string{
		"fixture-chat[1m]": "Fixture Chat",
		"fixture-retired":  "Retired Model",
		"fixture-shared":   "fixture-shared",
		"fixture-unknown":  "fixture-unknown",
		"":                 "",
	} {
		if got := names.Resolve(upstream); got != want {
			t.Errorf("Resolve(%q) = %q, want %q", upstream, got, want)
		}
	}
	var unavailable ModelDisplayNames
	if got := unavailable.Resolve("fixture-chat[1m]"); got != "fixture-chat[1m]" {
		t.Errorf("missing catalog resolved to %q", got)
	}
}

func TestResolveVisionBindingModes(t *testing.T) {
	for _, scopeName := range []string{"global", "group"} {
		for _, tc := range []struct {
			name        string
			binding     Binding
			globalModel string
			groupModel  string
			wantError   string
		}{
			{name: "unconfigured", groupModel: "global-vision"},
			{name: "inherit", binding: Binding{Mode: BindingInherit}, groupModel: "global-vision"},
			{name: "follow dialogue", binding: Binding{Mode: BindingFollowDialogue}, globalModel: "global-dialogue", groupModel: "group-dialogue"},
			{name: "model", binding: Binding{Mode: BindingModel, ModelID: "vision"}, globalModel: "vision", groupModel: "vision"},
			{name: "unavailable model", binding: Binding{Mode: BindingModel, ModelID: "missing-vision"}, wantError: `model target "missing-vision" is unavailable`},
			{name: "empty model binding", binding: Binding{Mode: BindingModel}, wantError: "vision model binding has no model target"},
			{name: "disabled", binding: Binding{Mode: BindingDisabled}},
		} {
			t.Run(scopeName+"/"+tc.name, func(t *testing.T) {
				cfg := defaultConfiguration()
				cfg.Endpoints = []Endpoint{{ID: "endpoint", Enabled: true}}
				cfg.Models = []Model{
					{ID: "global-dialogue", EndpointID: "endpoint", Enabled: true},
					{ID: "group-dialogue", EndpointID: "endpoint", Enabled: true},
					{ID: "global-vision", EndpointID: "endpoint", Enabled: true},
					{ID: "vision", EndpointID: "endpoint", Enabled: true},
				}
				cfg.GlobalBindings[WorkloadDialogue] = Binding{Mode: BindingModel, ModelID: "global-dialogue"}
				delete(cfg.GlobalBindings, WorkloadVision)
				var scope Scope
				wantModel := tc.globalModel
				if scopeName == "group" {
					scope = Scope{Platform: "onebot", GroupID: "synthetic-group"}
					cfg.GlobalBindings[WorkloadVision] = Binding{Mode: BindingModel, ModelID: "global-vision"}
					overrides := map[Workload]Binding{WorkloadDialogue: {Mode: BindingModel, ModelID: "group-dialogue"}}
					if tc.binding.Mode != "" {
						overrides[WorkloadVision] = tc.binding
					}
					cfg.GroupOverrides = []GroupOverride{{Platform: "qq", GroupID: scope.GroupID, Bindings: overrides}}
					wantModel = tc.groupModel
				} else if tc.binding.Mode != "" {
					cfg.GlobalBindings[WorkloadVision] = tc.binding
				}
				normalizeConfiguration(&cfg)
				snapshot := &Snapshot{config: cfg}
				wantMode := tc.binding.Mode
				if wantMode == "" || wantMode == BindingInherit {
					wantMode = BindingDisabled
					if scopeName == "group" {
						wantMode = BindingModel
					}
				}
				if mode, err := snapshot.BindingMode(WorkloadVision, scope); err != nil || mode != wantMode {
					t.Fatalf("vision binding mode = %q, %v, want %q", mode, err, wantMode)
				}
				target, err := snapshot.Resolve(WorkloadVision, scope)
				switch {
				case tc.wantError != "":
					if err == nil || !strings.Contains(err.Error(), tc.wantError) {
						t.Fatalf("expected vision route error %q, got %+v, %v", tc.wantError, target, err)
					}
				case wantModel == "":
					if !errors.Is(err, ErrDisabled) {
						t.Fatalf("expected disabled vision, got %+v, %v", target, err)
					}
				default:
					if err != nil || target.ModelID != wantModel {
						t.Fatalf("vision = %+v, %v, want %s", target, err, wantModel)
					}
				}
			})
		}
	}
}

func TestResolvedTargetCarriesModelCapabilities(t *testing.T) {
	cfg := defaultConfiguration()
	cfg.Endpoints = []Endpoint{{ID: "endpoint", DisplayName: "Endpoint", BaseURL: "https://example.com/v1", Enabled: true}}
	cfg.Models = []Model{{
		ID: "dialogue", DisplayName: "Dialogue", EndpointID: "endpoint", UpstreamModel: "dialogue", Enabled: true,
		Capabilities: []string{"text", "Vision"},
	}}
	cfg.GlobalBindings[WorkloadDialogue] = Binding{Mode: BindingModel, ModelID: "dialogue"}

	target, err := resolveConfiguration(cfg, WorkloadDialogue, Scope{Platform: "onebot"})
	if err != nil {
		t.Fatalf("resolve dialogue: %v", err)
	}
	if !target.HasCapability(" vision ") {
		t.Fatalf("resolved target lost vision capability: %+v", target.Capabilities)
	}
	if target.HasCapability("audio") {
		t.Fatal("unexpected audio capability")
	}
}

func TestGroupOverridePlatformParity(t *testing.T) {
	cfg := defaultConfiguration()
	cfg.Endpoints = []Endpoint{{ID: "endpoint", DisplayName: "Endpoint", BaseURL: "https://example.com/v1", Enabled: true}}
	cfg.Models = []Model{
		{ID: "global", DisplayName: "Global", EndpointID: "endpoint", UpstreamModel: "global", Enabled: true},
		{ID: "group_custom", DisplayName: "Group Custom", EndpointID: "endpoint", UpstreamModel: "group_custom", Enabled: true},
	}
	cfg.GlobalBindings[WorkloadDialogue] = Binding{Mode: BindingModel, ModelID: "global"}
	// Override configured with platform "qq"
	cfg.GroupOverrides = []GroupOverride{{
		Platform: "qq",
		GroupID:  "test_grp_42",
		Bindings: map[Workload]Binding{WorkloadDialogue: {Mode: BindingModel, ModelID: "group_custom"}},
	}}

	// Resolving under the canonical QQ platform
	targetQQ, err := resolveConfiguration(cfg, WorkloadDialogue, Scope{Platform: "qq", GroupID: "test_grp_42"})
	if err != nil {
		t.Fatalf("resolve QQ scope: %v", err)
	}
	if targetQQ.ModelID != "group_custom" {
		t.Fatalf("QQ target model = %q, want group_custom", targetQQ.ModelID)
	}

	// Resolving under native OneBot's "onebot"
	targetOneBot, err := resolveConfiguration(cfg, WorkloadDialogue, Scope{Platform: "onebot", GroupID: "test_grp_42"})
	if err != nil {
		t.Fatalf("resolve onebot scope: %v", err)
	}
	if targetOneBot.ModelID != "group_custom" {
		t.Fatalf("onebot target model = %q, want group_custom", targetOneBot.ModelID)
	}
	for _, platform := range []string{"aiocqhttp", "astrbot"} {
		target, err := resolveConfiguration(cfg, WorkloadDialogue, Scope{Platform: platform, GroupID: "test_grp_42"})
		if err != nil || target.ModelID != "global" {
			t.Fatalf("retired platform %q inherited the QQ override: %+v, %v", platform, target, err)
		}
		cfg.GroupOverrides[0].Platform = platform
		target, err = resolveConfiguration(cfg, WorkloadDialogue, Scope{Platform: "onebot", GroupID: "test_grp_42"})
		if err != nil || target.ModelID != "global" {
			t.Fatalf("OneBot inherited the retired %q override: %+v, %v", platform, target, err)
		}
		cfg.GroupOverrides[0].Platform = "qq"
	}
}

func TestUnconfiguredCopiedCredentialIsPlannedAsDeletion(t *testing.T) {
	actions := PlanCredentialPromotions(
		"guaitech.frostagent/transaction/a1b2c3d4/test",
		[]CredentialChange{{Target: "guaitech.frostagent/endpoint/endpoint_test"}},
		nil,
	)
	if len(actions) != 1 || !actions[0].Delete || actions[0].StagedTarget != "" {
		t.Fatalf("empty credential must not depend on a nonexistent staged secret: %+v", actions)
	}
}

func TestGroupOverrideDuplicateQQPlatformConflict(t *testing.T) {
	cfg := defaultConfiguration()
	cfg.Endpoints = []Endpoint{{ID: "endpoint", DisplayName: "Endpoint", BaseURL: "https://example.com/v1", Enabled: true}}
	cfg.Models = []Model{
		{ID: "m1", DisplayName: "Model 1", EndpointID: "endpoint", UpstreamModel: "m1", Enabled: true},
		{ID: "m2", DisplayName: "Model 2", EndpointID: "endpoint", UpstreamModel: "m2", Enabled: true},
	}
	cfg.GlobalBindings[WorkloadDialogue] = Binding{Mode: BindingModel, ModelID: "m1"}

	// Two overrides targeting the same logical QQ group via different transport aliases
	cfg.GroupOverrides = []GroupOverride{
		{
			Platform: "onebot",
			GroupID:  "group_999",
			Bindings: map[Workload]Binding{WorkloadDialogue: {Mode: BindingModel, ModelID: "m1"}},
		},
		{
			Platform: "qq",
			GroupID:  "group_999",
			Bindings: map[Workload]Binding{WorkloadDialogue: {Mode: BindingModel, ModelID: "m2"}},
		},
	}

	normalizeConfiguration(&cfg)
	err := validateConfiguration(cfg)
	if err == nil {
		t.Fatalf("expected validation error for conflicting QQ platform group overrides, got nil")
	}
	if !strings.Contains(err.Error(), "conflicts with canonical QQ platform override") {
		t.Fatalf("unexpected error message: %v", err)
	}
}
