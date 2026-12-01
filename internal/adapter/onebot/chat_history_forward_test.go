package onebot

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestOneBotHistoryForwardText(t *testing.T) {
	raw := json.RawMessage(`[{"type":"node","data":{"content":[{"type":"text","data":{"text":"generated original"}},{"type":"image","data":{"url":"https://media.invalid/private"}}]}},{"type":"node","data":{"id":"fixture-reference"}}]`)
	text := historyForwardText(raw)
	if !strings.Contains(text, "generated original[image]") || !strings.Contains(text, "fixture-reference") || strings.Contains(text, "media.invalid") {
		t.Fatalf("forward original: %q", text)
	}
}

func TestHistoryMessageTextExpandsInlineForwardOnly(t *testing.T) {
	inline := json.RawMessage(`[{"type":"forward","data":{"id":"fwd-1","content":[` +
		`{"type":"node","data":{"nickname":"Alice","content":[{"type":"text","data":{"text":"hello"}},{"type":"image","data":{"file":"x"}}]}}]}}]`)
	if got, _ := historyArchiveText(inline); got != "[forward]\nAlice: hello[image]" {
		t.Fatalf("inline forward = %q", got)
	}
	idOnly := json.RawMessage(`[{"type":"forward","data":{"id":"fwd-1"}}]`)
	if got, _ := historyArchiveText(idOnly); got != "[forward]" {
		t.Fatalf("id-only forward = %q, want placeholder without a platform call", got)
	}
	huge := strings.Repeat("x", maxHistoryForwardText)
	bounded := json.RawMessage(`[{"type":"forward","data":{"content":[{"type":"node","data":{"nickname":"A","content":"` + huge + `"}}]}}]`)
	if got, _ := historyArchiveText(bounded); len(got) > len("[forward]")+maxHistoryForwardText || !strings.Contains(got, "xxxx") || !utf8.ValidString(got) {
		t.Fatalf("forward expansion not bounded: %d bytes", len(got))
	}
}

func TestHistoryForwardClipKeepsPrefixAndBudget(t *testing.T) {
	// Multi-byte text must be cut on a character boundary, marker included.
	text := strings.Repeat("文", maxHistoryForwardText)
	got := clipHistoryForward(text)
	if len(got) > maxHistoryForwardText || !utf8.ValidString(got) || !strings.HasSuffix(got, historyForwardMarker) || !strings.HasPrefix(got, "文文文") {
		t.Fatalf("clip = %d bytes valid=%v", len(got), utf8.ValidString(got))
	}
	// An expansion just under the limit is returned untouched.
	exact := strings.Repeat("a", maxHistoryForwardText-1)
	if clipHistoryForward(exact) != exact {
		t.Fatal("expansion within budget was modified")
	}
	// A single node larger than the budget keeps its readable beginning.
	raw := json.RawMessage(`[{"type":"forward","data":{"content":[{"type":"node","data":{"nickname":"Alice","content":"` + strings.Repeat("y", 2*maxHistoryForwardText) + `"}}]}}]`)
	archived, _ := historyArchiveText(raw)
	if len(archived) > len("[forward]")+maxHistoryForwardText || !strings.Contains(archived, "Alice: yyyy") {
		t.Fatalf("long first node lost: %d bytes", len(archived))
	}
}

func TestHistoryForwardKeepsReadableNodesBesideReferenceNode(t *testing.T) {
	raw := json.RawMessage(`[{"type":"forward","data":{"content":[` +
		`{"type":"node","data":{"nickname":"Alice","content":"readable"}},` +
		`{"type":"node","data":{"id":"ref-1"}}]}}]`)
	got, _ := historyArchiveText(raw)
	if !strings.Contains(got, "Alice: readable") || !strings.Contains(got, "[转发消息]") {
		t.Fatalf("mixed forward = %q", got)
	}
}
