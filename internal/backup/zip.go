package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/buildinfo"
	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
	"github.com/GuaiZai233/FrostAgent/internal/sessionstate"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// BuildInstanceZIP returns a self-contained backup without creating a server
// side archive. Sticker bytes are separate members, never embedded in JSON.
func BuildInstanceZIP(db *storage.DB, instanceID, imageDir string, checkpoints ...[]sessionstate.Record) ([]byte, error) {
	instanceDir := imageDir
	if filepath.Base(imageDir) == "sticker" {
		instanceDir = filepath.Dir(imageDir)
	}
	return BuildInstanceZIPWithDir(db, instanceID, instanceDir, imageDir, nil, checkpoints...)
}

// BuildInstanceZIPWithDir is the centralized instance backup entry used by the
// Manager. selected limits plugin owners when non-empty; the default is full.
func BuildInstanceZIPWithDir(db *storage.DB, instanceID, instanceDir, imageDir string, selected []string, checkpoints ...[]sessionstate.Record) ([]byte, error) {
	if instanceDir != "" {
		unlock, err := pluginbackup.Lock(db, instanceDir, instanceID)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	var data *instanceZIPData
	err := db.ReadSnapshot(context.Background(), func(snapshot *storage.DB) error {
		var err error
		data, err = collectInstanceZIPData(snapshot, instanceID, instanceDir, selected, checkpoints...)
		return err
	})
	if err != nil {
		return nil, err
	}
	// Build and compress ZIP members, and read sticker files, after releasing the SQL connection.
	return data.build(imageDir)
}

type zipJSONMember struct {
	name string
	data any
}

type instanceZIPData struct {
	members      []zipJSONMember
	sessions     SessionStates
	stickers     []sticker.Entry
	plugins      *pluginbackup.Section
	pluginFiles  map[string][]byte
	pluginAssets map[string][]byte
}

func collectInstanceZIPData(db *storage.DB, instanceID, instanceDir string, selected []string, checkpoints ...[]sessionstate.Record) (*instanceZIPData, error) {
	if err := db.RequireNativeSchema(context.Background(), "export a complete instance backup"); err != nil {
		return nil, err
	}
	var instanceName string
	if err := db.SQL.QueryRow(db.Bind(`SELECT name FROM instances WHERE id = ?`), instanceID).Scan(&instanceName); err != nil {
		return nil, err
	}
	settings, err := ExportSettings(db, instanceID)
	if err != nil {
		return nil, err
	}
	memories, err := ExportMemories(db, instanceID)
	if err != nil {
		return nil, err
	}
	summaries, err := ExportSummaries(db, instanceID)
	if err != nil {
		return nil, err
	}
	stickers, err := ExportStickers(db, instanceID)
	if err != nil {
		return nil, err
	}

	skillPackages, err := skills.NewStore(db, instanceID).Export()
	if err != nil {
		return nil, err
	}

	computerUse, err := ExportComputerUse(db, instanceID)
	if err != nil {
		return nil, err
	}
	usageStore, _ := tokenusage.New(db, instanceID, "")
	usage, err := usageStore.Snapshot(context.Background())
	if err != nil {
		return nil, err
	}
	history, err := ExportChatHistory(db, instanceID)
	if err != nil {
		return nil, err
	}
	modules, err := db.ModulePayloads(context.Background(), instanceID)
	if err != nil {
		return nil, err
	}
	filtered := make([]storage.ModulePayload, 0, len(modules))
	for _, module := range modules {
		if !pluginbackup.IsManagedPluginRecord(module.ModuleID, module.RecordID) {
			filtered = append(filtered, module)
		}
	}
	modules = filtered
	var plugins *pluginbackup.Section
	var pluginFiles, pluginAssets map[string][]byte
	if instanceDir != "" {
		plugins, pluginFiles, pluginAssets, err = pluginbackup.Export(context.Background(), db, instanceID, instanceDir, selected)
		if err != nil {
			return nil, err
		}
		if len(plugins.Plugins) == 0 {
			plugins, pluginFiles, pluginAssets = nil, nil, nil
		}
	}
	toolHistory, err := ExportToolHistory(db, instanceID)
	if err != nil {
		return nil, err
	}
	sessions, err := ExportSessionStates(db, instanceID)
	if err != nil {
		return nil, err
	}
	if len(checkpoints) > 0 {
		sessions.Records = checkpoints[0]
	}
	var schema, minimum int
	if err := db.SQL.QueryRow(`SELECT version, min_compatible_version FROM schema_meta WHERE id=1`).Scan(&schema, &minimum); err != nil {
		return nil, err
	}
	manifest := Manifest{DatabaseSchemaVersion: schema, DatabaseMinimumCompatibleVersion: minimum, ApplicationVersion: buildinfo.DisplayVersion(), FormatVersion: FormatVersion, Kind: "instance", InstanceName: instanceName, ExportedAt: time.Now().UTC(), SecretNotice: SecretNotice}
	members := []zipJSONMember{
		{"manifest.json", manifest},
		{"modules.json", ModulePayloads{ProtocolVersion: storage.ModulePayloadProtocol, Records: modules}},
		{"setting.json", settings},
		{"skills.json", skillPackages},
		{"computer_use.json", computerUse},
		{"token_usage.json", usage},
		{"memory.json", memories},
		{"chat_history.json", history},
		{"session_states.json", sessions},
		{"tool_history.json", toolHistory},
		{"group_summaries.json", summaries},
		{"sticker/metadata.json", stickers},
	}
	if schema >= scheduledtasks.SchemaVersion {
		budget := zipBudget{limit: MaxInstanceZIPBytes}
		snapshot, err := scheduledtasks.ExportSnapshot(context.Background(), db, instanceID, budget.reserve)
		if err != nil {
			return nil, err
		}
		if len(snapshot.Tasks) != 0 || len(snapshot.Runs) != 0 {
			if err := snapshot.Validate(); err != nil {
				return nil, err
			}
			members = append(members, zipJSONMember{"scheduled_tasks.json", snapshot})
		}
	}
	data := &instanceZIPData{sessions: sessions, stickers: stickers.Entries, members: members,
		plugins: plugins, pluginFiles: pluginFiles, pluginAssets: pluginAssets}
	if plugins != nil {
		data.members = append(data.members, zipJSONMember{"plugins.json", *plugins})
	}
	return data, nil
}

func (data *instanceZIPData) build(imageDir string) ([]byte, error) {
	if err := ValidateSessionStates(data.sessions); err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	budget := zipBudget{limit: MaxInstanceZIPBytes}
	for _, file := range data.members {
		if err := addJSON(writer, &budget, file.name, file.data); err != nil {
			writer.Close()
			return nil, err
		}
	}
	if err := addStickerFiles(writer, &budget, data.stickers, imageDir); err != nil {
		writer.Close()
		return nil, err
	}
	if err := addNamedFiles(writer, &budget, data.pluginFiles); err != nil {
		writer.Close()
		return nil, err
	}
	if err := addNamedFiles(writer, &budget, data.pluginAssets); err != nil {
		writer.Close()
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	if buffer.Len() > MaxInstanceZIPBytes {
		return nil, fmt.Errorf("instance ZIP exceeds size limit")
	}
	return buffer.Bytes(), nil
}

func BuildStickerZIP(db *storage.DB, instanceID, imageDir string) ([]byte, error) {
	stickers, err := ExportStickers(db, instanceID)
	if err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	budget := zipBudget{limit: MaxInstanceZIPBytes}
	var schema, minimum int
	if err := db.SQL.QueryRow(`SELECT version, min_compatible_version FROM schema_meta WHERE id=1`).Scan(&schema, &minimum); err != nil {
		return nil, err
	}
	manifest := Manifest{DatabaseSchemaVersion: schema, DatabaseMinimumCompatibleVersion: minimum, ApplicationVersion: buildinfo.DisplayVersion(), FormatVersion: FormatVersion, Kind: "stickers", ExportedAt: time.Now().UTC(), SecretNotice: SecretNotice}
	if err := addJSON(writer, &budget, "manifest.json", manifest); err != nil {
		writer.Close()
		return nil, err
	}
	if err := addJSON(writer, &budget, "sticker/metadata.json", stickers); err != nil {
		writer.Close()
		return nil, err
	}
	if err := addStickerFiles(writer, &budget, stickers.Entries, imageDir); err != nil {
		writer.Close()
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	if buffer.Len() > MaxInstanceZIPBytes {
		return nil, fmt.Errorf("sticker ZIP exceeds size limit")
	}
	return buffer.Bytes(), nil
}

type zipBudget struct {
	limit    uint64
	expanded uint64
}

func (b *zipBudget) reserve(size uint64) error {
	if size > b.limit-b.expanded {
		return fmt.Errorf("ZIP expands beyond size limit")
	}
	b.expanded += size
	return nil
}

func addStickerFiles(writer *zip.Writer, budget *zipBudget, entries []sticker.Entry, imageDir string) error {
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		name := entry.FileName
		if name == "" || name == "." || name == ".." || filepath.Base(name) != name ||
			strings.ContainsAny(name, `/\`) {
			return fmt.Errorf("invalid sticker filename %q", name)
		}
		if seen[strings.ToLower(name)] {
			return fmt.Errorf("duplicate sticker filename %q", name)
		}
		seen[strings.ToLower(name)] = true
		path := filepath.Join(imageDir, name)
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("read sticker %q: %w", name, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("sticker %q is not a regular file", name)
		}
		if info.Size() < 0 || uint64(info.Size()) > budget.limit-budget.expanded {
			return fmt.Errorf("sticker %q exceeds ZIP size limit", name)
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		member, err := writer.Create("sticker/files/" + name)
		if err == nil {
			var copied int64
			copied, err = io.Copy(member, io.LimitReader(file, int64(budget.limit-budget.expanded)+1))
			if err == nil {
				err = budget.reserve(uint64(copied))
			}
		}
		closeErr := file.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

func addNamedFiles(writer *zip.Writer, budget *zipBudget, files map[string][]byte) error {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		data := files[name]
		if err := budget.reserve(uint64(len(data))); err != nil {
			return err
		}
		member, err := writer.Create(name)
		if err != nil {
			return err
		}
		if _, err := member.Write(data); err != nil {
			return err
		}
	}
	return nil
}

func addJSON(writer *zip.Writer, budget *zipBudget, name string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err := budget.reserve(uint64(len(data) + 1)); err != nil {
		return err
	}
	member, err := writer.Create(name)
	if err != nil {
		return err
	}
	_, err = member.Write(append(data, '\n'))
	return err
}
