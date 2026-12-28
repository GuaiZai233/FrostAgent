package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/google/jsonschema-go/jsonschema"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSendMsgToolRejectsStickerFlagWhenDisabled(t *testing.T) {
	t.Setenv(sticker.ActivityEnvKey, "0")
	result, err := SendMsgTool().Execute(`{"messages":[{"type":"image","url":"https://example.com/sticker.png","is_sticker":true}]}`)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"error":"表情包发送功能已被禁用，请管理员在 FrostAgent 后端启用此功能。"}`
	if result != want {
		t.Fatalf("result = %q, want %q", result, want)
	}
}

func TestSendMsgToolReplacesOnlyActivePolicyGuidance(t *testing.T) {
	tool := SendMsgTool()
	if got := tool.DescriptionWithPolicy(stickerDeliveryGuidance); got != tool.Description() {
		t.Fatalf("equivalent policy changed the native definition: %s", got)
	}
	if got := tool.DescriptionWithPolicy("replacement guidance"); got != strings.TrimSuffix(tool.Description(), stickerDeliveryGuidance)+"replacement guidance" {
		t.Fatalf("policy guidance appended twice or changed unrelated instructions: %s", got)
	}
	if got := tool.DescriptionWithPolicy(""); strings.Contains(got, "sticker") || !strings.Contains(got, NativeMentionGuidance) {
		t.Fatalf("retired guidance retained or native guidance lost: %s", got)
	}
}

func TestSendMsgToolAdvertisesNativeMentionContract(t *testing.T) {
	tool := SendMsgTool()
	for _, keyword := range []string{
		"mention_user",
		"plain",
		"user ID",
		"[@ID]",
		"[CQ:at,qq=ID]",
		nativeMentionExample,
	} {
		if !strings.Contains(tool.Description(), keyword) {
			t.Fatalf("send_message description is missing mention guidance keyword %q: %s", keyword, tool.Description())
		}
	}

	properties := tool.Parameters()["properties"].(map[string]any)
	messages := properties["messages"].(map[string]any)
	items := messages["items"].(map[string]any)
	branches := messageComponentBranches(t, items)
	seen := map[string]struct{}{}
	for _, branch := range branches {
		properties := branch["properties"].(map[string]any)
		typeSchema := properties["type"].(map[string]any)
		for _, kind := range typeSchema["enum"].([]string) {
			seen[kind] = struct{}{}
		}
	}
	kinds := make([]string, 0, len(seen))
	for kind := range seen {
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	if want := []string{"file", "image", "mention_specific", "mention_user", "plain", "quote", "record", "video"}; !slices.Equal(kinds, want) {
		t.Fatalf("send_message component types = %v, want %v", kinds, want)
	}
	mentionUser := findMessageComponentBranch(t, branches, "mention_user")
	if mentionUser == nil {
		t.Fatalf("send_message component union does not include mention_user: %v", branches)
	}
	messageProperties := mentionUser["properties"].(map[string]any)
	if !slices.Contains(mentionUser["required"].([]string), "mention_user_id") {
		t.Fatal("mention_user must require mention_user_id")
	}
	mentionUserIDSchema := messageProperties["mention_user_id"].(map[string]any)
	if mentionUserIDSchema["type"] != "string" {
		t.Fatalf("mention_user_id must be declared as a string: %v", mentionUserIDSchema)
	}
}

func messageComponentBranches(t *testing.T, items map[string]any) []map[string]any {
	t.Helper()
	raw, ok := items["anyOf"].([]any)
	if !ok {
		t.Fatalf("send_message items must be an anyOf union, got %v", items)
	}
	branches := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		branches = append(branches, item.(map[string]any))
	}
	return branches
}

func findMessageComponentBranch(t *testing.T, branches []map[string]any, kind string) map[string]any {
	t.Helper()
	for _, branch := range branches {
		properties := branch["properties"].(map[string]any)
		typeSchema := properties["type"].(map[string]any)
		enum := typeSchema["enum"].([]string)
		if slices.Contains(enum, kind) {
			return branch
		}
	}
	return nil
}

func TestSendMsgToolKeepsCurrentSessionBoundary(t *testing.T) {
	tool := SendMsgTool()
	properties := tool.Parameters()["properties"].(map[string]any)
	if _, exists := properties["session"]; exists {
		t.Fatal("basic schema must not advertise a session override")
	}
	for _, args := range []string{
		`{"session":"group:42","messages":[{"type":"plain","text":"fixture"}]}`,
		`{"target_group_id":"42","messages":[{"type":"plain","text":"fixture"}]}`,
		`{"target_user_id":"42","messages":[{"type":"plain","text":"fixture"}]}`,
		`{"target_user_id":"","messages":[{"type":"plain","text":"fixture"}]}`,
		`{"target_user_id":null,"messages":[{"type":"plain","text":"fixture"}]}`,
	} {
		result, err := tool.ExecuteResult(context.Background(), args)
		if err == nil || !strings.Contains(err.Error(), "qq_extend_messages") || result.MessagePayload != "" || result.PlatformActionPayload != "" {
			t.Fatalf("target override accepted: %+v %v", result, err)
		}
	}
}

func resolvedSendMessageSchema(t *testing.T) *jsonschema.Resolved {
	t.Helper()
	raw, err := json.Marshal(SendMsgTool().Parameters())
	if err != nil {
		t.Fatalf("marshal send_message schema: %v", err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("decode send_message schema: %v", err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatalf("resolve send_message schema: %v", err)
	}
	return resolved
}

func validateSendMessageJSON(t *testing.T, schema *jsonschema.Resolved, raw string) error {
	t.Helper()
	var instance any
	if err := json.Unmarshal([]byte(raw), &instance); err != nil {
		t.Fatalf("decode test payload %q: %v", raw, err)
	}
	return schema.Validate(instance)
}

func validateSendMessageValue(t *testing.T, schema *jsonschema.Resolved, value any) error {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode test payload: %v", err)
	}
	return validateSendMessageJSON(t, schema, string(raw))
}

func sendMessageValidComponents() []map[string]any {
	return []map[string]any{
		{"type": "plain", "text": "fixture"},
		{"type": "mention_user", "mention_user_id": "10001"},
		{"type": "quote", "message_id": "101"},
		{"type": "mention_specific", "message_id": "101"},
		{"type": "image", "path": "/sandbox/fixture.png"},
		{"type": "image", "url": "https://example.invalid/fixture.png", "is_sticker": true},
		{"type": "record", "path": "/sandbox/fixture.amr"},
		{"type": "record", "url": "https://example.invalid/fixture.amr"},
		{"type": "video", "path": "/sandbox/fixture.mp4"},
		{"type": "video", "url": "https://example.invalid/fixture.mp4"},
		{"type": "file", "path": "/sandbox/fixture.pdf"},
		{"type": "file", "url": "https://example.invalid/fixture.pdf"},
	}
}

func TestSendMsgToolSchemaAcceptsBasicTypesAndChains(t *testing.T) {
	schema := resolvedSendMessageSchema(t)
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"native mention chain", nativeMentionExample},
		{"specific reply chain", `{"messages":[{"type":"mention_specific","message_id":"101"},{"type":"plain","text":"fixture reply"}]}`},
		{"media chain", `{"messages":[{"type":"plain","text":"fixture"},{"type":"image","path":"/sandbox/fixture.png","is_sticker":true},{"type":"record","url":"https://example.invalid/fixture.amr"},{"type":"video","path":"/sandbox/fixture.mp4"},{"type":"file","url":"https://example.invalid/fixture.pdf"}]}`},
		{"plain", `{"messages":[{"type":"plain","text":"fixture"}]}`},
		{"mention_user", `{"messages":[{"type":"mention_user","mention_user_id":"10001"}]}`},
		{"quote", `{"messages":[{"type":"quote","message_id":"101"}]}`},
	} {
		if err := validateSendMessageJSON(t, schema, tc.raw); err != nil {
			t.Errorf("%s should be valid: %v", tc.name, err)
		}
	}
}

func TestSendMsgToolSchemaMediaSourceRules(t *testing.T) {
	schema := resolvedSendMessageSchema(t)
	mediaTypes := []string{"image", "record", "video", "file"}
	for _, kind := range mediaTypes {
		for _, source := range []struct {
			field string
			value string
		}{
			{"path", "/sandbox/fixture.bin"},
			{"url", "https://example.invalid/fixture.bin"},
		} {
			payload := map[string]any{"messages": []any{map[string]any{"type": kind, source.field: source.value}}}
			if err := validateSendMessageValue(t, schema, payload); err != nil {
				t.Errorf("%s with %s should be valid: %v", kind, source.field, err)
			}
		}
		missing := map[string]any{"messages": []any{map[string]any{"type": kind}}}
		if err := validateSendMessageValue(t, schema, missing); err == nil {
			t.Errorf("%s without path or url was accepted", kind)
		}
		both := map[string]any{"messages": []any{map[string]any{
			"type": kind,
			"path": "/sandbox/fixture.bin",
			"url":  "https://example.invalid/fixture.bin",
		}}}
		if err := validateSendMessageValue(t, schema, both); err == nil {
			t.Errorf("%s with both path and url was accepted", kind)
		}
	}
	imageStickerOnly := map[string]any{"messages": []any{map[string]any{"type": "image", "is_sticker": true}}}
	if err := validateSendMessageValue(t, schema, imageStickerOnly); err == nil {
		t.Error("image with only is_sticker and no source was accepted")
	}
}

func TestSendMsgToolSchemaRequiresComponentType(t *testing.T) {
	schema := resolvedSendMessageSchema(t)
	for _, component := range sendMessageValidComponents() {
		withoutType := make(map[string]any, len(component)-1)
		for key, value := range component {
			if key != "type" {
				withoutType[key] = value
			}
		}
		payload := map[string]any{"messages": []any{withoutType}}
		if err := validateSendMessageValue(t, schema, payload); err == nil {
			t.Errorf("%v component without type was accepted", withoutType)
		}
	}
}

func TestSendMsgToolSchemaStickerScope(t *testing.T) {
	schema := resolvedSendMessageSchema(t)
	for _, source := range []struct {
		field string
		value string
	}{
		{"path", "/sandbox/fixture.png"},
		{"url", "https://example.invalid/fixture.png"},
	} {
		payload := map[string]any{"messages": []any{map[string]any{
			"type":       "image",
			source.field: source.value,
			"is_sticker": true,
		}}}
		if err := validateSendMessageValue(t, schema, payload); err != nil {
			t.Errorf("image with %s and is_sticker should be valid: %v", source.field, err)
		}
	}
	for _, component := range sendMessageValidComponents() {
		if component["type"] == "image" {
			continue
		}
		withSticker := make(map[string]any, len(component)+1)
		for key, value := range component {
			withSticker[key] = value
		}
		withSticker["is_sticker"] = true
		payload := map[string]any{"messages": []any{withSticker}}
		if err := validateSendMessageValue(t, schema, payload); err == nil {
			t.Errorf("%v component accepted image-only field is_sticker", component)
		}
	}
}

func TestSendMsgToolSchemaRejectsWrongFieldsForPlainAndMentionSpecific(t *testing.T) {
	schema := resolvedSendMessageSchema(t)
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"plain URL", `{"messages":[{"type":"plain","url":"https://example.invalid/fixture.png"}]}`},
		{"plain path", `{"messages":[{"type":"plain","path":"/sandbox/fixture.png"}]}`},
		{"mention_specific URL", `{"messages":[{"type":"mention_specific","url":"https://example.invalid/fixture.png"}]}`},
		{"mention_specific path", `{"messages":[{"type":"mention_specific","path":"/sandbox/fixture.png"}]}`},
		{"plain URL with text", `{"messages":[{"type":"plain","text":"fixture","url":"https://example.invalid/fixture.png"}]}`},
		{"plain path with text", `{"messages":[{"type":"plain","text":"fixture","path":"/sandbox/fixture.png"}]}`},
		{"mention_specific URL with message_id and plain", `{"messages":[{"type":"mention_specific","message_id":"101","url":"https://example.invalid/fixture.png"},{"type":"plain","text":"fixture reply"}]}`},
		{"mention_specific path with message_id and plain", `{"messages":[{"type":"mention_specific","message_id":"101","path":"/sandbox/fixture.png"},{"type":"plain","text":"fixture reply"}]}`},
		{"plain missing text", `{"messages":[{"type":"plain"}]}`},
		{"mention_specific missing message_id", `{"messages":[{"type":"mention_specific"}]}`},
		{"quote missing message_id", `{"messages":[{"type":"quote"}]}`},
	} {
		if err := validateSendMessageJSON(t, schema, tc.raw); err == nil {
			t.Errorf("%s was accepted by the schema", tc.name)
		}
	}
}

func TestSendMsgToolSchemaRejectsForbiddenFields(t *testing.T) {
	schema := resolvedSendMessageSchema(t)
	forbidden := map[string]any{
		"unknown_field":   true,
		"name":            "fixture.bin",
		"folder_id":       "fixture-folder",
		"thumb":           "/sandbox/fixture.jpg",
		"summary":         "fixture summary",
		"transfer":        "inline",
		"data":            map[string]any{"id": "10001"},
		"sticker_index":   0,
		"target_group_id": "42",
		"target_user_id":  "42",
	}
	for _, component := range sendMessageValidComponents() {
		for field, value := range forbidden {
			withExtra := make(map[string]any, len(component)+1)
			for key, existing := range component {
				withExtra[key] = existing
			}
			withExtra[field] = value
			payload := map[string]any{"messages": []any{withExtra}}
			if err := validateSendMessageValue(t, schema, payload); err == nil {
				t.Errorf("%v component accepted forbidden field %q", component, field)
			}
		}
	}
}

func TestSendMsgToolSanitizedSchemaHasNoAnyOfSiblings(t *testing.T) {
	assertNoAnyOfSiblings(t, core.SanitizeToolSchema(SendMsgTool().Parameters()), "parameters")
}

func assertNoAnyOfSiblings(t *testing.T, value any, path string) {
	t.Helper()
	switch node := value.(type) {
	case map[string]any:
		if _, hasAnyOf := node["anyOf"]; hasAnyOf && len(node) != 1 {
			t.Errorf("%s has anyOf alongside sibling keys: %v", path, node)
		}
		for key, child := range node {
			assertNoAnyOfSiblings(t, child, path+"."+key)
		}
	case []any:
		for index, child := range node {
			assertNoAnyOfSiblings(t, child, fmt.Sprintf("%s[%d]", path, index))
		}
	}
}

func TestSendMsgToolExecuteNormalizesValidPayload(t *testing.T) {
	tool := SendMsgTool()
	got, err := tool.Execute(`{"messages":[{"type":"plain","text":"hello"},{"type":"image","url":"https://example.com/a.png"}]}`)
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	var payload struct {
		Messages []Msg `json:"messages"`
	}
	if err := json.Unmarshal([]byte(got), &payload); err != nil {
		t.Fatalf("Execute returned invalid JSON: %v", err)
	}
	if len(payload.Messages) != 2 || payload.Messages[0].Text != "hello" || payload.Messages[1].URL == "" {
		t.Fatalf("unexpected normalized payload: %+v", payload)
	}
}

func TestSendMsgToolExecuteRejectsInvalidPayload(t *testing.T) {
	tool := SendMsgTool()
	cases := []string{
		`not-json`,
		`{"messages":[]}`,
		`{"messages":[{"type":"plain"}]}`,
		`{"messages":[{"type":"image"}]}`,
		`{"messages":[{"type":"unknown"}]}`,
		`{"messages":[{"type":"mention_user"}]}`,
		`{"messages":[{"type":"mention_user","mention_user_id":"  "}]}`,
		`{"messages":[{"type":"plain","url":"https://example.invalid/fixture.png"}]}`,
		`{"messages":[{"type":"mention_specific","url":"https://example.invalid/fixture.png"},{"type":"plain","text":"fixture"}]}`,
	}
	for _, tc := range cases {
		if got, err := tool.Execute(tc); err == nil || strings.TrimSpace(got) != "" {
			t.Fatalf("Execute(%s) = (%q, %v), want error and empty result", tc, got, err)
		}
	}
}

func TestBuildOneBotMessageSupportsFile(t *testing.T) {
	segments, err := BuildOneBotMessage([]Msg{{Type: "file", URL: "https://example.com/a.zip"}})
	if err != nil {
		t.Fatalf("BuildOneBotMessage returned error: %v", err)
	}
	if len(segments) != 1 || segments[0].Type != "file" || segments[0].Data["file"] == "" {
		t.Fatalf("unexpected segments: %+v", segments)
	}
}

func TestBuildOneBotMessageEncodesStickerPathAsBase64(t *testing.T) {
	content := []byte("sticker image")
	path := filepath.Join(t.TempDir(), "sticker.png")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write sticker fixture: %v", err)
	}

	segments, err := BuildOneBotMessage([]Msg{{
		Type:      "image",
		Path:      path,
		URL:       "/api/sticker/example/image",
		IsSticker: true,
	}})
	if err != nil {
		t.Fatalf("BuildOneBotMessage returned error: %v", err)
	}
	if len(segments) != 1 {
		t.Fatalf("unexpected segments: %+v", segments)
	}
	wantFile := "base64://" + base64.StdEncoding.EncodeToString(content)
	if got := segments[0].Data["file"]; got != wantFile {
		t.Fatalf("sticker file = %q, want %q", got, wantFile)
	}
	if got := segments[0].Data["sub_type"]; got != 1 {
		t.Fatalf("sticker sub_type = %v, want 1", got)
	}
	if got := segments[0].Data["subType"]; got != 1 {
		t.Fatalf("sticker subType = %v, want 1", got)
	}
}

func TestBuildOneBotMessageReturnsStickerReadError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.png")
	segments, err := BuildOneBotMessage([]Msg{{Type: "image", Path: path, IsSticker: true}})
	if err == nil {
		t.Fatalf("BuildOneBotMessage returned no error for missing sticker: %+v", segments)
	}
	if len(segments) != 0 {
		t.Fatalf("BuildOneBotMessage returned partial segments: %+v", segments)
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatalf("error %q does not identify missing sticker path %q", err, path)
	}
}

func TestBuildOneBotMessageKeepsRegularImagePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "regular.png")
	if err := os.WriteFile(path, []byte("regular image payload"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	segments, err := BuildOneBotMessage([]Msg{{Type: "image", Path: path}})
	if err != nil {
		t.Fatalf("BuildOneBotMessage returned error: %v", err)
	}
	if len(segments) != 1 || segments[0].Data["file"] != "file://"+path {
		t.Fatalf("unexpected segments: %+v", segments)
	}
	if _, ok := segments[0].Data["sub_type"]; ok {
		t.Fatalf("regular image unexpectedly has sticker subtype: %+v", segments[0])
	}
	if _, ok := segments[0].Data["subType"]; ok {
		t.Fatalf("regular image unexpectedly has LLBot sticker subtype: %+v", segments[0])
	}
}

func TestBuildOneBotMessage_PreflightFailFastForAllMediaTypes(t *testing.T) {
	mediaTypes := []string{"image", "record", "video", "file"}

	// 1. Missing file fails fast for all media types
	for _, mt := range mediaTypes {
		missingPath := filepath.Join(t.TempDir(), "nonexistent_"+mt+".dat")
		segments, err := BuildOneBotMessage([]Msg{{Type: mt, Path: missingPath}})
		if err == nil {
			t.Fatalf("expected preflight error for missing %s, got segments: %+v", mt, segments)
		}
		if !strings.Contains(err.Error(), missingPath) {
			t.Fatalf("error %q should mention missing path %q", err, missingPath)
		}
	}

	// 2. Empty file fails fast for all media types
	for _, mt := range mediaTypes {
		emptyPath := filepath.Join(t.TempDir(), "empty_"+mt+".dat")
		if err := os.WriteFile(emptyPath, []byte{}, 0o600); err != nil {
			t.Fatalf("write empty fixture: %v", err)
		}
		segments, err := BuildOneBotMessage([]Msg{{Type: mt, Path: emptyPath}})
		if err == nil {
			t.Fatalf("expected preflight error for empty %s, got segments: %+v", mt, segments)
		}
		if !strings.Contains(err.Error(), "为空") {
			t.Fatalf("error %q should mention '为空' for empty path %q", err, emptyPath)
		}
	}

	// 3. Valid local file succeeds for all media types
	for _, mt := range mediaTypes {
		validPath := filepath.Join(t.TempDir(), "valid_"+mt+".dat")
		if err := os.WriteFile(validPath, []byte("valid content"), 0o600); err != nil {
			t.Fatalf("write valid fixture: %v", err)
		}
		segments, err := BuildOneBotMessage([]Msg{{Type: mt, Path: validPath}})
		if err != nil {
			t.Fatalf("expected success for valid %s, got err: %v", mt, err)
		}
		if len(segments) != 1 || segments[0].Type != mt {
			t.Fatalf("unexpected segments for %s: %+v", mt, segments)
		}
	}
}

func TestBuildOneBotMessage_SparseLargeFileDoesNotExhaustMemory(t *testing.T) {
	// Create a 1GB sparse file to verify preflight validation uses O(1) memory and does not read full file
	path := filepath.Join(t.TempDir(), "sparse_video.mp4")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create sparse file: %v", err)
	}
	const oneGB = int64(1024 * 1024 * 1024)
	if err := f.Truncate(oneGB); err != nil {
		f.Close()
		t.Fatalf("truncate sparse file to 1GB: %v", err)
	}
	if _, err := f.WriteAt([]byte{0x01}, 0); err != nil {
		f.Close()
		t.Fatalf("write probe byte: %v", err)
	}
	f.Close()

	segments, err := BuildOneBotMessage([]Msg{{Type: "video", Path: path}})
	if err != nil {
		t.Fatalf("expected success for 1GB sparse file, got err: %v", err)
	}
	if len(segments) != 1 || segments[0].Data["file"] != "file://"+path {
		t.Fatalf("unexpected segments for 1GB sparse file: %+v", segments)
	}
}

func TestSendMsgToolMentionExampleReachesNativeOneBotChain(t *testing.T) {
	result, err := SendMsgTool().ExecuteResult(context.Background(), nativeMentionExample)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Messages []Msg `json:"messages"`
	}
	if err := json.Unmarshal([]byte(result.MessagePayload), &payload); err != nil {
		t.Fatalf("missing delivery payload: %v", err)
	}
	chain, err := BuildOneBotMessage(payload.Messages)
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) != 2 || chain[0].Type != "at" || chain[0].Data["qq"] != "10001" ||
		chain[1].Type != "text" || chain[1].Data["text"] != " 你好" {
		t.Fatalf("documented example must yield a native mention followed by text: %+v", chain)
	}
}

func TestSendMsgToolKeepsMentionSyntaxLiteral(t *testing.T) {
	const text = "语法示例：[@10001] @Example [CQ:at,qq=10001]"
	args, err := json.Marshal(map[string]any{"messages": []Msg{{Type: "plain", Text: text}}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := SendMsgTool().Execute(string(args))
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Messages []Msg `json:"messages"`
	}
	if err := json.Unmarshal([]byte(result), &payload); err != nil {
		t.Fatal(err)
	}
	chain, err := BuildOneBotMessage(payload.Messages)
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) != 1 || chain[0].Type != "text" || chain[0].Data["text"] != text {
		t.Fatalf("literal syntax must stay text: %+v", chain)
	}
}
