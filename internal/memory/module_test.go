package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

func TestNativeMemoryIndependentPromptAndCombinedToolBudgets(t *testing.T) {
	root := t.TempDir()
	store := NewStore(root + "/private.json")
	m := Module{Reader: NewReader(store, 20), Gateway: NewGateway(), Groups: NewGroupManager(root, nil)}
	turn := Turn{Owner: "group:fixture", OwnerType: OwnerGroup, ActorUserID: "speaker", ActorPlatform: "onebot", Route: core.RouteContext{Platform: "qq", GroupID: "fixture"}}
	group, err := m.Groups.GetGroupStoreForPlatform(turn.Route.Platform, turn.Route.GroupID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 21 {
		if err := store.Save(MemoryEntry{ID: fmt.Sprintf("u%d", i), Owner: turn.ActorUserID, Content: fmt.Sprintf("needle-user-%d", i), Source: SourceManual}); err != nil {
			t.Fatal(err)
		}
		if err := group.Save(MemoryEntry{ID: fmt.Sprintf("g%d", i), Owner: GroupOwnerExplicit, Content: fmt.Sprintf("needle-group-%d", i), Source: SourceManual}); err != nil {
			t.Fatal(err)
		}
	}
	counts := func(want int) {
		t.Helper()
		for _, list := range []func() ([]MemoryEntry, error){store.ListAll, group.ListAll} {
			entries, err := list()
			if err != nil {
				t.Fatal(err)
			}
			got := 0
			for _, entry := range entries {
				got += entry.AccessCount
			}
			if got != want {
				t.Fatalf("recall count = %d, want %d", got, want)
			}
		}
	}
	for _, temporary := range []bool{true, false} {
		turn.Temporary = temporary
		fragment, err := m.Recall(t.Context(), turn, "needle")
		if err != nil || strings.Count(fragment, "needle-group-") != 20 || strings.Count(fragment, "needle-user-") != 20 {
			t.Fatalf("wrong prompt budget: %s %v", fragment, err)
		}
		if temporary {
			counts(0)
		} else {
			counts(20)
		}
	}
	for _, action := range []string{"list", "search"} {
		result, err := m.ExecuteTool(t.Context(), turn, fmt.Sprintf(`{"action":%q,"query":"needle"}`, action))
		var entries []MemoryEntry
		if err != nil || result.MemoryWritten || json.Unmarshal([]byte(result.Content), &entries) != nil || len(entries) != 20 {
			t.Fatalf("%s: %+v %v", action, result, err)
		}
		for i, entry := range entries {
			if (i%2 == 0) != (entry.ScopeType == ScopeGroup) {
				t.Fatalf("wrong interleave at %d: %+v", i, entry)
			}
		}
		if action == "list" {
			counts(20)
		} else {
			counts(30)
		}
	}
}

func TestNativeMemoryReflectionAdmissionIsNotAWrite(t *testing.T) {
	scope := runtimescope.New(nil, nil, nil)
	defer scope.Wait()
	defer scope.Cancel()
	root := t.TempDir()
	store := NewStore(root + "/private.json")
	seedMemoryEntries(t, store, []MemoryEntry{{ID: "fact", Owner: "fixture-a", Content: "fixture fact"}})
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	provider := &mockWriterLLM{customReply: func(core.ChatRequest) (string, error) {
		close(started)
		<-release
		return `{"topics":[]}`, nil
	}}
	reflector := NewReflector(store, NewCatalogStore(root+"/catalog.json"), provider, "fixture", Config{})
	reflector.Scope = scope
	manager := NewReflectionManager(reflector)
	manager.Scope = scope
	module := Module{Scope: scope, Reflections: manager}
	check := func(turn Turn, want string) {
		t.Helper()
		result, err := module.ExecuteTool(context.Background(), turn, `{"action":"reflect"}`)
		if err != nil || result.MemoryWritten || result.Content != want {
			t.Fatalf("%+v: %+v %v", turn, result, err)
		}
	}
	check(Turn{Owner: "fixture-a", Mock: true}, "模拟会话模式下禁用记忆反思重构")
	check(Turn{Owner: "group:fixture", Route: core.RouteContext{GroupID: "fixture"}}, "群聊暂不支持记忆反思整理")
	check(Turn{Owner: "fixture-a"}, "记忆反思任务已在后台启动，完成后会更新主题索引")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("reflection was not started")
	}
	check(Turn{Owner: "fixture-a"}, "记忆反思任务正在运行（范围：fixture-a）")
}

func TestCompletedTurnExtractionEligibility(t *testing.T) {
	turn := CompletedTurn{
		Owner: "group:fixture", GroupID: "fixture", UserText: "rendered", Reply: "spoken",
		Source: GroupMessage{Content: "original", SenderID: "speaker", MessageID: "source", ImageDescription: "image", MediaDescription: "media"},
	}
	for _, change := range []func(*CompletedTurn){
		func(t *CompletedTurn) { t.Temporary = true },
		func(t *CompletedTurn) { t.Mock = true },
		func(t *CompletedTurn) { t.MemoryWritten = true },
		func(t *CompletedTurn) { t.UserText = " " },
		func(t *CompletedTurn) { t.Silent = true },
	} {
		skipped := turn
		change(&skipped)
		if items := skipped.PendingItems(); len(items) != 0 {
			t.Fatalf("unexpected extraction: %+v", skipped)
		}
	}
	for _, silent := range []bool{false, true} {
		turn.Silent, turn.StaySilentCalled = silent, silent
		items := turn.PendingItems()
		if len(items) != 2 || items[0].Message.Content != "original" || items[1].Message.Content != "spoken" ||
			items[0].ImageDescription != "image" || items[0].MediaDescription != "media" ||
			items[1].ImageDescription != "" || items[1].MediaDescription != "" || items[1].MessageID != "source" {
			t.Fatalf("bad extraction pair: %+v", items)
		}
	}
	turn.Reply = ""
	if items := turn.PendingItems(); len(items) != 2 || items[1].Message.Content != "[stay_silent]" {
		t.Fatalf("genuine silence: %+v", items)
	}
}
