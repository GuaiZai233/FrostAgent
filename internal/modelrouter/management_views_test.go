package modelrouter

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestManagementViewsProjectPublishedRoutesWithoutSecrets(t *testing.T) {
	db := catalogTestDB(t, storage.SQLite)
	seedCatalog(t, db, "https://shared.invalid/v1")
	routes := NewSQL(db, "instance-a")
	cfg := routes.Draft()
	cfg.GlobalBindings[WorkloadDialogue] = Binding{Mode: BindingModel, ModelID: "model-a"}
	cfg.GlobalBindings[WorkloadVision] = Binding{Mode: BindingFollowDialogue}
	cfg.GlobalBindings[WorkloadSubagent] = Binding{Mode: BindingModel, ModelID: "model-b"}
	cfg.GroupOverrides = []GroupOverride{{
		Platform: "OneBot", GroupID: "synthetic-group",
		Bindings: map[Workload]Binding{WorkloadDialogue: {Mode: BindingModel, ModelID: "model-b"}},
	}}
	if err := routes.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := routes.Publish(); err != nil {
		t.Fatal(err)
	}

	inspection, err := InspectRoutes(t.Context(), db, "instance-a", "memory-extract")
	if err != nil {
		t.Fatal(err)
	}
	if inspection.Revision != 1 || len(inspection.GroupOverrides) != 1 ||
		len(inspection.Routes) != 1 || inspection.Routes[0].Name != WorkloadMemoryExtract ||
		inspection.Routes[0].Status != "unavailable" || inspection.Routes[0].Reason == "" {
		t.Fatalf("filtered route inspection: %+v", inspection)
	}
	raw, err := json.Marshal(inspection)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"synthetic-old-key", "https://shared.invalid/v1"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatal("route inspection leaked provider details")
		}
	}

	all, err := InspectRoutes(t.Context(), db, "instance-a", "")
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[Workload]RouteView, len(all.Routes))
	for _, route := range all.Routes {
		byName[route.Name] = route
	}
	vision := byName[WorkloadVision]
	if vision.Status != "available" || !vision.Inherited || vision.ModelID != "model-a" ||
		vision.EndpointID != "shared" || vision.UpstreamModel != "upstream-a" {
		t.Fatalf("follow-dialogue route: %+v", vision)
	}
	if subagent := byName[WorkloadSubagent]; subagent.Status != "available" || subagent.Inherited ||
		subagent.ModelID != "model-b" || subagent.UpstreamModel != "upstream-b" {
		t.Fatalf("direct route: %+v", subagent)
	}
	if _, err := InspectRoutes(t.Context(), db, "instance-a", "synthetic-unknown"); !errors.Is(err, ErrUnknownWorkload) {
		t.Fatalf("unknown workload: %v", err)
	}

	diagnostic := DiagnoseRouter(t.Context(), db, "instance-a")
	if diagnostic.Status != "ok" || diagnostic.Reason != "observed configuration" {
		t.Fatalf("healthy diagnostic: %+v", diagnostic)
	}
	rows, ok := diagnostic.Evidence.([]map[string]any)
	if !ok || len(rows) != len(Workloads) {
		t.Fatalf("diagnostic evidence: %#v", diagnostic.Evidence)
	}
	for _, row := range rows {
		status := row["status"]
		if status != "ok" && status != "disabled" {
			t.Errorf("route %v status %v", row["name"], status)
		}
		if status == "ok" && row["credential_configured"] != true {
			t.Errorf("route %v missing credential metadata: %v", row["name"], row)
		}
	}
	raw, err = json.Marshal(diagnostic)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "synthetic-old-key") || strings.Contains(string(raw), "https://shared.invalid/v1") {
		t.Fatal("diagnostic leaked provider details")
	}
}

func TestManagementViewsSeparateRouteReadsFromCredentialPresence(t *testing.T) {
	for _, backend := range []storage.Backend{storage.SQLite, storage.Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			db := catalogTestDB(t, backend)
			seedCatalog(t, db, "https://shared.invalid/v1")
			routes := NewSQL(db, "instance-a")
			publish := func(model string) {
				t.Helper()
				cfg := routes.Draft()
				cfg.GlobalBindings[WorkloadDialogue] = Binding{Mode: BindingModel, ModelID: model}
				if err := routes.SaveDraft(cfg); err != nil {
					t.Fatal(err)
				}
				if _, err := routes.Publish(); err != nil {
					t.Fatal(err)
				}
			}
			publish("model-a")
			publish("model-b")
			if _, err := db.SQL.Exec(`UPDATE provider_secrets SET secret = ''`); err != nil {
				t.Fatal(err)
			}
			diag := DiagnoseRouter(t.Context(), db, "instance-a")
			if diag.Status != "failed" {
				t.Fatalf("empty key: %+v", diag)
			}
			for _, row := range diag.Evidence.([]map[string]any) {
				if row["model_id"] == "model-b" && row["credential_configured"] != false {
					t.Fatalf("inaccurate credential flag: %+v", row)
				}
			}
			// A route inspection must work even if credential storage cannot be queried.
			if _, err := db.SQL.Exec(`ALTER TABLE provider_secrets RENAME TO unavailable_secrets`); err != nil {
				t.Fatal(err)
			}
			view, err := InspectRoutes(t.Context(), db, "instance-a", "dialogue")
			if err != nil || view.Revision != 2 || len(view.Routes) != 1 || view.Routes[0].ModelID != "model-b" {
				t.Fatalf("route inspection touched secrets or mixed revisions: %+v %v", view, err)
			}
			if diag := DiagnoseRouter(t.Context(), db, "instance-a"); diag.Status != "unavailable" {
				t.Fatalf("credential metadata failure: %+v", diag)
			}
			if _, err := db.SQL.Exec(`ALTER TABLE model_bindings RENAME TO unavailable_bindings`); err != nil {
				t.Fatal(err)
			}
			if _, err := InspectRoutes(t.Context(), db, "instance-a", "dialogue"); err == nil || errors.Is(err, ErrUnknownWorkload) {
				t.Fatalf("lost published configuration error: %v", err)
			}
		})
	}
}

func TestManagementViewsReportUnavailableWithoutPublishedCatalog(t *testing.T) {
	if diagnostic := DiagnoseRouter(nil, nil, ""); diagnostic.Status != "unavailable" || diagnostic.Reason != "model configuration unavailable" {
		t.Fatalf("absent storage diagnostic: %+v", diagnostic)
	}
}
