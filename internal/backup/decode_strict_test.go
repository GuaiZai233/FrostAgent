package backup

import (
	"strings"
	"testing"
)

func TestDecodeMemberAcceptsOnlyRetiredUnknownFields(t *testing.T) {
	entry := `{"id":"synthetic-memory","owner":"synthetic-user","content":"synthetic fact","tags":[],"source":"manual",` +
		`"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z","access_count":9007199254740993,"visibility":"public"}`
	archive := `{"merged_id":"synthetic-merged","owner":"synthetic-user","sources":[` + entry + `],"merged_at":"2026-01-01T00:00:00Z"}`
	retired := `{"format_version":1,"private_entries":[` + entry + `],"private_merge_archives":[` + archive + `],` +
		`"groups":[{"platform":"qq","group_id":"qq:group:1","profile":null,"entries":[` + entry + `],"merge_archives":[` + archive + `]}],"duplicate_warning":""}`
	var memories Memories
	if err := decodeMember("memory.json", []byte(retired), &memories); err != nil {
		t.Fatal("retired visibility labels rejected:", err)
	}
	if memories.PrivateEntries[0].AccessCount != 9007199254740993 || memories.Groups[0].Archives[0].Sources[0].Content != "synthetic fact" {
		t.Fatalf("retired-field removal changed known data: %+v", memories)
	}
	for _, unknown := range []string{
		strings.Replace(retired, `"visibility":"public"`, `"visibility":"public","source_excerpt_language":"zh-CN"`, 1),
		strings.Replace(retired, `"duplicate_warning":""`, `"duplicate_warning":"","visibility":"top-level"`, 1),
	} {
		err := decodeMember("memory.json", []byte(unknown), &Memories{})
		if err == nil || !strings.Contains(err.Error(), "memory.json contains field") {
			t.Fatalf("unknown field accepted or unnamed: %v", err)
		}
	}
	for _, trailing := range []string{retired + `{"format_version":1}`, retired + ` []`, retired + ` "extra"`} {
		err := decodeMember("memory.json", []byte(trailing), &Memories{})
		if err == nil || !strings.Contains(err.Error(), "memory.json contains trailing content") {
			t.Fatalf("trailing value after a retired field accepted: %v", err)
		}
	}
	if err := decodeMember("setting.json", []byte(`{"format_version":1,"visibility":"x"}`), &Settings{}); err == nil {
		t.Fatal("retired memory path applied to another member")
	}
}
