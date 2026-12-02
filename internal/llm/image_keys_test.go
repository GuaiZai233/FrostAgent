package llm

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

const (
	syntheticKeyA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	syntheticKeyB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestCheckpointRestartKeepsPrivateAndGroupImageKeys(t *testing.T) {
	dir := t.TempDir()
	sm := persistentManager(t, dir)

	private := sm.GetOrCreate("private:synthetic")
	private.AddMessage(core.ChatMessage{Role: core.RoleUser, Content: "User Message: [图片]"})
	private.AddMessage(core.ChatMessage{Role: core.RoleAssistant, Content: "[image sticker.png]"})
	private.SetHistoryImageKeys(private.historySeq[0], []string{syntheticKeyA})
	private.SetHistoryImageKeys(private.historySeq[1], []string{syntheticKeyB})

	group := sm.GetOrCreate("group:synthetic")
	group.AppendGroupCompactMessage(GroupCompactMessage{Role: "user", Sender: "synthetic", Content: "[图片]", ImageKeys: []string{syntheticKeyA}}, 0)

	next := persistentManager(t, dir)
	_, history := next.GetOrCreate("private:synthetic").SnapshotPrivateContext(50)
	if len(history) != 2 || !reflect.DeepEqual(history[0].ImageKeys, []string{syntheticKeyA}) || !reflect.DeepEqual(history[1].ImageKeys, []string{syntheticKeyB}) {
		t.Fatalf("private history keys lost across restart: %+v", history)
	}
	snapshot := next.GetOrCreate("group:synthetic").SnapshotGroupContext(50, 100000, "")
	if len(snapshot.RecentStructuredMessages) != 1 || !reflect.DeepEqual(snapshot.RecentStructuredMessages[0].ImageKeys, []string{syntheticKeyA}) {
		t.Fatalf("group buffer keys lost across restart: %+v", snapshot.RecentStructuredMessages)
	}
}

func TestImageKeysNeverEnterModelPayloads(t *testing.T) {
	message := ChatMessage{Role: "user", Content: "[图片]", ImageKeys: []string{syntheticKeyA}}
	data, err := json.Marshal(message)
	if err != nil || strings.Contains(string(data), syntheticKeyA) {
		t.Fatalf("chat message encoding leaked the key: %s %v", data, err)
	}
	group := FormatGroupCompactMessagesJSONL([]GroupCompactMessage{{Role: "user", Content: "[图片]", ImageKeys: []string{syntheticKeyA}}})
	if strings.Contains(group, syntheticKeyA) {
		t.Fatalf("group compact input leaked the key: %s", group)
	}
}

func TestPublicReplyLogPairsKeysWithFinalPrivateHistory(t *testing.T) {
	session := NewSessionManager().GetOrCreate("private:synthetic")
	log := NewPublicReplyLog(session, session.Epoch())
	log.RecordWithImages("hello [image a.png]", []string{syntheticKeyA}, nil)
	log.RecordWithImages("plain", nil, nil)
	log.RecordWithImages("[image b.png]", []string{syntheticKeyB}, nil)
	if !log.CommitFinal("hello [image a.png]\nplain\n[image b.png]", false) {
		t.Fatal("final commit rejected")
	}
	history := session.Snapshot()
	if len(history) != 1 || !reflect.DeepEqual(history[0].ImageKeys, []string{syntheticKeyA, syntheticKeyB}) {
		t.Fatalf("final reply keys not paired per placeholder: %+v", history)
	}

	// A rewritten final with a different placeholder count must not borrow keys.
	other := NewSessionManager().GetOrCreate("private:synthetic-other")
	rewritten := NewPublicReplyLog(other, other.Epoch())
	rewritten.RecordWithImages("[image a.png]", []string{syntheticKeyA}, nil)
	rewritten.CommitFinal("no images any more", false)
	// The delivered image stays in history with its own key; the distinct final
	// is a separate entry that owns none.
	if got := other.Snapshot(); len(got) != 2 || !reflect.DeepEqual(got[0].ImageKeys, []string{syntheticKeyA}) || len(got[1].ImageKeys) != 0 {
		t.Fatalf("mismatched final reused keys: %+v", got)
	}
}

func TestAlignImageKeysPadsPlaceholdersWithoutKeys(t *testing.T) {
	if got := alignImageKeys("[图片] and [image x.png]", []string{syntheticKeyA, ""}); !reflect.DeepEqual(got, []string{syntheticKeyA, ""}) {
		t.Fatalf("got %#v", got)
	}
	// A count that disagrees with the text cannot say which placeholder owns the key.
	if got := alignImageKeys("[图片] and [image x.png]", []string{syntheticKeyA}); !reflect.DeepEqual(got, []string{"", ""}) {
		t.Fatalf("got %#v", got)
	}
	if got := alignImageKeys("no placeholders", []string{syntheticKeyA}); got != nil {
		t.Fatalf("got %#v", got)
	}
}

func TestPublicReplyLogRejectsKeysForDifferentFinalText(t *testing.T) {
	session := NewSessionManager().GetOrCreate("private:synthetic")
	log := NewPublicReplyLog(session, session.Epoch())
	log.RecordWithImages("[image a.png]", []string{syntheticKeyA}, nil)
	// Same placeholder count, different text: must not borrow the recorded key.
	log.CommitFinal("[图片] changed", false)
	if got := session.Snapshot(); len(got) != 2 || !reflect.DeepEqual(got[0].ImageKeys, []string{syntheticKeyA}) || len(got[1].ImageKeys) != 0 {
		t.Fatalf("different text of equal placeholder count reused keys: %+v", got)
	}
}

// Progress snapshots that first equal the delivered image placeholder and then
// grow past it must not leave the image key on the final entry.
func TestPublicReplyLogClearsBorrowedKeysWhenFinalGrows(t *testing.T) {
	session := NewSessionManager().GetOrCreate("private:synthetic-grow")
	log := NewPublicReplyLog(session, session.Epoch())
	log.RecordWithImages("[image a.png]", []string{syntheticKeyA}, nil)
	log.RecordFinalProgress("[image a.png]", nil)
	log.RecordFinalProgress("[image a.png]\n\nfinished", nil)
	if !log.CommitFinal("[image a.png]\n\nfinished", false) {
		t.Fatal("final commit rejected")
	}
	log.Finish(false)
	got := session.Snapshot()
	if len(got) != 2 || !reflect.DeepEqual(got[0].ImageKeys, []string{syntheticKeyA}) || len(got[1].ImageKeys) != 0 || got[1].Content != "[image a.png]\n\nfinished" {
		t.Fatalf("only the delivered image entry may keep the key: %+v", got)
	}
}

// A literal text final that spells the same placeholder as a delivered image is a
// separate message: it must not borrow the image's preview key, whether it is
// committed directly or first published through final progress.
func TestPublicReplyLogPlainTextFinalDoesNotBorrowImageKey(t *testing.T) {
	for _, withProgress := range []bool{false, true} {
		session := NewSessionManager().GetOrCreate("private:synthetic-literal")
		log := NewPublicReplyLog(session, session.Epoch())
		log.RecordDelivery("[image a.png]", nil, []string{syntheticKeyA}, nil)
		if withProgress {
			log.RecordFinalProgress("[image a.png]", nil)
		}
		if !log.CommitFinalVisible("[image a.png]", rendered("[image a.png]"), false) {
			t.Fatalf("withProgress=%v: final commit rejected", withProgress)
		}
		log.Finish(false)
		got := session.Snapshot()
		if len(got) != 2 || !reflect.DeepEqual(got[0].ImageKeys, []string{syntheticKeyA}) || len(got[1].ImageKeys) != 0 {
			t.Fatalf("withProgress=%v: only the delivered image keeps the key: %+v", withProgress, got)
		}
	}
}
