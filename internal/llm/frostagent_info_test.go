package llm

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter/modeltest"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
)

// newRoutedRouter builds a router through the public draft/save/publish path.
// The dialogue binding is configured by the caller via mutate.
func newRoutedRouter(t *testing.T, mutate func(cfg *modelrouter.Configuration)) *modelrouter.Manager {
	t.Helper()
	router := modelrouter.New(filepath.Join(t.TempDir(), "router.json"))
	cfg := router.Draft()
	cfg.Endpoints = []modelrouter.Endpoint{{ID: "endpoint", DisplayName: "Endpoint", BaseURL: "https://example.invalid/v1", Enabled: true}}
	cfg.Models = []modelrouter.Model{
		{ID: "global", DisplayName: "Global", EndpointID: "endpoint", UpstreamModel: "global-upstream", Enabled: true},
		{ID: "group", DisplayName: "Group", EndpointID: "endpoint", UpstreamModel: "group-upstream", Enabled: true},
	}
	mutate(&cfg)
	if err := router.SaveDraft(cfg); err != nil {
		t.Fatalf("save draft: %v", err)
	}
	if _, err := router.Publish(); err != nil {
		t.Fatalf("publish: %v", err)
	}
	return router
}

func groupDialogueOverride(modelID string) modelrouter.GroupOverride {
	return modelrouter.GroupOverride{
		Platform: "onebot",
		GroupID:  "123",
		Bindings: map[modelrouter.Workload]modelrouter.Binding{
			modelrouter.WorkloadDialogue: {Mode: modelrouter.BindingModel, ModelID: modelID},
		},
	}
}

func runCtxFor(ctx context.Context, models *modelservice.Client, scope modelservice.Scope) context.Context {
	snapshot := models.Snapshot(ctx)
	return WithRunContext(models.WithSnapshot(ctx, snapshot), RunContext{
		RouteScope:    scope,
		RouteSnapshot: snapshot,
	})
}

func TestDialogueModelForRunHonorsGroupOverrideOverGlobal(t *testing.T) {
	router := newRoutedRouter(t, func(cfg *modelrouter.Configuration) {
		cfg.GlobalBindings[modelrouter.WorkloadDialogue] = modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: "global"}
		cfg.GroupOverrides = []modelrouter.GroupOverride{groupDialogueOverride("group")}
	})

	models := modeltest.Client(t, router)
	got, display, err := DialogueModelForRun(runCtxFor(t.Context(), models, modelservice.Scope{Platform: "onebot", GroupID: "123"}), models)
	if err != nil {
		t.Fatalf("group request: %v", err)
	}
	if got != "group-upstream" || display != "Group" {
		t.Fatalf("group request reported %q / %q, want the group override model", got, display)
	}

	got, display, err = DialogueModelForRun(runCtxFor(t.Context(), models, modelservice.Scope{Platform: "onebot", GroupID: "999"}), models)
	if err != nil {
		t.Fatalf("other group request: %v", err)
	}
	if got != "global-upstream" || display != "Global" {
		t.Fatalf("unrelated group reported %q / %q, want the global model", got, display)
	}
}

func TestDialogueModelForRunReportsGroupOnlyBinding(t *testing.T) {
	router := newRoutedRouter(t, func(cfg *modelrouter.Configuration) {
		cfg.GlobalBindings[modelrouter.WorkloadDialogue] = modelrouter.Binding{Mode: modelrouter.BindingDisabled}
		cfg.GroupOverrides = []modelrouter.GroupOverride{groupDialogueOverride("group")}
	})

	models := modeltest.Client(t, router)
	got, display, err := DialogueModelForRun(runCtxFor(t.Context(), models, modelservice.Scope{Platform: "onebot", GroupID: "123"}), models)
	if err != nil {
		t.Fatalf("group-only binding reported unavailable: %v", err)
	}
	if got != "group-upstream" || display != "Group" {
		t.Fatalf("group-only binding reported %q / %q", got, display)
	}

	if _, _, err := DialogueModelForRun(runCtxFor(t.Context(), models, modelservice.Scope{Platform: "onebot", GroupID: "999"}), models); err == nil {
		t.Fatal("ungrouped request should be disabled when only the group binding is enabled")
	}
}

func TestDialogueModelForRunWithoutRequestUsesGlobalRoute(t *testing.T) {
	router := newRoutedRouter(t, func(cfg *modelrouter.Configuration) {
		cfg.GlobalBindings[modelrouter.WorkloadDialogue] = modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: "global"}
		cfg.GroupOverrides = []modelrouter.GroupOverride{groupDialogueOverride("group")}
	})
	got, display, err := DialogueModelForRun(t.Context(), modeltest.Client(t, router))
	if err != nil {
		t.Fatalf("out-of-band query: %v", err)
	}
	if got != "global-upstream" || display != "Global" {
		t.Fatalf("out-of-band query reported %q / %q, want the global model", got, display)
	}
}

func TestDialogueModelForRunWithoutModelServiceIsUnavailable(t *testing.T) {
	if _, _, err := DialogueModelForRun(context.Background(), nil); err == nil {
		t.Fatal("nil model service should be reported as unavailable")
	}
}
