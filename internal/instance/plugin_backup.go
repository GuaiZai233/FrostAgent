package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/backup"
	"github.com/GuaiZai233/FrostAgent/internal/managementauth"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
)

func jsonDecodeStrict(r *http.Request, dst any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
	if err != nil {
		return err
	}
	if len(body) > 1<<20 {
		return fmt.Errorf("request body too large")
	}
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return fmt.Errorf("trailing content")
	}
	return nil
}

func ioReadAllLimited(r *http.Request, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("request body too large")
	}
	return data, nil
}

func pluginManagementAuthorized(w http.ResponseWriter, r *http.Request, getenv func(string) string) bool {
	if managementauth.Authorize(r.Context(), r.Header, getenv) == nil {
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
	return false
}

func (m *Manager) pluginMergeLookup(i *managed, ids []string) pluginbackup.MergeLookup {
	capabilities := make(map[string]pluginbackup.MergeCapability, len(ids))
	if i != nil {
		i.mu.Lock()
		rt := i.runtime
		i.mu.Unlock()
		if rt != nil && rt.assembly != nil && rt.assembly.lifecycle != nil {
			for _, id := range ids {
				fn, version, ok := rt.assembly.lifecycle.MergeBackup(id)
				if ok {
					capabilities[id] = pluginbackup.JSONMergeCapability(fn, version)
				}
			}
		}
	}
	return func(pluginID string) (pluginbackup.MergeCapability, bool) {
		capability, ok := capabilities[pluginID]
		return capability, ok
	}
}

type PluginRestorePreview struct {
	ID                    string   `json:"id"`
	Version               string   `json:"version,omitempty"`
	Source                string   `json:"source,omitempty"`
	StorageVersion        int      `json:"storageVersion"`
	TargetStorageVersion  int      `json:"targetStorageVersion"`
	Downgrade             bool     `json:"downgrade"`
	Installed             bool     `json:"installed"`
	EnabledIntent         bool     `json:"enabledIntent"`
	HasStorage            bool     `json:"hasStorage"`
	FileCount             int      `json:"fileCount"`
	AssetRefCount         int      `json:"assetRefCount"`
	MergeSupported        bool     `json:"mergeSupported"`
	MergeSupportedVersion int      `json:"mergeSupportedVersion,omitempty"`
	DefaultAction         string   `json:"defaultAction"`
	RecordAudit           []string `json:"recordAudit,omitempty"`
}

type PluginRestoreResult struct {
	Applied []string `json:"applied"`
	Skipped []string `json:"skipped"`
}

func parsePluginSelection(values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool)
	selected := []string{}
	for _, raw := range values {
		for _, item := range strings.Split(raw, ",") {
			id := strings.TrimSpace(item)
			if id == "" {
				return nil, fmt.Errorf("%w: explicit plugin selection is empty", pluginbackup.ErrInvalid)
			}
			if !pluginbackup.ValidPluginID(id) {
				return nil, fmt.Errorf("%w: invalid plugin id %q", pluginbackup.ErrInvalid, id)
			}
			if seen[id] {
				return nil, fmt.Errorf("%w: duplicate plugin selection %q", pluginbackup.ErrInvalid, id)
			}
			seen[id] = true
			selected = append(selected, id)
		}
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("%w: explicit plugin selection is empty", pluginbackup.ErrInvalid)
	}
	sort.Strings(selected)
	return selected, nil
}

func pluginRestoreSection(decoded backup.DecodedInstance) (*pluginbackup.Section, error) {
	if decoded.Plugins != nil {
		return decoded.Plugins, nil
	}
	return pluginbackup.LegacySection(decoded.Modules)
}

func (m *Manager) PreviewPluginRestore(ctx context.Context, id string, archive []byte) ([]PluginRestorePreview, error) {
	if m.db == nil {
		return nil, fmt.Errorf("plugin restore requires SQL storage")
	}
	i, err := m.lookup(id)
	if err != nil {
		return nil, err
	}
	decoded, err := backup.DecodeInstanceZIP(archive)
	if err != nil {
		return nil, err
	}
	section, err := pluginRestoreSection(decoded)
	if err != nil {
		return nil, err
	}
	out := []PluginRestorePreview{}
	if section == nil {
		return out, nil
	}
	ids := make([]string, 0, len(section.Plugins))
	for _, plugin := range section.Plugins {
		ids = append(ids, plugin.ID)
	}
	lookup := m.pluginMergeLookup(i, ids)
	for _, plugin := range section.Plugins {
		snapshotVersion := 0
		if plugin.Storage != nil {
			snapshotVersion = plugin.Storage.Version
		}
		targetVersion, err := pluginstorage.OwnerVersion(ctx, m.db, id, plugin.ID)
		if err != nil {
			return nil, err
		}
		capability, mergeSupported := pluginbackup.MergeCapabilityAvailable(plugin, targetVersion, lookup)
		item := PluginRestorePreview{
			ID: plugin.ID, Version: plugin.Version, Source: plugin.Source,
			StorageVersion: snapshotVersion, TargetStorageVersion: targetVersion,
			Downgrade:  !plugin.PreserveUnbackedData && targetVersion > snapshotVersion,
			HasStorage: plugin.Storage != nil, FileCount: len(plugin.Files),
			AssetRefCount: len(plugin.AssetRefs), MergeSupported: mergeSupported,
			MergeSupportedVersion: capability.SupportedVersion,
			DefaultAction:         string(pluginbackup.RestoreOverwrite),
		}
		if plugin.Record != nil {
			item.Installed = plugin.Record.Installed
			item.EnabledIntent = plugin.Record.EnabledIntent
			item.RecordAudit = append([]string(nil), plugin.Record.Audit...)
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

type stoppedPluginRuntime struct {
	runtime *Runtime
	mcp     *mcp.Manager
	enabled bool
}

func (m *Manager) stopRuntimeForPluginMutation(i *managed) stoppedPluginRuntime {
	state := stoppedPluginRuntime{}
	list, _ := m.List()
	for _, info := range list {
		if info.ID == i.id {
			state.enabled = info.Enabled
			break
		}
	}
	i.mu.Lock()
	state.runtime, state.mcp = i.runtime, i.mcp
	if state.runtime != nil {
		state.runtime.beginStop()
	}
	i.runtime, i.mcp = nil, nil
	i.mu.Unlock()
	if state.runtime != nil {
		state.runtime.Stop()
	}
	if state.mcp != nil {
		_ = state.mcp.Close()
	}
	return state
}

func (m *Manager) restoreRuntimeForPluginMutation(i *managed, state stoppedPluginRuntime) error {
	r, c, buildErr := m.buildFresh(i.id, i, state.enabled)
	if buildErr != nil && r != nil {
		r.Stop()
		r = nil
	}
	if buildErr == nil && state.enabled && i.mcp != nil {
		if err := i.mcp.SetRuntimeActive(true); err != nil {
			buildErr = err
			if r != nil {
				r.Stop()
				r = nil
			}
		}
	}
	if buildErr == nil && state.runtime != nil && state.runtime.Engine != nil && r != nil && r.Engine != nil {
		r.Engine.GroupManager.CarrySQLStoresFrom(state.runtime.Engine.GroupManager)
		r.Engine.MemoryEmbeddings.CarryIndexesFrom(state.runtime.Engine.MemoryEmbeddings)
		state.runtime.Engine.SessionManager.TransferSessionsTo(r.Engine.SessionManager)
		r.Engine.Awareness.CarryFrom(state.runtime.Engine.Awareness)
	}
	i.mu.Lock()
	i.runtime, i.config = r, c
	if r != nil {
		r.StartBackground()
	}
	i.mu.Unlock()
	if buildErr != nil {
		_ = m.update(i.id, func(info *Info) { info.Enabled = false; info.Error = buildErr.Error() })
	}
	return buildErr
}

// RestoreInstancePlugins restores plugin records and owner data from an
// instance archive into an existing instance using per-plugin choices.
func (m *Manager) RestoreInstancePlugins(id string, archive []byte, choices map[string]pluginbackup.RestorePolicy) (PluginRestoreResult, error) {
	result := PluginRestoreResult{Applied: []string{}, Skipped: []string{}}
	if m.db == nil {
		return result, fmt.Errorf("plugin restore requires SQL storage")
	}
	decoded, err := backup.DecodeInstanceZIP(archive)
	if err != nil {
		return result, err
	}
	section, err := pluginRestoreSection(decoded)
	if err != nil {
		return result, err
	}
	if section == nil || len(section.Plugins) == 0 {
		return result, fmt.Errorf("%w: archive contains no plugin data", pluginbackup.ErrInvalid)
	}
	i, err := m.lookup(id)
	if err != nil {
		return result, err
	}
	if !i.op.TryLock() {
		return result, ErrBusy
	}
	defer i.op.Unlock()
	if current, err := m.lookup(id); err != nil || current != i {
		return result, ErrBusy
	}
	if m.shutdown.Err() != nil {
		return result, ErrClosing
	}
	if err := m.rejectDeleting(id); err != nil {
		return result, err
	}
	if err := safeTree(m.dir(id)); err != nil {
		return result, err
	}
	sectionIDs := make([]string, 0, len(section.Plugins))
	for _, plugin := range section.Plugins {
		sectionIDs = append(sectionIDs, plugin.ID)
	}
	mergeLookup := m.pluginMergeLookup(i, sectionIDs)
	actions, err := pluginbackup.PlanRestoreWithOptions(context.Background(), m.db, id, section, choices, false,
		pluginbackup.RestoreOptions{MergeLookup: mergeLookup})
	if err != nil {
		return result, err
	}
	hasMutation := false
	for _, action := range actions {
		if action.Policy == pluginbackup.RestoreOverwrite || action.Policy == pluginbackup.RestoreMerge {
			hasMutation = true
			break
		}
	}
	if !hasMutation {
		for _, action := range actions {
			result.Skipped = append(result.Skipped, action.Plugin.ID)
		}
		sort.Strings(result.Skipped)
		return result, nil
	}
	state := m.stopRuntimeForPluginMutation(i)
	unlock, lockErr := pluginbackup.Lock(m.db, m.dir(id), id)
	var restoreErr error
	if lockErr != nil {
		restoreErr = lockErr
	} else {
		applied, err := pluginbackup.RestoreIntoWithOptions(context.Background(), m.db, id, m.dir(id),
			section, decoded.PluginFiles, decoded.PluginAssets, choices,
			pluginbackup.RestoreOptions{MergeLookup: mergeLookup})
		unlock()
		restoreErr = err
		if err == nil {
			result.Applied = applied
		}
	}
	rebuildErr := m.restoreRuntimeForPluginMutation(i, state)
	if restoreErr == nil {
		appliedSet := make(map[string]bool, len(result.Applied))
		for _, pluginID := range result.Applied {
			appliedSet[pluginID] = true
		}
		for _, plugin := range section.Plugins {
			if !appliedSet[plugin.ID] {
				result.Skipped = append(result.Skipped, plugin.ID)
			}
		}
		sort.Strings(result.Skipped)
	}
	return result, errors.Join(restoreErr, rebuildErr)
}

// PluginOwnerSummary is one owner's residual-data view for management.
type PluginOwnerSummary struct {
	PluginID       string                  `json:"pluginId"`
	StorageVersion int                     `json:"storageVersion"`
	Usage          pluginquota.PluginUsage `json:"usage"`
	LimitBytes     int64                   `json:"limitBytes"`
	Native         bool                    `json:"native"`
	Installed      bool                    `json:"installed"`
}

type PluginDataOverview struct {
	InstanceID string               `json:"instanceId"`
	Usage      pluginquota.Snapshot `json:"usage"`
	Limits     pluginquota.Limits   `json:"limits"`
	Owners     []PluginOwnerSummary `json:"owners"`
	NativeIDs  []string             `json:"nativeBuiltins"`
}

func (m *Manager) PluginDataOverview(ctx context.Context, id string) (PluginDataOverview, error) {
	if m.db == nil {
		return PluginDataOverview{}, fmt.Errorf("plugin data requires SQL storage")
	}
	i, err := m.lookup(id)
	if err != nil {
		return PluginDataOverview{}, err
	}
	nativeIDs, err := m.nativePluginIDs(i)
	if err != nil {
		return PluginDataOverview{}, err
	}
	quota, err := pluginquota.NewManager(m.db, m.dir(id), id)
	if err != nil {
		return PluginDataOverview{}, err
	}
	snapshot, err := quota.Usage(ctx)
	if err != nil {
		return PluginDataOverview{}, err
	}
	limits, err := quota.Limits(ctx)
	if err != nil {
		return PluginDataOverview{}, err
	}
	ownerSet := make(map[string]bool)
	owners, err := pluginbackup.OwnerIDs(ctx, m.db, id, m.dir(id))
	if err != nil {
		return PluginDataOverview{}, err
	}
	for _, owner := range owners {
		ownerSet[owner] = true
	}
	for _, plugin := range snapshot.Plugins {
		ownerSet[plugin.PluginID] = true
	}
	for owner := range limits.PluginBytes {
		ownerSet[owner] = true
	}
	ids := make([]string, 0, len(ownerSet))
	for owner := range ownerSet {
		ids = append(ids, owner)
	}
	sort.Strings(ids)
	usageByPlugin := make(map[string]pluginquota.PluginUsage, len(snapshot.Plugins))
	for _, plugin := range snapshot.Plugins {
		usageByPlugin[plugin.PluginID] = plugin
	}
	out := PluginDataOverview{InstanceID: id, Usage: snapshot, Limits: limits, Owners: []PluginOwnerSummary{},
		NativeIDs: nativeIDs}
	for _, owner := range ids {
		version, err := pluginstorage.OwnerVersion(ctx, m.db, id, owner)
		if err != nil {
			return PluginDataOverview{}, err
		}
		installed, err := pluginbackup.ManagedPluginInstalled(ctx, m.db, id, owner)
		if err != nil {
			return PluginDataOverview{}, err
		}
		usage := usageByPlugin[owner]
		usage.PluginID = owner
		out.Owners = append(out.Owners, PluginOwnerSummary{
			PluginID: owner, StorageVersion: version, Usage: usage,
			LimitBytes: limits.PluginBytes[owner], Native: slices.Contains(nativeIDs, owner),
			Installed: installed,
		})
	}
	return out, nil
}

func (m *Manager) SetPluginInstanceQuota(ctx context.Context, id string, bytes int64) error {
	if m.db == nil {
		return fmt.Errorf("plugin quota requires SQL storage")
	}
	if _, err := m.lookup(id); err != nil {
		return err
	}
	if err := m.rejectDeleting(id); err != nil {
		return err
	}
	quota, err := pluginquota.NewManager(m.db, m.dir(id), id)
	if err != nil {
		return err
	}
	return quota.SetInstanceLimit(ctx, bytes)
}

func (m *Manager) SetPluginQuota(ctx context.Context, id, pluginID string, bytes int64) error {
	if m.db == nil {
		return fmt.Errorf("plugin quota requires SQL storage")
	}
	if _, err := m.lookup(id); err != nil {
		return err
	}
	if err := m.rejectDeleting(id); err != nil {
		return err
	}
	quota, err := pluginquota.NewManager(m.db, m.dir(id), id)
	if err != nil {
		return err
	}
	return quota.SetPluginLimit(ctx, pluginID, bytes)
}

func (m *Manager) PurgePluginData(id, pluginID string) error {
	if m.db == nil {
		return fmt.Errorf("plugin purge requires SQL storage")
	}
	if !pluginbackup.ValidPluginID(pluginID) {
		return pluginbackup.ErrInvalid
	}
	i, err := m.lookup(id)
	if err != nil {
		return err
	}
	if !i.op.TryLock() {
		return ErrBusy
	}
	defer i.op.Unlock()
	if current, err := m.lookup(id); err != nil || current != i {
		return ErrBusy
	}
	if m.shutdown.Err() != nil {
		return ErrClosing
	}
	if err := m.rejectDeleting(id); err != nil {
		return err
	}
	nativeIDs, err := m.nativePluginIDs(i)
	if err != nil {
		return err
	}
	if slices.Contains(nativeIDs, pluginID) {
		return fmt.Errorf("%w: native builtin plugins keep their data", pluginbackup.ErrInvalid)
	}
	installed, err := pluginbackup.ManagedPluginInstalled(context.Background(), m.db, id, pluginID)
	if err != nil {
		return err
	}
	if installed {
		return fmt.Errorf("%w: purge is residual-only; uninstall plugin %s first", pluginbackup.ErrInvalid, pluginID)
	}
	if err := safeTree(m.dir(id)); err != nil {
		return err
	}
	state := m.stopRuntimeForPluginMutation(i)
	purgeErr := pluginbackup.PurgeOwnerData(context.Background(), m.db, id, m.dir(id), pluginID)
	rebuildErr := m.restoreRuntimeForPluginMutation(i, state)
	return errors.Join(purgeErr, rebuildErr)
}

func (m *Manager) handlePluginData(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	if !pluginManagementAuthorized(w, r, m.mcpGetenv) {
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	overview, err := m.PluginDataOverview(r.Context(), id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, overview)
}

func (m *Manager) handlePluginQuota(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	if !pluginManagementAuthorized(w, r, m.mcpGetenv) {
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		PluginID      string `json:"pluginId"`
		LimitBytes    *int64 `json:"limitBytes"`
		InstanceBytes *int64 `json:"instanceBytes"`
	}
	if err := jsonDecodeStrict(r, &req); err != nil {
		writeError(w, err)
		return
	}
	var err error
	if req.InstanceBytes != nil {
		err = m.SetPluginInstanceQuota(r.Context(), id, *req.InstanceBytes)
	} else if req.PluginID != "" && req.LimitBytes != nil {
		err = m.SetPluginQuota(r.Context(), id, req.PluginID, *req.LimitBytes)
	} else {
		err = pluginbackup.ErrInvalid
	}
	if err != nil {
		writeError(w, err)
		return
	}
	overview, err := m.PluginDataOverview(r.Context(), id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, overview)
}

func (m *Manager) handlePluginPurge(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	if !pluginManagementAuthorized(w, r, m.mcpGetenv) {
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID      string `json:"id"`
		Confirm bool   `json:"confirm"`
	}
	if err := jsonDecodeStrict(r, &req); err != nil {
		writeError(w, err)
		return
	}
	if req.ID == "" || !req.Confirm {
		writeError(w, pluginbackup.ErrInvalid)
		return
	}
	if err := m.PurgePluginData(id, req.ID); err != nil {
		writeError(w, err)
		return
	}
	overview, err := m.PluginDataOverview(r.Context(), id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, overview)
}

func parseRestoreChoices(r *http.Request) (map[string]pluginbackup.RestorePolicy, error) {
	choices := make(map[string]pluginbackup.RestorePolicy)
	for _, raw := range r.URL.Query()["choice"] {
		id, policy, ok := strings.Cut(raw, "=")
		if !ok {
			id, policy, ok = strings.Cut(raw, ":")
		}
		if !ok || id == "" || policy == "" {
			return nil, pluginbackup.ErrInvalid
		}
		if _, duplicate := choices[id]; duplicate {
			return nil, pluginbackup.ErrInvalid
		}
		choices[id] = pluginbackup.RestorePolicy(policy)
	}
	return choices, nil
}

func (m *Manager) handlePluginRestore(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	if !pluginManagementAuthorized(w, r, m.mcpGetenv) {
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	archive, err := ioReadAllLimited(r, backup.MaxInstanceZIPBytes)
	if err != nil {
		writeError(w, err)
		return
	}
	if r.URL.Query().Get("dry_run") == "true" {
		preview, err := m.PreviewPluginRestore(r.Context(), id, archive)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, map[string]any{"plugins": preview})
		return
	}
	choices, err := parseRestoreChoices(r)
	if err != nil {
		writeError(w, err)
		return
	}
	result, err := m.RestoreInstancePlugins(id, archive, choices)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, result)
}
