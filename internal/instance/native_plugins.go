package instance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"slices"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// Native builtin desired state is non-authorizing host intent. It lives in the
// existing instance-scoped module_payloads store, travels with complete instance
// backups in modules.json, and defaults to enabled when absent (old data).
const nativeIntentModuleID = "frostagent.plugins.native"

type nativePluginIntent struct {
	Enabled *bool `json:"enabled"`
}

func nativeIntentDefaults(ids []string) map[string]bool {
	intents := make(map[string]bool, len(ids))
	for _, id := range ids {
		intents[id] = true
	}
	return intents
}

func decodeNativePluginIntent(data []byte) (bool, error) {
	var record nativePluginIntent
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil || record.Enabled == nil {
		return false, fmt.Errorf("invalid native plugin intent record")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return false, fmt.Errorf("invalid native plugin intent record")
	}
	return *record.Enabled, nil
}

func loadNativePluginIntents(ctx context.Context, db *storage.DB, instanceID string, ids []string) (map[string]bool, error) {
	intents := nativeIntentDefaults(ids)
	if db == nil || instanceID == "" {
		return intents, nil
	}
	rows, err := db.ModulePayloadsByModule(ctx, instanceID, nativeIntentModuleID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if _, known := intents[row.RecordID]; !known || row.FormatVersion != 1 {
			return nil, fmt.Errorf("unsupported native plugin intent record %q", row.RecordID)
		}
		enabled, err := decodeNativePluginIntent(row.Data)
		if err != nil {
			return nil, err
		}
		intents[row.RecordID] = enabled
	}
	return intents, nil
}

func saveNativePluginIntent(ctx context.Context, db *storage.DB, instanceID, id string, enabled bool) error {
	if db == nil || instanceID == "" {
		return fmt.Errorf("native plugin intent requires SQL storage")
	}
	data, err := json.Marshal(struct {
		Enabled bool `json:"enabled"`
	}{Enabled: enabled})
	if err != nil {
		return err
	}
	payload := storage.ModulePayload{
		ModuleID: nativeIntentModuleID, RecordID: id, FormatVersion: 1,
		Data: data, SHA256: storage.ModulePayloadDigest(data),
	}
	current, found, err := db.ModulePayloadByID(ctx, instanceID, nativeIntentModuleID, id)
	if err != nil {
		return err
	}
	var previous *storage.ModulePayloadRevision
	if found {
		revision := current.Revision()
		previous = &revision
	}
	return db.SaveModulePayload(ctx, instanceID, payload, previous)
}

func configureNativePluginPersistence(graph *pluginlife.Manager, db *storage.DB, instanceID string, ids []string) {
	if graph == nil || db == nil || instanceID == "" {
		return
	}
	graph.SetIntentPersister(func(ctx context.Context, id string, enabled bool) error {
		if !slices.Contains(ids, id) {
			return nil
		}
		return saveNativePluginIntent(ctx, db, instanceID, id, enabled)
	})
}

type nativePluginStatus struct {
	ID        string `json:"id"`
	Source    string `json:"source"`
	Version   string `json:"version"`
	Installed bool   `json:"installed"`
	Enabled   bool   `json:"enabled"`
	Active    bool   `json:"active"`
	State     string `json:"state"`
	Error     string `json:"error,omitempty"`
}

func nativePluginStatuses(graph *pluginlife.Manager, ids []string) []nativePluginStatus {
	statuses := make([]nativePluginStatus, 0, len(ids))
	for _, id := range ids {
		status, ok := graph.Status(id)
		item := nativePluginStatus{
			ID: id, Source: string(pluginlife.Native), Version: status.Version, Installed: ok,
			Enabled: status.Enabled, Active: status.State == pluginlife.Active, State: string(status.State),
		}
		if !ok {
			item.State = string(pluginlife.Disabled)
			item.Error = "native plugin unavailable"
		} else if status.Err != nil {
			switch {
			case errors.Is(status.Err, pluginlife.ErrCycle):
				item.Error = "dependency cycle"
			case status.State == pluginlife.Failed:
				item.Error = "runtime activation failed"
			default:
				item.Error = "native plugin unavailable"
			}
		}
		statuses = append(statuses, item)
	}
	return statuses
}

func writeNativePluginError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	message := "native plugin update failed; refresh status before retrying"
	switch {
	case errors.Is(err, ErrBusy), errors.Is(err, pluginlife.ErrConflict), errors.Is(err, storage.ErrModulePayloadConflict):
		code = http.StatusConflict
		message = "native plugin state changed; refresh before retrying"
	case errors.Is(err, ErrClosing):
		code = http.StatusServiceUnavailable
		message = ErrClosing.Error()
	case errors.Is(err, fs.ErrNotExist):
		code = http.StatusNotFound
		message = "instance not found"
	case errors.Is(err, pluginlife.ErrCycle):
		code = http.StatusBadRequest
		message = "native plugin enable rejected by dependency constraints"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func writeNativePluginBadRequest(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid native plugin operation"})
}

func (m *Manager) handleNativePlugins(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	if !pluginManagementAuthorized(w, r, m.mcpGetenv) {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var command struct {
		ID     string `json:"id"`
		Action string `json:"action"`
	}
	if r.Method == http.MethodPost {
		if err := jsonDecodeStrict(r, &command); err != nil || command.ID == "" ||
			(command.Action != "enable" && command.Action != "disable") {
			writeNativePluginBadRequest(w)
			return
		}
	}
	i, err := m.lookup(id)
	if err != nil {
		writeError(w, err)
		return
	}
	lock, unlock := i.op.TryRLock, i.op.RUnlock
	if r.Method == http.MethodPost {
		lock, unlock = i.op.TryLock, i.op.Unlock
	}
	if !lock() {
		writeError(w, ErrBusy)
		return
	}
	defer unlock()
	if current, err := m.lookup(id); err != nil || current != i {
		writeError(w, ErrBusy)
		return
	}
	if m.shutdown.Err() != nil {
		writeError(w, ErrClosing)
		return
	}
	if r.Method == http.MethodPost {
		if err := m.rejectDeleting(id); err != nil {
			writeError(w, err)
			return
		}
	}
	i.mu.RLock()
	rt := i.runtime
	i.mu.RUnlock()
	if rt == nil || rt.assembly == nil || rt.assembly.lifecycle == nil {
		if r.Method == http.MethodPost {
			ids, err := m.nativePluginIDs(i)
			if err != nil {
				writeNativePluginError(w, err)
				return
			}
			if !slices.Contains(ids, command.ID) {
				writeNativePluginBadRequest(w)
				return
			}
		}
		writeNativePluginError(w, ErrBusy)
		return
	}
	graph := rt.assembly.lifecycle
	ids := rt.assembly.nativeIDs
	if r.Method == http.MethodPost {
		if !slices.Contains(ids, command.ID) {
			writeNativePluginBadRequest(w)
			return
		}
		if command.Action == "disable" {
			err = graph.Disable(command.ID)
		} else {
			err = graph.Enable(r.Context(), command.ID)
		}
		if err != nil {
			writeNativePluginError(w, err)
			return
		}
	}
	writeJSON(w, map[string]any{"plugins": nativePluginStatuses(graph, ids)})
}
