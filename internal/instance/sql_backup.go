package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/backup"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/mcp"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
	"github.com/GuaiZai233/FrostAgent/internal/sessionstate"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func (m *Manager) InstanceZIP(id string) ([]byte, error) {
	return m.InstanceZIPSelected(id, nil)
}

// InstanceZIPSelected exports a full instance backup or, when selected is
// non-empty, only the named plugin owners' centralized plugin data.
func (m *Manager) InstanceZIPSelected(id string, selected []string) ([]byte, error) {
	if m.db == nil {
		return nil, fmt.Errorf("instance ZIP requires SQL storage")
	}
	i, err := m.lookup(id)
	if err != nil {
		return nil, err
	}
	if !i.op.TryRLock() {
		return nil, ErrBusy
	}
	defer i.op.RUnlock()
	if m.shutdown.Err() != nil {
		return nil, ErrClosing
	}
	if err := safeTree(m.dir(i.id)); err != nil {
		return nil, err
	}
	i.mu.RLock()
	runtime := i.runtime
	i.mu.RUnlock()
	imageDir := filepath.Join(m.dir(i.id), "sticker")
	if runtime != nil && runtime.Engine != nil && runtime.Engine.SessionManager != nil && runtime.Engine.SessionManager.Checkpoints != nil {
		records, err := runtime.Engine.SessionManager.Checkpoints.Records()
		if err != nil {
			return nil, err
		}
		return backup.BuildInstanceZIPWithDir(m.db, i.id, m.dir(i.id), imageDir, selected, records)
	}
	if runtime != nil && runtime.Engine == nil {
		// An absent agent has no flush worker. SQL alone can be older than the
		// last durable session revision, including a reset tombstone.
		records, err := sessionstate.OfflineRecords(context.Background(), m.db, i.id, filepath.Join(m.dir(i.id), "session-checkpoints"), llm.ValidateCheckpoint)
		if err != nil {
			return nil, fmt.Errorf("read offline session checkpoints: %w", err)
		}
		return backup.BuildInstanceZIPWithDir(m.db, i.id, m.dir(i.id), imageDir, selected, records)
	}
	return backup.BuildInstanceZIPWithDir(m.db, i.id, m.dir(i.id), imageDir, selected)
}

func (m *Manager) InstancePart(id, part string) (data []byte, mediaType, fileName string, err error) {
	if m.db == nil {
		return nil, "", "", fmt.Errorf("instance export requires SQL storage")
	}
	i, err := m.lookup(id)
	if err != nil {
		return nil, "", "", err
	}
	if !i.op.TryRLock() {
		return nil, "", "", ErrBusy
	}
	defer i.op.RUnlock()
	if m.shutdown.Err() != nil {
		return nil, "", "", ErrClosing
	}
	var value any
	switch part {
	case "settings":
		value, err = backup.ExportSettings(m.db, i.id)
		fileName = "setting.json"
	case "memories":
		value, err = backup.ExportMemories(m.db, i.id)
		fileName = "memory.json"
	case "summaries":
		value, err = backup.ExportSummaries(m.db, i.id)
		fileName = "group_summaries.json"
	case "stickers":
		data, err = backup.BuildStickerZIP(m.db, i.id, filepath.Join(m.dir(i.id), "sticker"))
		return data, "application/zip", "stickers.zip", err
	default:
		return nil, "", "", fs.ErrNotExist
	}
	if err != nil {
		return nil, "", "", err
	}
	data, err = json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, "", "", err
	}
	return append(data, '\n'), "application/json", fileName, nil
}

func (m *Manager) ImportSettings(id string, data backup.Settings) error {
	return m.importSettingsWithComputerUse(id, data, nil)
}

func (m *Manager) importSettingsWithComputerUse(id string, data backup.Settings, metadata *backup.ComputerUse) error {
	if m.db == nil {
		return fmt.Errorf("setting import requires SQL storage")
	}
	i, err := m.lookup(id)
	if err != nil {
		return err
	}
	if !i.op.TryLock() {
		return ErrBusy
	}
	defer i.op.Unlock()
	if err := m.rejectDeleting(i.id); err != nil {
		return err
	}
	if err := backup.ValidateConnectionSettingsImport(m.db, i.id, data); err != nil {
		return err
	}
	list, _ := m.List()
	enabled := false
	for _, info := range list {
		if info.ID == i.id {
			enabled = info.Enabled
			break
		}
	}
	i.mu.Lock()
	oldRuntime, oldMCP := i.runtime, i.mcp
	oldRuntime.beginStop()
	i.runtime, i.mcp = nil, nil
	i.mu.Unlock()
	if oldRuntime != nil {
		oldRuntime.Stop()
	}
	if oldMCP != nil {
		_ = oldMCP.Close()
	}
	var importErr error
	if metadata == nil {
		importErr = backup.ImportSettings(m.db, i.id, data)
	} else {
		importErr = backup.ImportSettingsWithComputerUse(m.db, i.id, data, *metadata)
	}
	r, c, buildErr := m.buildFresh(i.id, i, enabled)
	if buildErr == nil && enabled && i.mcp != nil {
		buildErr = i.mcp.SetRuntimeActive(true)
	}
	if buildErr != nil && r != nil {
		r.Stop()
		r = nil
	}
	if buildErr == nil && oldRuntime != nil && oldRuntime.Engine != nil && r != nil && r.Engine != nil {
		r.Engine.GroupManager.CarrySQLStoresFrom(oldRuntime.Engine.GroupManager)
		r.Engine.MemoryEmbeddings.CarryIndexesFrom(oldRuntime.Engine.MemoryEmbeddings)
		oldRuntime.Engine.SessionManager.TransferSessionsTo(r.Engine.SessionManager)
		r.Engine.Awareness.CarryFrom(oldRuntime.Engine.Awareness)
	}
	i.mu.Lock()
	i.runtime, i.config = r, c
	if r != nil {
		r.StartBackground()
	}
	i.mu.Unlock()
	if buildErr != nil {
		_ = m.update(i.id, func(info *Info) { info.Enabled = false; info.Error = buildErr.Error() })
		i.logger.Error(logs.SYSTEM, fmt.Sprintf("导入设置后重建实例失败: %v", buildErr))
	}
	return errors.Join(importErr, buildErr)
}

func (m *Manager) handleSettingsImport(w http.ResponseWriter, r *http.Request, id string) {
	var data backup.Settings
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
	if err := decoder.Decode(&data); err != nil {
		writeError(w, err)
		return
	}
	if err := m.ImportSettings(id, data); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, map[string]bool{"success": true})
}

func (m *Manager) ImportMemories(id string, data backup.Memories) (memory.ImportResult, error) {
	if m.db == nil {
		return memory.ImportResult{}, fmt.Errorf("memory import requires SQL storage")
	}
	i, err := m.lookup(id)
	if err != nil {
		return memory.ImportResult{}, err
	}
	if !i.op.TryLock() {
		return memory.ImportResult{}, ErrBusy
	}
	defer i.op.Unlock()
	if err := m.rejectDeleting(i.id); err != nil {
		return memory.ImportResult{}, err
	}
	i.mu.RLock()
	runtime, config := i.runtime, i.config
	i.mu.RUnlock()
	if runtime == nil || config == nil {
		return memory.ImportResult{}, fmt.Errorf("instance runtime is unavailable")
	}
	enabled := runtime.Scope.Context().Err() == nil
	if i.mcp != nil {
		if err := i.mcp.SetRuntimeActive(false); err != nil && !errors.Is(err, mcp.ErrManagerClosed) {
			return memory.ImportResult{}, err
		}
	}
	runtime.beginStop()
	runtime.Stop()
	result, importErr := backup.ImportMemories(m.db, i.id, data, true)
	rebuildErr := m.reloadSQLRuntimeLocked(i, enabled, config.Snapshot())
	return result, errors.Join(importErr, rebuildErr)
}

func (m *Manager) handleMemoryImport(w http.ResponseWriter, r *http.Request, id string) {
	var data backup.Memories
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<20))
	if err := decoder.Decode(&data); err != nil {
		writeError(w, err)
		return
	}
	result, err := m.ImportMemories(id, data)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, map[string]any{"success": true, "imported": result.Imported,
		"skipped": result.Skipped,
		"warning": "不同 ID 的相同内容可能重复，请在前端页面人工查重。"})
}

func (m *Manager) RestoreInstanceZIP(name string, archive []byte) (result Info, resultErr error) {
	if m.db == nil {
		return Info{}, fmt.Errorf("instance restore requires SQL storage")
	}
	if err := m.db.RequireNativeSchema(context.Background(), "restore a complete instance backup"); err != nil {
		return Info{}, err
	}
	decoded, err := backup.DecodeInstanceZIP(archive)
	if err != nil {
		return Info{}, err
	}
	if _, err := backup.PreviewRestore(context.Background(), m.db, decoded); err != nil {
		return Info{}, err
	}
	autoName := name == ""
	if autoName {
		name = decoded.Manifest.InstanceName
	}
	info, err := m.Create(name)
	if autoName && errors.Is(err, ErrNameExists) {
		baseName := strings.TrimSpace(name)
		if baseName == "" {
			_, next := m.List()
			baseName = fmt.Sprintf("实例%d", next)
		}
		for duplicate := 2; errors.Is(err, ErrNameExists); duplicate++ {
			suffix := fmt.Sprintf(" (%d)", duplicate)
			base := []rune(baseName)
			if len(base) > 32-len([]rune(suffix)) {
				base = base[:32-len([]rune(suffix))]
			}
			info, err = m.Create(string(base) + suffix)
		}
	}
	if err != nil {
		return Info{}, err
	}
	var catalogBefore modelrouter.Configuration
	catalogLocked := false
	catalogReady := false
	defer func() {
		if resultErr != nil {
			prepareErr := m.PrepareDeletion(info.ID)
			if prepareErr == nil {
				prepareErr = m.ConfirmDeletion(info.ID)
			}
			resultErr = errors.Join(resultErr, prepareErr)
			if catalogReady && prepareErr == nil {
				resultErr = errors.Join(resultErr, modelrouter.RestoreCatalogWithinMutation(m.db, catalogBefore))
			}
		}
		if catalogLocked {
			m.db.CatalogMutationMu.Unlock()
		}
	}()
	if info.Error != "" {
		return Info{}, fmt.Errorf("create restore target: %s", info.Error)
	}
	i, err := m.lookup(info.ID)
	if err != nil {
		return Info{}, err
	}
	i.op.Lock()
	defer i.op.Unlock()
	m.db.CatalogMutationMu.Lock()
	catalogLocked = true
	catalogBefore, err = modelrouter.SnapshotCatalogWithinMutation(m.db)
	if err != nil {
		return Info{}, err
	}
	catalogReady = true
	if err := m.db.RestoreModulePayloads(context.Background(), info.ID, decoded.Modules); err != nil {
		return Info{}, err
	}
	if err := backup.ImportSettingsWithinCatalogMutation(m.db, info.ID, decoded.Settings); err != nil {
		return Info{}, err
	}
	if _, err := backup.ImportMemories(m.db, info.ID, decoded.Memories, false); err != nil {
		return Info{}, err
	}
	if decoded.ComputerUse != nil {
		if err := backup.ImportComputerUse(m.db, info.ID, *decoded.ComputerUse); err != nil {
			return Info{}, err
		}
	}
	if decoded.ScheduledTasks != nil {
		if err := scheduledtasks.ImportSnapshot(context.Background(), m.db, info.ID, *decoded.ScheduledTasks); err != nil {
			return Info{}, err
		}
	}
	if decoded.TokenUsage != nil {
		usageStore, _ := tokenusage.New(m.db, info.ID, "")
		if err := usageStore.Restore(context.Background(), *decoded.TokenUsage); err != nil {
			return Info{}, err
		}
	}
	if err := skills.NewStore(m.db, info.ID).ImportPackages(decoded.Skills); err != nil {
		return Info{}, err
	}
	if err := backup.ImportSummaries(m.db, info.ID, decoded.Summaries); err != nil {
		return Info{}, err
	}
	if decoded.ChatHistory != nil {
		if err := backup.ImportChatHistory(m.db, info.ID, *decoded.ChatHistory); err != nil {
			return Info{}, err
		}
	}
	if decoded.Sessions != nil {
		if err := backup.ImportSessionStates(m.db, info.ID, *decoded.Sessions); err != nil {
			return Info{}, err
		}
	}
	if decoded.ToolHistory != nil {
		if err := backup.ImportToolHistory(m.db, info.ID, *decoded.ToolHistory); err != nil {
			return Info{}, err
		}
	}
	if err := backup.ImportStickers(m.db, info.ID, filepath.Join(m.dir(info.ID), "sticker"),
		decoded.Stickers, decoded.Images); err != nil {
		return Info{}, err
	}
	if err := pluginbackup.ApplyToEmpty(context.Background(), m.db, info.ID, m.dir(info.ID),
		decoded.Plugins, decoded.PluginFiles, decoded.PluginAssets); err != nil {
		return Info{}, err
	}
	// Legacy P7 archives retain their module payload in modules.json. Rewrite it
	// into an installed-but-unauthorized record so imported grants never run.
	if err := pluginbackup.SanitizeLegacyPluginModules(context.Background(), m.db, info.ID); err != nil {
		return Info{}, err
	}
	i.mu.Lock()
	oldRuntime, oldMCP := i.runtime, i.mcp
	oldRuntime.beginStop()
	i.runtime, i.mcp = nil, nil
	i.mu.Unlock()
	if oldRuntime != nil {
		oldRuntime.Stop()
	}
	if oldMCP != nil {
		_ = oldMCP.Close()
	}
	runtime, config, err := m.buildFresh(info.ID, i, false)
	if err != nil {
		if runtime != nil {
			runtime.Stop()
		}
		return Info{}, err
	}
	i.mu.Lock()
	i.runtime, i.config = runtime, config
	i.mu.Unlock()
	return info, nil
}

func (m *Manager) handleInstanceRestore(w http.ResponseWriter, r *http.Request) {
	archive, err := io.ReadAll(http.MaxBytesReader(w, r.Body, backup.MaxInstanceZIPBytes))
	if err != nil {
		writeError(w, err)
		return
	}
	if r.URL.Query().Get("dry_run") == "true" {
		plan, err := m.VerifyBackup(r.Context(), archive, r.URL.Query().Get("name"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, plan)
		return
	}
	info, err := m.RestoreInstanceZIP(r.URL.Query().Get("name"), archive)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, info)
}

func (m *Manager) PrepareDeletion(id string) error {
	if m.db == nil {
		return fmt.Errorf("pending deletion requires SQL storage")
	}
	if err := m.db.RequireNativeSchemaForDeletion(context.Background(), "prepare instance deletion"); err != nil {
		return err
	}
	i, err := m.lookup(id)
	if err != nil {
		return err
	}
	if !i.op.TryLock() {
		return ErrBusy
	}
	defer i.op.Unlock()
	if m.shutdown.Err() != nil {
		return ErrClosing
	}
	if err := m.rejectDeleting(i.id); err != nil {
		return err
	}
	if err := m.stop(i.id, i); err != nil {
		return err
	}
	if err := m.db.PrepareDeletion(context.Background(), i.id, backup.FormatVersion); err != nil {
		return err
	}
	m.mu.Lock()
	for n := range m.registry.Instances {
		if m.registry.Instances[n].ID == i.id {
			m.registry.Instances[n].Deleting = true
			m.registry.Instances[n].Enabled = false
			break
		}
	}
	m.mu.Unlock()
	return nil
}

func (m *Manager) CancelDeletion(id string) error {
	if m.db == nil {
		return fmt.Errorf("pending deletion requires SQL storage")
	}
	i, err := m.lookup(id)
	if err != nil {
		return err
	}
	if !i.op.TryLock() {
		return ErrBusy
	}
	defer i.op.Unlock()
	if m.shutdown.Err() != nil {
		return ErrClosing
	}
	if err := m.db.CancelDeletion(context.Background(), i.id); err != nil {
		return err
	}
	m.mu.Lock()
	for n := range m.registry.Instances {
		if m.registry.Instances[n].ID == i.id {
			m.registry.Instances[n].Deleting = false
			m.registry.Instances[n].Enabled = false
			break
		}
	}
	m.mu.Unlock()
	r, c, err := m.buildFresh(i.id, i, false)
	i.mu.Lock()
	i.runtime, i.config = r, c
	if r != nil {
		r.StartBackground()
	}
	i.mu.Unlock()
	if err != nil {
		_ = m.update(i.id, func(info *Info) { info.Error = err.Error() })
	}
	return err
}

func (m *Manager) ConfirmDeletion(id string) (resultErr error) {
	if m.db == nil {
		return fmt.Errorf("pending deletion requires SQL storage")
	}
	if err := m.db.RequireNativeSchemaForDeletion(context.Background(), "confirm instance deletion"); err != nil {
		return err
	}
	i, err := m.lookup(id)
	if err != nil {
		return err
	}
	if !i.op.TryLock() {
		return ErrBusy
	}
	defer i.op.Unlock()
	if m.shutdown.Err() != nil {
		return ErrClosing
	}
	m.mu.RLock()
	pending := false
	for _, info := range m.registry.Instances {
		if info.ID == i.id {
			pending = info.Deleting
			break
		}
	}
	m.mu.RUnlock()
	if !pending {
		return errors.New("instance deletion has not been prepared")
	}
	if err := safeTree(m.dir(i.id)); err != nil {
		return err
	}
	if i.mcp != nil {
		if err := i.mcp.Close(); err != nil {
			return err
		}
	}
	i.logger.StopPersistence()
	if i.runtime != nil && i.runtime.Engine != nil && i.runtime.Engine.SessionManager != nil && i.runtime.Engine.SessionManager.Checkpoints != nil {
		i.runtime.Engine.SessionManager.Checkpoints.Close()
	}
	stage, err := m.createDeletionStage(i.id)
	if err != nil {
		return err
	}
	stagedInstance := filepath.Join(stage, "instance")
	staged := false
	if _, err := os.Lstat(m.dir(i.id)); err == nil {
		if err := os.Rename(m.dir(i.id), stagedInstance); err != nil {
			return errors.Join(err, m.removeDeletionStage(stage))
		}
		staged = true
	} else if !os.IsNotExist(err) {
		return errors.Join(err, m.removeDeletionStage(stage))
	}
	if err := m.db.ConfirmDeletion(context.Background(), i.id); err != nil {
		if staged {
			if rollbackErr := os.Rename(stagedInstance, m.dir(i.id)); rollbackErr != nil {
				return errors.Join(err, fmt.Errorf("restore staged instance directory: %w", rollbackErr))
			}
		}
		return errors.Join(err, m.removeDeletionStage(stage))
	}
	m.mu.Lock()
	for n, info := range m.registry.Instances {
		if info.ID == i.id {
			m.registry.Instances = append(m.registry.Instances[:n], m.registry.Instances[n+1:]...)
			break
		}
	}
	delete(m.instances, i.id)
	m.mu.Unlock()
	if m.security != nil {
		m.security.RemoveInstanceProvider(i.id)
	}
	if err := m.removeDeletionStage(stage); err != nil {
		logs.Warn(logs.SYSTEM, fmt.Sprintf("实例 %s 已从数据库删除，但隔离文件等待下次启动清理: %v", i.id, err))
	}
	return nil
}

func (m *Manager) copySQLInstanceSettings(target, source string) error {
	if target == source {
		return fmt.Errorf("不能复用自身")
	}
	src, err := m.lookup(source)
	if err != nil {
		return err
	}
	if !src.op.TryRLock() {
		return ErrBusy
	}
	if m.shutdown.Err() != nil {
		src.op.RUnlock()
		return ErrClosing
	}
	if err := m.rejectDeleting(src.id); err != nil {
		src.op.RUnlock()
		return err
	}
	settings, err := backup.ExportSettings(m.db, src.id)
	if err == nil {
		settings = backup.ForConfigurationCopy(settings)
	}
	if err != nil {
		src.op.RUnlock()
		return err
	}
	metadata, err := backup.ExportComputerUse(m.db, src.id)
	src.op.RUnlock()
	if err != nil {
		return err
	}
	return m.importSettingsWithComputerUse(target, settings, &metadata)
}
