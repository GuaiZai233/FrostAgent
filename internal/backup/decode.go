package backup

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
	"github.com/GuaiZai233/FrostAgent/internal/skills"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
)

const MaxInstanceZIPBytes = 512 << 20

type DecodedInstance struct {
	Modules        []storage.ModulePayload
	Sessions       *SessionStates
	ToolHistory    *ToolHistory
	ChatHistory    *ChatHistory
	Manifest       Manifest
	Settings       Settings
	Memories       Memories
	Summaries      Summaries
	Stickers       Stickers
	Images         map[string][]byte
	Skills         []skills.Package
	ComputerUse    *ComputerUse
	ScheduledTasks *scheduledtasks.Snapshot
	TokenUsage     *tokenusage.Snapshot
	Plugins        *pluginbackup.Section
	PluginFiles    map[string][]byte
	PluginAssets   map[string][]byte
}

// DecodeInstanceZIP accepts only the documented archive members and checks
// every sticker byte stream before any instance is created.
func DecodeInstanceZIP(archive []byte) (DecodedInstance, error) {
	var decoded DecodedInstance
	if len(archive) > MaxInstanceZIPBytes {
		return decoded, fmt.Errorf("instance ZIP exceeds size limit")
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return decoded, err
	}
	files := make(map[string][]byte, len(reader.File))
	var total uint64
	for _, member := range reader.File {
		name := member.Name
		if _, duplicate := files[name]; duplicate || member.FileInfo().IsDir() {
			return decoded, fmt.Errorf("duplicate or invalid ZIP member %q", name)
		}
		if name != "manifest.json" && name != "setting.json" && name != "memory.json" &&
			name != "group_summaries.json" && name != "sticker/metadata.json" && name != "skills.json" && name != "token_usage.json" && name != "computer_use.json" && name != "chat_history.json" && name != "modules.json" && name != "session_states.json" && name != "tool_history.json" && name != "scheduled_tasks.json" && name != pluginbackup.PluginsMember {
			if !strings.HasPrefix(name, "sticker/files/") || !validStickerFilename(strings.TrimPrefix(name, "sticker/files/")) {
				if !strings.HasPrefix(name, pluginbackup.FileMemberRoot) && !strings.HasPrefix(name, pluginbackup.AssetMemberRoot) {
					return decoded, fmt.Errorf("unexpected ZIP member %q", name)
				}
			}
		}
		if member.UncompressedSize64 > MaxInstanceZIPBytes-total {
			return decoded, fmt.Errorf("instance ZIP expands beyond size limit")
		}
		remaining := uint64(MaxInstanceZIPBytes) - total
		stream, err := member.Open()
		if err != nil {
			return decoded, err
		}
		if name == "modules.json" {
			limit := int64(remaining) + 1
			limited := &io.LimitedReader{R: stream, N: limit}
			records, err := decodeModulePayloads(limited, storage.MaxModulePayloadRecords, storage.MaxModulePayloadTotalBytes)
			closeErr := stream.Close()
			if limited.N == 0 {
				return decoded, fmt.Errorf("instance ZIP expands beyond size limit")
			}
			if err != nil {
				return decoded, fmt.Errorf("decode modules.json: %w", err)
			}
			if closeErr != nil {
				return decoded, closeErr
			}
			total += uint64(limit - limited.N)
			files[name] = nil // Mark the streamed member as seen.
			decoded.Modules = records
			continue
		}
		data, err := io.ReadAll(io.LimitReader(stream, int64(remaining)+1))
		closeErr := stream.Close()
		if err != nil {
			return decoded, err
		}
		if closeErr != nil {
			return decoded, closeErr
		}
		if uint64(len(data)) > remaining {
			return decoded, fmt.Errorf("instance ZIP expands beyond size limit")
		}
		total += uint64(len(data))
		files[name] = data
	}
	for _, name := range []string{"manifest.json", "setting.json", "memory.json", "group_summaries.json", "sticker/metadata.json"} {
		if files[name] == nil {
			return decoded, fmt.Errorf("required ZIP member %q is missing", name)
		}
	}
	for _, item := range []struct {
		name  string
		value any
	}{
		{"manifest.json", &decoded.Manifest}, {"setting.json", &decoded.Settings},
		{"memory.json", &decoded.Memories}, {"group_summaries.json", &decoded.Summaries},
		{"sticker/metadata.json", &decoded.Stickers},
	} {
		if err := decodeMember(item.name, files[item.name], item.value); err != nil {
			return decoded, err
		}
	}
	if decoded.Manifest.DatabaseSchemaVersion >= storage.ModulePayloadSchemaVersion {
		if _, present := files["modules.json"]; !present {
			return decoded, fmt.Errorf("required ZIP member %q is missing", "modules.json")
		}
	}
	if data, ok := files["skills.json"]; ok {
		if err := decodeMember("skills.json", data, &decoded.Skills); err != nil {
			return decoded, err
		}
		validated, err := skills.ValidatePackages(decoded.Skills)
		if err != nil {
			return decoded, err
		}
		decoded.Skills = validated
	}
	if data, ok := files["tool_history.json"]; ok {
		decoded.ToolHistory = &ToolHistory{}
		if err := decodeMember("tool_history.json", data, decoded.ToolHistory); err != nil {
			return decoded, err
		}
		if err := ValidateToolHistory(*decoded.ToolHistory); err != nil {
			return decoded, err
		}
	}
	if data, ok := files["chat_history.json"]; ok {
		decoded.ChatHistory = &ChatHistory{}
		if err := decodeMember("chat_history.json", data, decoded.ChatHistory); err != nil {
			return decoded, err
		}
		if err := ValidateChatHistory(*decoded.ChatHistory); err != nil {
			return decoded, err
		}
	}
	if data, ok := files["session_states.json"]; ok {
		decoded.Sessions = &SessionStates{}
		if err := decodeMember("session_states.json", data, decoded.Sessions); err != nil {
			return decoded, err
		}
		if err := ValidateSessionStates(*decoded.Sessions); err != nil {
			return decoded, err
		}
	}
	if data, ok := files["computer_use.json"]; ok {
		var metadata ComputerUse
		if err := decodeMember("computer_use.json", data, &metadata); err != nil {
			return decoded, err
		}
		if err := ValidateComputerUse(metadata); err != nil {
			return decoded, err
		}
		decoded.ComputerUse = &metadata
	}
	if data, ok := files["scheduled_tasks.json"]; ok {
		decoded.ScheduledTasks = &scheduledtasks.Snapshot{}
		if err := decodeMember("scheduled_tasks.json", data, decoded.ScheduledTasks); err != nil {
			return decoded, err
		}
		if err := decoded.ScheduledTasks.Validate(); err != nil {
			return decoded, fmt.Errorf("scheduled_tasks.json: %w", err)
		}
	}
	if data, ok := files["token_usage.json"]; ok {
		decoded.TokenUsage = &tokenusage.Snapshot{}
		if err := decodeMember("token_usage.json", data, decoded.TokenUsage); err != nil {
			return decoded, err
		}
		if err := tokenusage.Validate(*decoded.TokenUsage); err != nil {
			return decoded, err
		}
	}
	decoded.PluginFiles = make(map[string][]byte)
	decoded.PluginAssets = make(map[string][]byte)
	for name, data := range files {
		if strings.HasPrefix(name, pluginbackup.FileMemberRoot) {
			decoded.PluginFiles[name] = data
		} else if strings.HasPrefix(name, pluginbackup.AssetMemberRoot) {
			decoded.PluginAssets[name] = data
		}
	}
	if data, ok := files[pluginbackup.PluginsMember]; ok {
		decoded.Plugins = &pluginbackup.Section{}
		if err := decodeMember(pluginbackup.PluginsMember, data, decoded.Plugins); err != nil {
			return decoded, err
		}
	}
	if err := pluginbackup.ValidateSection(decoded.Plugins, decoded.PluginFiles, decoded.PluginAssets); err != nil {
		return decoded, err
	}
	if decoded.Manifest.Kind != "instance" {
		return decoded, fmt.Errorf("ZIP is not an instance backup")
	}
	for _, version := range []int{decoded.Manifest.FormatVersion, decoded.Settings.FormatVersion,
		decoded.Memories.FormatVersion, decoded.Summaries.FormatVersion, decoded.Stickers.FormatVersion} {
		if err := ValidateFormat(version); err != nil {
			return decoded, err
		}
	}
	decoded.Images = make(map[string][]byte, len(decoded.Stickers.Entries))
	for name, data := range files {
		if strings.HasPrefix(name, "sticker/files/") {
			decoded.Images[strings.TrimPrefix(name, "sticker/files/")] = data
		}
	}
	seen := make(map[string]bool)
	for _, entry := range decoded.Stickers.Entries {
		if !validStickerFilename(entry.FileName) || seen[strings.ToLower(entry.FileName)] {
			return decoded, fmt.Errorf("invalid sticker filename %q", entry.FileName)
		}
		seen[strings.ToLower(entry.FileName)] = true
		if _, ok := decoded.Images[entry.FileName]; !ok {
			return decoded, fmt.Errorf("sticker %q has no image", entry.ID)
		}
	}
	if len(decoded.Images) != len(decoded.Stickers.Entries) {
		return decoded, fmt.Errorf("ZIP contains unreferenced sticker images")
	}
	if err := ValidateSummaries(decoded.Summaries); err != nil {
		return decoded, err
	}
	if err := ValidateStickers(decoded.Stickers, decoded.Images); err != nil {
		return decoded, err
	}
	if err := memory.ValidateSnapshot(memorySnapshot(decoded.Memories)); err != nil {
		return decoded, err
	}
	return decoded, nil
}

// decodeMember decodes one archive member strictly. Restore cannot yet keep
// fields this backend does not model, so it refuses the archive and names the
// member and field instead of reporting a lossy restore as success.
func decodeMember(name string, data []byte, value any) error {
	data, err := dropRetiredFields(name, data)
	if errors.Is(err, errTrailingContent) {
		return fmt.Errorf("%s contains trailing content", name)
	}
	if err != nil {
		return fmt.Errorf("decode %s: %w", name, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		if field, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			return fmt.Errorf("%s contains field %s that this backend cannot preserve; restore it with a version that supports the field", name, field)
		}
		return fmt.Errorf("decode %s: %w", name, err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("%s contains trailing content", name)
	}
	return nil
}

var errTrailingContent = errors.New("trailing content")

// retiredFields lists keys that released versions exported and the current
// model retired on purpose, so discarding them loses no supported data. Paths
// use "[]" for every array element. Anything not listed here is refused.
var retiredFields = map[string][]string{
	// Memory visibility labels have no effect since scope-only recall (#334).
	"memory.json": {
		"private_entries[].visibility",
		"private_merge_archives[].sources[].visibility",
		"groups[].entries[].visibility",
		"groups[].merge_archives[].sources[].visibility",
	},
}

func dropRetiredFields(name string, data []byte) ([]byte, error) {
	paths := retiredFields[name]
	if len(paths) == 0 {
		return data, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var document any
	if err := decoder.Decode(&document); err != nil {
		return nil, err
	}
	// Rewriting keeps only the first value, so trailing content must be
	// rejected here; the strict decode afterwards sees only the rewrite.
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errTrailingContent
	}
	removed := false
	for _, path := range paths {
		dropPath(document, strings.Split(path, "."), &removed)
	}
	if !removed {
		return data, nil
	}
	return json.Marshal(document)
}

// dropPath deletes the key named by the last segment wherever the earlier
// segments lead, setting *removed when it deletes anything. A segment ending
// in "[]" descends into every element of that array.
func dropPath(node any, segments []string, removed *bool) {
	object, ok := node.(map[string]any)
	if !ok || len(segments) == 0 {
		return
	}
	key, each := strings.CutSuffix(segments[0], "[]")
	if len(segments) == 1 {
		if _, exists := object[key]; exists && !each {
			delete(object, key)
			*removed = true
		}
		return
	}
	if !each {
		dropPath(object[key], segments[1:], removed)
		return
	}
	items, _ := object[key].([]any)
	for _, item := range items {
		dropPath(item, segments[1:], removed)
	}
}
