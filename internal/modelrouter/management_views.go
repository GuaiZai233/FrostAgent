package modelrouter

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// ErrUnknownWorkload reports an inspection filter that names no workload.
var ErrUnknownWorkload = errors.New("unknown workload")

// RouteView is the read-only management projection of one workload binding.
type RouteView struct {
	Name           Workload `json:"name"`
	Binding        Binding  `json:"binding"`
	Inherited      bool     `json:"inherited"`
	RuntimeApplied bool     `json:"runtime_applied"`
	Status         string   `json:"status"`
	Reason         string   `json:"reason,omitempty"`
	ModelID        string   `json:"model_id,omitempty"`
	EndpointID     string   `json:"endpoint_id,omitempty"`
	UpstreamModel  string   `json:"upstream_model,omitempty"`
}

// RouteInspection is the published route projection for one instance.
type RouteInspection struct {
	Revision       int64           `json:"revision"`
	Routes         []RouteView     `json:"routes"`
	GroupOverrides []GroupOverride `json:"group_overrides"`
}

// readPublishedView never constructs a runtime manager or a secret backend.
// All rows used by this projection come from a single publication.
func readPublishedView(ctx context.Context, db *storage.DB, instanceID string, diagnostics bool) (Configuration, error) {
	if db == nil {
		return Configuration{}, errors.New("model configuration unavailable")
	}
	if err := lockSnapshot(ctx, db.ModelRouterMu.RLock, db.ModelRouterMu.TryRLock); err != nil {
		return Configuration{}, err
	}
	defer db.ModelRouterMu.RUnlock()
	opts := &sql.TxOptions{ReadOnly: true}
	if db.Backend == storage.Postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := db.SQL.BeginTx(ctx, opts)
	if err != nil {
		return Configuration{}, err
	}
	defer tx.Rollback()
	cfg, err := readCatalogTx(ctx, tx)
	if err != nil {
		return Configuration{}, err
	}
	if instanceID != "" {
		cfg.Revision = 0
		err = tx.QueryRowContext(ctx, db.Bind(`SELECT revision FROM model_revisions WHERE instance_id = ?`), instanceID).Scan(&cfg.Revision)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Configuration{}, err
		}
	}
	if err := readPublishedBindings(ctx, db, tx, instanceID, &cfg); err != nil {
		return Configuration{}, err
	}
	if diagnostics {
		for i := range cfg.Endpoints {
			ep := &cfg.Endpoints[i]
			switch ep.APIKeySource {
			case APIKeyStorageManual:
				if err := tx.QueryRowContext(ctx, db.Bind(`SELECT EXISTS(SELECT 1 FROM provider_secrets WHERE ref = ? AND secret <> '')`), ep.APIKeyRef).Scan(&ep.APIKeyConfigured); err != nil {
					return Configuration{}, err
				}
			case APIKeyStorageWindowsCredentialManager:
				ep.APIKeyConfigured = windowsCredentialConfigured(ep.APIKeyRef)
			}
		}
	}
	return cfg, ctx.Err()
}

// InspectRoutes reads published bindings for the management inspection view.
// It opens the catalog read-only and never consults drafts or credentials.
func InspectRoutes(ctx context.Context, db *storage.DB, instanceID, filter string) (RouteInspection, error) {
	config, err := readPublishedView(ctx, db, instanceID, false)
	if err != nil {
		return RouteInspection{}, err
	}
	selected := strings.ReplaceAll(filter, "-", "_")
	routes := []RouteView{}
	for _, workload := range Workloads {
		if selected != "" && selected != string(workload) {
			continue
		}
		binding, inherited := effectiveBinding(config, workload, Scope{})
		route := RouteView{
			Name: workload, Binding: binding, Inherited: inherited,
			RuntimeApplied: RuntimeApplied(workload), Status: "unavailable",
		}
		if target, err := resolveConfiguration(config, workload, Scope{}); err != nil {
			route.Reason = err.Error()
		} else {
			route.Status = "available"
			route.ModelID = target.ModelID
			route.EndpointID = target.EndpointID
			route.UpstreamModel = target.UpstreamModel
		}
		routes = append(routes, route)
	}
	if selected != "" && len(routes) == 0 {
		return RouteInspection{}, ErrUnknownWorkload
	}
	return RouteInspection{Revision: config.Revision, Routes: routes, GroupOverrides: config.GroupOverrides}, nil
}

// RouterDiagnostic is the observed configuration status of the model router.
type RouterDiagnostic struct {
	Status   string
	Reason   string
	Evidence any
}

// DiagnoseRouter reports route health from the published catalog. This is an
// operator observation and performs no model request.
func DiagnoseRouter(ctx context.Context, db *storage.DB, instanceID string) RouterDiagnostic {
	unavailable := RouterDiagnostic{Status: "unavailable", Reason: "model configuration unavailable"}
	active, err := readPublishedView(ctx, db, instanceID, true)
	if err != nil {
		return unavailable
	}
	status := "ok"
	routes := []map[string]any{}
	for _, workload := range Workloads {
		target, err := resolveConfiguration(active, workload, Scope{})
		route := map[string]any{"name": string(workload), "status": "ok"}
		switch {
		case errors.Is(err, ErrDisabled):
			route["status"] = "disabled"
		case err != nil:
			route["status"] = "failed"
			route["reason"] = err.Error()
			status = "failed"
		default:
			route["model_id"] = target.ModelID
			route["endpoint_id"] = target.EndpointID
			for _, endpoint := range active.Endpoints {
				if endpoint.ID == target.EndpointID {
					route["credential_configured"] = endpoint.APIKeyConfigured
					if !endpoint.APIKeyConfigured {
						route["status"] = "failed"
						status = "failed"
					}
				}
			}
		}
		routes = append(routes, route)
	}
	return RouterDiagnostic{Status: status, Reason: "observed configuration", Evidence: routes}
}
