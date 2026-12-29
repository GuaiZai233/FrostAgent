package admincmd

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/groupsummary"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/internal/sessionstate"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type mockLLM struct {
	mu       sync.Mutex
	response string
	err      error
}

func (m *mockLLM) Chat(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return nil, m.err
	}
	resp := m.response
	if resp == "" {
		resp = "这是压缩总结测试结果"
	}
	return &core.ChatResponse{
		Message: core.ChatMessage{
			Role:    core.RoleAssistant,
			Content: resp,
		},
	}, nil
}

func TestExecutor_Reset(t *testing.T) {
	tmpDir := t.TempDir()
	summaryStore, err := groupsummary.NewStore(filepath.Join(tmpDir, "summaries.json"))
	if err != nil {
		t.Fatalf("failed to open summary store: %v", err)
	}

	sessionMgr := llm.NewSessionManager()
	sessionID := "test:group:1001"
	session := sessionMgr.GetOrCreate(sessionID)
	session.AddMessage(core.ChatMessage{Role: core.RoleUser, Content: "hello"})
	session.SetGroupRunningSummary("old summary")
	session.AppendGroupCompactMessage(llm.GroupCompactMessage{Content: "msg1"}, 10)

	// Persist summary in store
	_, _ = summaryStore.Upsert(sessionID, "persisted summary", 0)

	// Start active in-flight run
	runCtx, _, cancelRun := session.BeginRun(context.Background())
	defer cancelRun()

	engine := &llm.Engine{
		SessionManager:    sessionMgr,
		GroupSummaryStore: summaryStore,
		ModelName:         "mock-model",
		Provider:          &mockLLM{},
	}

	exec := NewExecutor(engine)
	var replies []string
	replyFunc := func(ctx context.Context, text string, isIntermediate bool) error {
		replies = append(replies, text)
		return nil
	}

	cmdCtx := CommandContext{
		SessionID:    sessionID,
		Owner:        "group:1001",
		IsGroup:      true,
		CallerUserID: "admin-1",
		RouteScope:   modelservice.Scope{Platform: "test", GroupID: "1001"},
		Reply:        replyFunc,
	}

	initialEpoch := session.Epoch()
	cmd := ParsedCommand{Type: CmdReset}

	if err := exec.Execute(context.Background(), cmdCtx, cmd); err != nil {
		t.Fatalf("Execute reset failed: %v", err)
	}

	// 1. In-flight run context should be cancelled
	select {
	case <-runCtx.Done():
		// ok
	default:
		t.Errorf("expected active run context to be cancelled by reset")
	}

	// 2. Epoch should be incremented
	if session.Epoch() <= initialEpoch {
		t.Errorf("expected session epoch to increment, got %d <= %d", session.Epoch(), initialEpoch)
	}

	// 3. History and buffers should be cleared
	if len(session.Snapshot()) != 0 {
		t.Errorf("expected empty history, got %d messages", len(session.Snapshot()))
	}
	if session.GroupRunningSummary() != "" {
		t.Errorf("expected empty group running summary, got %q", session.GroupRunningSummary())
	}
	if session.GroupCompactBufferCount() != 0 {
		t.Errorf("expected empty uncompacted buffer, got %d items", session.GroupCompactBufferCount())
	}

	// 4. Persisted summary in store should be deleted
	if _, ok, _ := summaryStore.Get(sessionID); ok {
		t.Errorf("expected summary in store to be deleted")
	}

	// 5. Reply received
	if len(replies) == 0 || replies[0] != "当前会话已重置。" {
		t.Errorf("unexpected replies: %v", replies)
	}
}

func TestExecutor_ResetReserveCompact_Group(t *testing.T) {
	summaryStore, err := groupsummary.NewStore(filepath.Join(t.TempDir(), "summaries.json"))
	if err != nil {
		t.Fatalf("failed to open summary store: %v", err)
	}
	sessionMgr := llm.NewSessionManager()
	const sessionID = "test:group:reserve"
	session := sessionMgr.GetOrCreate(sessionID)
	originals := []llm.GroupCompactMessage{
		{Role: "user", Sender: "Alice", SenderID: "synthetic-user-a", Content: "群聊原文一", MessageID: "synthetic-msg-1", Time: "10:00:00"},
		{Role: "assistant", Sender: "Bot", SenderID: "synthetic-bot", Content: "群聊原文二", MessageID: "synthetic-msg-2", Time: "10:00:01"},
	}
	for _, msg := range originals {
		session.AppendGroupCompactMessage(msg, 10)
	}
	snapshot, ready := session.SnapshotGroupCompact(2)
	if !ready || !session.CommitGroupCompact(snapshot, "批次的滚动摘要") {
		t.Fatal("failed to prepare committed group compact batch")
	}
	session.AppendGroupCompactMessage(llm.GroupCompactMessage{
		Role: "user", Sender: "Bob", SenderID: "synthetic-user-b", Content: "尚未压缩的消息", MessageID: "synthetic-msg-3",
	}, 10)
	if _, err := summaryStore.Upsert(sessionID, "disk running summary", 0); err != nil {
		t.Fatalf("failed to seed summary store: %v", err)
	}
	runCtx, _, cancelRun := session.BeginRun(context.Background())
	defer cancelRun()

	engine := &llm.Engine{SessionManager: sessionMgr, GroupSummaryStore: summaryStore, ModelName: "synthetic-model"}
	exec := NewExecutor(engine)
	var replies []string
	cmdCtx := CommandContext{
		SessionID: sessionID, Owner: "group:reserve", IsGroup: true, CallerUserID: "synthetic-admin",
		Reply: func(ctx context.Context, text string, intermediate bool) error {
			replies = append(replies, text)
			return nil
		},
	}
	cmd, candidate, err := ParseCandidate("/reset --reserve-compact", "/")
	if err != nil || !candidate || !cmd.ReserveCompact {
		t.Fatalf("parse reserve reset = (%+v, %v, %v)", cmd, candidate, err)
	}
	initialEpoch := session.Epoch()
	if err := exec.Execute(context.Background(), cmdCtx, cmd); err != nil {
		t.Fatalf("Execute reserve reset failed: %v", err)
	}
	select {
	case <-runCtx.Done():
	default:
		t.Fatal("reserve reset did not cancel the active run")
	}
	if session.Epoch() <= initialEpoch {
		t.Fatal("reserve reset did not advance the epoch")
	}
	after := session.SnapshotGroupContextForInspection(20, 10000, "")
	if after.RunningSummary != "" || len(after.RecentMessages) != 0 || len(after.RecentStructuredMessages) != 0 {
		t.Fatalf("active group context was not cleared: %+v", after)
	}
	if len(after.SummaryGroups) != 1 || len(after.SummaryGroups[0].StructuredMsgs) != len(originals) {
		t.Fatalf("compact source batch was not preserved: %+v", after.SummaryGroups)
	}
	if after.SummaryGroups[0].Summary != "" {
		t.Fatalf("compressed group summary was retained as active context: %q", after.SummaryGroups[0].Summary)
	}
	for i, original := range originals {
		got := after.SummaryGroups[0].StructuredMsgs[i]
		if got.Content != original.Content || got.Role != original.Role || got.MessageID != original.MessageID {
			t.Fatalf("preserved source[%d] changed: got %+v want %+v", i, got, original)
		}
	}
	if _, ok, err := summaryStore.Get(sessionID); err != nil || ok {
		t.Fatalf("persisted running summary still exists: ok=%v err=%v", ok, err)
	}
	if len(replies) != 1 || replies[0] != "当前会话上下文已重置，最近一次 compact 原文已保留。" {
		t.Fatalf("unexpected replies: %v", replies)
	}
	if modelView := session.SnapshotGroupContext(20, 10000, ""); modelView.RunningSummary != "" || len(modelView.SummaryGroups) != 0 {
		t.Fatalf("retained compact leaked into model context: %+v", modelView)
	}

	session.AppendGroupCompactMessage(llm.GroupCompactMessage{Role: "user", Content: "新话题"}, 10)
	next := session.SnapshotGroupContextForInspection(20, 10000, "")
	if next.RunningSummary != "" || len(next.RecentStructuredMessages) != 1 || next.RecentStructuredMessages[0].Content != "新话题" {
		t.Fatalf("preserved compact leaked into active group context: %+v", next)
	}
	if len(next.SummaryGroups) != 1 || len(next.SummaryGroups[0].StructuredMsgs) != len(originals) {
		t.Fatalf("preserved compact should remain inspectable until replaced: %+v", next.SummaryGroups)
	}
}

func TestExecutor_ResetReserveCompact_Private(t *testing.T) {
	sessionMgr := llm.NewSessionManager()
	const sessionID = "test:private:reserve"
	session := sessionMgr.GetOrCreate(sessionID)
	session.AddMessage(core.ChatMessage{Role: core.RoleUser, Content: "私聊原文一"})
	session.AddMessage(core.ChatMessage{Role: core.RoleAssistant, Content: "私聊原文二"})
	snapshot, err := session.SnapshotPrivateCompact()
	if err != nil || !session.CommitPrivateCompact(snapshot, "私聊批次摘要") {
		t.Fatalf("failed to prepare private compact: %v", err)
	}
	session.AddMessage(core.ChatMessage{Role: core.RoleUser, Content: "尚未压缩的新消息"})
	session.SetLastPromptTrace("stale system prompt", "stale-model")
	session.SetLastUserPromptAtEpoch(session.Epoch(), "stale user prompt")
	runCtx, _, cancelRun := session.BeginRun(context.Background())
	defer cancelRun()

	engine := &llm.Engine{SessionManager: sessionMgr}
	exec := NewExecutor(engine)
	var replies []string
	cmdCtx := CommandContext{
		SessionID: sessionID, Owner: "private:reserve", CallerUserID: "synthetic-admin",
		Reply: func(ctx context.Context, text string, intermediate bool) error {
			replies = append(replies, text)
			return nil
		},
	}
	initialEpoch := session.Epoch()
	// Executor also accepts the option when a caller constructs ParsedCommand directly.
	if err := exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdReset, Args: []string{ResetReserveCompactArg}}); err != nil {
		t.Fatalf("Execute reserve reset failed: %v", err)
	}
	select {
	case <-runCtx.Done():
	default:
		t.Fatal("reserve reset did not cancel the active run")
	}
	if session.Epoch() <= initialEpoch || len(session.Snapshot()) != 0 || session.PrivateRunningSummary() != "" {
		t.Fatal("reserve reset did not clear active private context")
	}
	if system, model := session.LastPromptTrace(); system != "" || model != "" || session.LastUserPrompt() != "" {
		t.Fatal("reserve reset left prompt trace in the active context")
	}
	view, history := session.SnapshotPrivateContext(50)
	if view.RunningSummary != "" || len(view.RecentStructuredMessages) != 0 || len(history) != 0 {
		t.Fatalf("active private context was not cleared: %+v, history=%+v", view, history)
	}
	if len(view.SummaryGroups) != 1 || len(view.SummaryGroups[0].StructuredMsgs) != 2 {
		t.Fatalf("private compact source batch was not preserved: %+v", view.SummaryGroups)
	}
	if view.SummaryGroups[0].Summary != "" {
		t.Fatalf("compressed private summary was retained as active context: %q", view.SummaryGroups[0].Summary)
	}
	if got := view.SummaryGroups[0].StructuredMsgs; got[0].Content != "私聊原文一" || got[1].Content != "私聊原文二" {
		t.Fatalf("private compact source content changed: %+v", got)
	}
	if len(replies) != 1 || replies[0] != "当前会话上下文已重置，最近一次 compact 原文已保留。" {
		t.Fatalf("unexpected replies: %v", replies)
	}

	session.AddMessage(core.ChatMessage{Role: core.RoleUser, Content: "新话题"})
	next, nextHistory := session.SnapshotPrivateContext(50)
	if next.RunningSummary != "" || len(nextHistory) != 1 || nextHistory[0].Content != "新话题" ||
		len(next.RecentStructuredMessages) != 1 || next.RecentStructuredMessages[0].Content != "新话题" {
		t.Fatalf("preserved private summary leaked into active context: %+v, history=%+v", next, nextHistory)
	}
	if len(next.SummaryGroups) != 1 || len(next.SummaryGroups[0].StructuredMsgs) != 2 {
		t.Fatalf("preserved private compact should remain inspectable until replaced: %+v", next.SummaryGroups)
	}
	nextSnapshot, err := session.SnapshotPrivateCompact()
	if err != nil || len(nextSnapshot.Messages) != 1 || nextSnapshot.Messages[0].Content != "新话题" {
		t.Fatalf("next compact must only snapshot the new context: snapshot=%+v err=%v", nextSnapshot.Messages, err)
	}
	if !session.CommitPrivateCompact(nextSnapshot, "新摘要") {
		t.Fatal("new private compact commit failed")
	}
	replaced, _ := session.SnapshotPrivateContext(50)
	if replaced.RunningSummary != "新摘要" || len(replaced.SummaryGroups) != 1 ||
		len(replaced.SummaryGroups[0].StructuredMsgs) != 1 || replaced.SummaryGroups[0].StructuredMsgs[0].Content != "新话题" {
		t.Fatalf("next compact did not replace the retained batch: %+v", replaced)
	}

	if err := exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdReset}); err != nil {
		t.Fatalf("ordinary reset failed: %v", err)
	}
	cleared, _ := session.SnapshotPrivateContext(50)
	if cleared.RunningSummary != "" || len(cleared.SummaryGroups) != 0 || len(cleared.RecentStructuredMessages) != 0 {
		t.Fatalf("ordinary reset did not clear compact metadata: %+v", cleared)
	}
}

func TestExecutor_ResetDoesNotClaimSuccessWhenSessionRecoveryFails(t *testing.T) {
	db, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.SQL.Exec(`INSERT INTO instances(id,name,created_at) VALUES ('synthetic','Test','now')`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	checkpoints := sessionstate.New(db, "synthetic", dir, nil)
	originalMgr := llm.NewSessionManager()
	if err := originalMgr.EnablePersistence(checkpoints); err != nil {
		t.Fatalf("EnablePersistence failed: %v", err)
	}
	const sessionID = "private:fixture-recovery-failure"
	session := originalMgr.GetOrCreate(sessionID)
	session.AddMessage(core.ChatMessage{Role: core.RoleUser, Content: "preserved until recovery succeeds"})
	if err := originalMgr.Checkpoints.Flush(context.Background()); err != nil {
		t.Fatalf("flush checkpoint: %v", err)
	}
	path := filepath.Join(dir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(sessionID))))
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read local checkpoint: %v", err)
	}
	sessionMgr := llm.NewSessionManager()
	if err := sessionMgr.EnablePersistence(sessionstate.New(db, "synthetic", dir, nil)); err != nil {
		t.Fatalf("EnablePersistence after restart failed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	summaryStore, err := groupsummary.NewStore(filepath.Join(t.TempDir(), "summaries.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := summaryStore.Upsert(sessionID, "must survive failed reset", 0); err != nil {
		t.Fatal(err)
	}
	engine := &llm.Engine{SessionManager: sessionMgr, GroupSummaryStore: summaryStore, ModelName: "synthetic-model"}
	exec := NewExecutor(engine)
	var replies []string
	cmdCtx := CommandContext{
		SessionID: sessionID, Owner: "private:fixture", CallerUserID: "synthetic-admin",
		Reply: func(ctx context.Context, text string, intermediate bool) error {
			replies = append(replies, text)
			return nil
		},
	}
	if err := exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdReset, ReserveCompact: true}); err != nil {
		t.Fatalf("Execute reset returned error: %v", err)
	}
	if len(replies) != 1 || !strings.Contains(replies[0], "会话恢复失败，重置未完成") ||
		strings.Contains(replies[0], "已重置") || strings.Contains(replies[0], "原文已保留") {
		t.Fatalf("failed recovery reset produced misleading reply: %v", replies)
	}
	if _, ok, err := summaryStore.Get(sessionID); err != nil || !ok {
		t.Fatalf("failed reset deleted persisted summary: ok=%v err=%v", ok, err)
	}

	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	restored := sessionMgr.GetOrCreate(sessionID)
	if err := restored.RecoveryError(); err != nil {
		t.Fatalf("recovery did not retry after repair: %v", err)
	}
	history := restored.Snapshot()
	if len(history) != 1 || history[0].Content != "preserved until recovery succeeds" {
		t.Fatalf("failed reset changed recoverable history: %+v", history)
	}
}

func TestExecutor_BanAndUnban(t *testing.T) {
	tmpDir := t.TempDir()
	secCtrl := security.NewController(tmpDir)

	scope := newTestScope(t, map[string]string{
		AdminQQIDsEnv: "admin-1,admin-2",
	})

	engine := &llm.Engine{
		Scope:          scope,
		Security:       secCtrl,
		SessionManager: llm.NewSessionManager(),
		ModelName:      "mock-model",
	}

	exec := NewExecutor(engine)
	var replies []string
	replyFunc := func(ctx context.Context, text string, isIntermediate bool) error {
		replies = append(replies, text)
		return nil
	}

	cmdCtx := CommandContext{
		SessionID:    "test:group:1001",
		Owner:        "group:1001",
		IsGroup:      true,
		CallerUserID: "admin-1",
		Reply:        replyFunc,
	}

	// 1. Cannot ban caller themselves
	replies = nil
	_ = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdBan, Args: []string{"admin-1"}})
	if len(replies) == 0 || replies[0] != "无法封禁当前调用者账号。" {
		t.Errorf("expected cannot ban caller reply, got: %v", replies)
	}

	// 2. Cannot ban other admin
	replies = nil
	_ = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdBan, Args: []string{"admin-2"}})
	if len(replies) == 0 || replies[0] != "无法封禁管理员账号。" {
		t.Errorf("expected cannot ban admin reply, got: %v", replies)
	}

	// 3. Ban normal user
	replies = nil
	targetUser := "user-99"
	err := exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdBan, Args: []string{targetUser}})
	if err != nil {
		t.Fatalf("ban failed: %v", err)
	}
	if len(replies) == 0 || replies[0] != "已成功封禁用户 user-99。" {
		t.Errorf("expected success ban reply, got: %v", replies)
	}

	// Check user is locked in security controller
	p, err := security.NewPrincipal("qq", targetUser)
	if err != nil {
		t.Fatalf("NewPrincipal failed: %v", err)
	}
	if err := secCtrl.CheckAccess(p); err != security.ErrLocked {
		t.Errorf("expected user to be locked with ErrLocked, got: %v", err)
	}

	// 4. Unban normal user
	replies = nil
	err = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdUnban, Args: []string{targetUser}})
	if err != nil {
		t.Fatalf("unban failed: %v", err)
	}
	if len(replies) == 0 || replies[0] != "已成功解封用户 user-99。" {
		t.Errorf("expected success unban reply, got: %v", replies)
	}

	// Check user is unlocked in security controller
	if err := secCtrl.CheckAccess(p); err != nil {
		t.Errorf("expected user to be unlocked, got: %v", err)
	}

	// 5. Self-protection cannot be bypassed via mentions (@admin-1 or [@admin-1])
	replies = nil
	_ = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdBan, Args: []string{"@admin-1"}})
	if len(replies) == 0 || replies[0] != "无法封禁当前调用者账号。" {
		t.Errorf("expected cannot ban caller with @ prefix, got: %v", replies)
	}
	replies = nil
	_ = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdBan, Args: []string{"[@admin-1]"}})
	if len(replies) == 0 || replies[0] != "无法封禁当前调用者账号。" {
		t.Errorf("expected cannot ban caller with [@...] token, got: %v", replies)
	}

	// 6. Admin protection cannot be bypassed via mentions (@admin-2 or [@admin-2])
	replies = nil
	_ = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdBan, Args: []string{"@admin-2"}})
	if len(replies) == 0 || replies[0] != "无法封禁管理员账号。" {
		t.Errorf("expected cannot ban admin with @ prefix, got: %v", replies)
	}
	replies = nil
	_ = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdBan, Args: []string{"[@admin-2]"}})
	if len(replies) == 0 || replies[0] != "无法封禁管理员账号。" {
		t.Errorf("expected cannot ban admin with [@...] token, got: %v", replies)
	}

	// 7. Ban normal user via mention (@user-99)
	replies = nil
	err = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdBan, Args: []string{"@user-99"}})
	if err != nil {
		t.Fatalf("ban with @ failed: %v", err)
	}
	if len(replies) == 0 || replies[0] != "已成功封禁用户 user-99。" {
		t.Errorf("expected success ban reply with clean ID, got: %v", replies)
	}
	if err := secCtrl.CheckAccess(p); err != security.ErrLocked {
		t.Errorf("expected real principal user-99 to be locked, got: %v", err)
	}

	// Verify no pseudo-principals exist in AccessStore
	lockedList, err := secCtrl.Access.ListLocked()
	if err != nil {
		t.Fatalf("ListLocked failed: %v", err)
	}
	for _, rec := range lockedList {
		if strings.Contains(rec.Principal.UserID, "@") || strings.Contains(rec.Principal.UserID, "[") {
			t.Errorf("found dirty pseudo-principal in AccessStore: %+v", rec.Principal)
		}
	}

	// 8. Unban normal user via bracket mention ([@user-99])
	replies = nil
	err = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdUnban, Args: []string{"[@user-99]"}})
	if err != nil {
		t.Fatalf("unban with [@...] failed: %v", err)
	}
	if len(replies) == 0 || replies[0] != "已成功解封用户 user-99。" {
		t.Errorf("expected success unban reply with clean ID, got: %v", replies)
	}
	if err := secCtrl.CheckAccess(p); err != nil {
		t.Errorf("expected user-99 to be unlocked, got: %v", err)
	}

	// 9. Wildcard and nickname targets fail closed without modifying AccessStore
	invalidTargets := []string{"@all", "[@all]", "[@全体成员]", "[@测试昵称]"}
	for _, invalid := range invalidTargets {
		err = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdBan, Args: []string{invalid}})
		if err == nil {
			t.Errorf("expected error for invalid target %q, got nil", invalid)
		}
	}
	lockedAfter, _ := secCtrl.Access.ListLocked()
	if len(lockedAfter) != 0 {
		t.Errorf("expected no locked records after invalid attempts, got %d", len(lockedAfter))
	}
}

func TestExecutor_Compact_Group(t *testing.T) {
	tmpDir := t.TempDir()
	summaryStore, err := groupsummary.NewStore(filepath.Join(tmpDir, "summaries.json"))
	if err != nil {
		t.Fatalf("failed to open summary store: %v", err)
	}

	mockProvider := &mockLLM{response: "新的群聊总结"}
	compactor := llm.NewGroupCompactor(mockProvider, summaryStore, "mock-model", 10, 30*time.Second)
	t.Cleanup(compactor.Close)

	sessionMgr := llm.NewSessionManager()
	engine := &llm.Engine{
		SessionManager:    sessionMgr,
		GroupCompactor:    compactor,
		GroupSummaryStore: summaryStore,
		ModelName:         "mock-model",
		Provider:          mockProvider,
	}

	exec := NewExecutor(engine)

	// 1. Group with nothing to compact
	sessionID := "test:group:1001"
	var replies []string
	var mu sync.Mutex
	replyFunc := func(ctx context.Context, text string, isIntermediate bool) error {
		mu.Lock()
		defer mu.Unlock()
		replies = append(replies, text)
		return nil
	}

	cmdCtx := CommandContext{
		SessionID:    sessionID,
		Owner:        "group:1001",
		IsGroup:      true,
		CallerUserID: "admin-1",
		RouteScope:   modelservice.Scope{Platform: "test", GroupID: "1001"},
		Reply:        replyFunc,
	}

	_ = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdCompact})
	if len(replies) == 0 || replies[0] != "当前会话没有需要压缩的内容。" {
		t.Errorf("expected nothing to compact, got: %v", replies)
	}

	// 2. Group with messages to compact
	session := sessionMgr.GetOrCreate(sessionID)
	session.AppendGroupCompactMessage(llm.GroupCompactMessage{
		Role:    "user",
		Sender:  "user-1",
		Content: "群聊消息内容",
	}, 10)

	replies = nil
	err = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdCompact})
	if err != nil {
		t.Fatalf("compact failed: %v", err)
	}
	mu.Lock()
	if len(replies) == 0 || replies[0] != "已开始群聊上下文压缩总结..." {
		t.Errorf("expected start receipt, got: %v", replies)
	}
	mu.Unlock()

	// Wait for background completion
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		count := len(replies)
		mu.Unlock()
		if count >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(replies) < 2 || replies[1] != "群聊上下文压缩总结完成。" {
		t.Errorf("expected completion receipt, got: %v", replies)
	}
}

func TestExecutor_Compact_Private(t *testing.T) {
	mockProvider := &mockLLM{response: "私聊总结"}
	sessionMgr := llm.NewSessionManager()

	engine := &llm.Engine{
		SessionManager: sessionMgr,
		ModelName:      "mock-model",
		Provider:       mockProvider,
	}

	exec := NewExecutor(engine)
	sessionID := "test:private:2001"

	var replies []string
	var mu sync.Mutex
	replyFunc := func(ctx context.Context, text string, isIntermediate bool) error {
		mu.Lock()
		defer mu.Unlock()
		replies = append(replies, text)
		return nil
	}

	cmdCtx := CommandContext{
		SessionID:    sessionID,
		Owner:        "private:2001",
		IsGroup:      false,
		CallerUserID: "admin-1",
		RouteScope:   modelservice.Scope{Platform: "test"},
		Reply:        replyFunc,
	}

	// 1. Nothing to compact
	_ = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdCompact})
	if len(replies) == 0 || replies[0] != "当前会话没有需要压缩的内容。" {
		t.Errorf("expected nothing to compact for private, got: %v", replies)
	}

	// 2. Add private messages and compact
	session := sessionMgr.GetOrCreate(sessionID)
	session.AddMessage(core.ChatMessage{Role: core.RoleUser, Content: "私聊问题1"})
	session.AddMessage(core.ChatMessage{Role: core.RoleAssistant, Content: "私聊回答1"})
	session.AddMessage(core.ChatMessage{Role: core.RoleUser, Content: "私聊问题2"})
	session.AddMessage(core.ChatMessage{Role: core.RoleAssistant, Content: "私聊回答2"})

	replies = nil
	err := exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdCompact})
	if err != nil {
		t.Fatalf("compact failed: %v", err)
	}
	mu.Lock()
	if len(replies) == 0 || replies[0] != "已开始私聊上下文压缩总结..." {
		t.Errorf("expected start receipt, got: %v", replies)
	}
	mu.Unlock()

	// Wait for background private compact to complete
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		count := len(replies)
		mu.Unlock()
		if count >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(replies) < 2 || replies[1] != "私聊上下文压缩总结完成。" {
		t.Errorf("expected completion receipt, got: %v", replies)
	}
}

func TestExecutor_BanAndUnban_NonQQPlatform(t *testing.T) {
	tmpDir := t.TempDir()
	secCtrl := security.NewController(tmpDir)

	scope := newTestScope(t, map[string]string{
		AdminQQIDsEnv: "admin-1",
	})

	engine := &llm.Engine{
		Scope:          scope,
		Security:       secCtrl,
		SessionManager: llm.NewSessionManager(),
		ModelName:      "mock-model",
	}

	exec := NewExecutor(engine)
	var replies []string
	replyFunc := func(ctx context.Context, text string, isIntermediate bool) error {
		replies = append(replies, text)
		return nil
	}

	cmdCtx := CommandContext{
		SessionID:    "telegram:group:1001",
		Owner:        "group:1001",
		IsGroup:      true,
		CallerUserID: "admin-1",
		RouteScope:   modelservice.Scope{Platform: "telegram", GroupID: "1001"},
		Reply:        replyFunc,
	}

	targetUser := "tg-user-99"
	err := exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdBan, Args: []string{targetUser}})
	if err != nil {
		t.Fatalf("ban failed: %v", err)
	}
	if len(replies) == 0 || replies[0] != "已成功封禁用户 tg-user-99。" {
		t.Fatalf("unexpected ban reply: %v", replies)
	}

	// Verify telegram principal is locked
	pTG, err := security.NewPrincipal("telegram", targetUser)
	if err != nil {
		t.Fatalf("NewPrincipal failed: %v", err)
	}
	if err := secCtrl.CheckAccess(pTG); err != security.ErrLocked {
		t.Errorf("expected telegram principal to be locked, got %v", err)
	}

	// Verify qq principal is NOT locked (verifying finding 4: platform not hardcoded to qq)
	pQQ, _ := security.NewPrincipal("qq", targetUser)
	if err := secCtrl.CheckAccess(pQQ); err != nil {
		t.Errorf("expected qq principal not to be locked, got %v", err)
	}

	// Unban
	replies = nil
	err = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdUnban, Args: []string{targetUser}})
	if err != nil {
		t.Fatalf("unban failed: %v", err)
	}
	if len(replies) == 0 || replies[0] != "已成功解封用户 tg-user-99。" {
		t.Fatalf("unexpected unban reply: %v", replies)
	}
	if err := secCtrl.CheckAccess(pTG); err != nil {
		t.Errorf("expected telegram principal to be unlocked, got %v", err)
	}
}

func TestExecutor_Reset_GroupSummaryStoreDeleteError(t *testing.T) {
	tmpDir := t.TempDir()
	summaryStore, err := groupsummary.NewStore(filepath.Join(tmpDir, "summaries.json"))
	if err != nil {
		t.Fatalf("failed to open summary store: %v", err)
	}

	sessionMgr := llm.NewSessionManager()
	sessionID := "test:group:2001"
	session := sessionMgr.GetOrCreate(sessionID)
	session.AddMessage(core.ChatMessage{Role: core.RoleUser, Content: "test message"})
	session.SetGroupRunningSummary("active summary")
	_, _ = summaryStore.Upsert(sessionID, "persisted summary", 0)

	// Inject failure into store deletion
	simulatedErr := errors.New("simulated disk deletion failure")
	summaryStore.SetSaveHook(func(records map[string]groupsummary.Record) error {
		return simulatedErr
	})

	engine := &llm.Engine{
		SessionManager:    sessionMgr,
		GroupSummaryStore: summaryStore,
		ModelName:         "mock-model",
	}

	exec := NewExecutor(engine)
	var replies []string
	replyFunc := func(ctx context.Context, text string, isIntermediate bool) error {
		replies = append(replies, text)
		return nil
	}

	cmdCtx := CommandContext{
		SessionID:    sessionID,
		Owner:        "group:2001",
		IsGroup:      true,
		CallerUserID: "admin-1",
		RouteScope:   modelservice.Scope{Platform: "test", GroupID: "2001"},
		Reply:        replyFunc,
	}

	if err := exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdReset}); err != nil {
		t.Fatalf("Execute reset returned error: %v", err)
	}

	// 1. Reply must notify about persistent deletion failure
	if len(replies) == 0 {
		t.Fatalf("expected reply, got none")
	}
	if !strings.HasPrefix(replies[0], "[FrostAgent 错误] 持久化总结清理失败：当前会话已重置 (Ref_ID: ") || strings.Contains(replies[0], "simulated disk deletion failure") {
		t.Errorf("expected reply to report disk deletion failure, got: %q", replies[0])
	}

	// 2. In-memory session was still successfully cleared
	if len(session.Snapshot()) != 0 {
		t.Errorf("expected memory history to be cleared, got %d messages", len(session.Snapshot()))
	}
	if session.GroupRunningSummary() != "" {
		t.Errorf("expected memory summary to be cleared, got %q", session.GroupRunningSummary())
	}
}

func TestExecutor_Compact_Private_WorkloadRouting(t *testing.T) {
	mockCompactorProvider := &mockLLM{response: "独立压缩器私聊总结"}
	compactor := llm.NewGroupCompactor(mockCompactorProvider, nil, "compact-custom-model", 10, 30*time.Second)

	sessionMgr := llm.NewSessionManager()
	sessionID := "test:private:3001"
	session := sessionMgr.GetOrCreate(sessionID)
	session.AddMessage(core.ChatMessage{Role: core.RoleUser, Content: "私聊问题"})
	session.AddMessage(core.ChatMessage{Role: core.RoleAssistant, Content: "私聊回答"})

	// Engine with NIL Provider (dialogue provider disabled/unavailable)
	engine := &llm.Engine{
		SessionManager: sessionMgr,
		GroupCompactor: compactor,
		Provider:       nil,
		ModelName:      "",
	}

	exec := NewExecutor(engine)
	var replies []string
	var mu sync.Mutex
	replyFunc := func(ctx context.Context, text string, isIntermediate bool) error {
		mu.Lock()
		defer mu.Unlock()
		replies = append(replies, text)
		return nil
	}

	cmdCtx := CommandContext{
		SessionID:    sessionID,
		Owner:        "private:3001",
		IsGroup:      false,
		CallerUserID: "admin-1",
		RouteScope:   modelservice.Scope{Platform: "test"},
		Reply:        replyFunc,
	}

	err := exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdCompact})
	if err != nil {
		t.Fatalf("compact failed: %v", err)
	}

	// Wait for background completion
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		count := len(replies)
		mu.Unlock()
		if count >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(replies) < 2 || replies[1] != "私聊上下文压缩总结完成。" {
		t.Errorf("expected completion receipt via independent compactor, got: %v", replies)
	}
}

func TestExecutor_ReceiptOrderingGate(t *testing.T) {
	mockProvider := &mockLLM{response: "即刻完成总结"}
	summaryStore, _ := groupsummary.NewStore(filepath.Join(t.TempDir(), "summaries.json"))
	compactor := llm.NewGroupCompactor(mockProvider, summaryStore, "mock-model", 10, 30*time.Second)
	t.Cleanup(compactor.Close)

	sessionMgr := llm.NewSessionManager()
	sessionID := "test:group:4001"
	session := sessionMgr.GetOrCreate(sessionID)
	session.AppendGroupCompactMessage(llm.GroupCompactMessage{
		Role:    "user",
		Sender:  "user-1",
		Content: "测试群消息",
	}, 10)

	engine := &llm.Engine{
		SessionManager:    sessionMgr,
		GroupCompactor:    compactor,
		GroupSummaryStore: summaryStore,
		ModelName:         "mock-model",
		Provider:          mockProvider,
	}

	exec := NewExecutor(engine)

	var receiptOrder []string
	var mu sync.Mutex

	replyFunc := func(ctx context.Context, text string, isIntermediate bool) error {
		if isIntermediate {
			// Simulate slow transmission of start receipt
			time.Sleep(80 * time.Millisecond)
		}
		mu.Lock()
		receiptOrder = append(receiptOrder, text)
		mu.Unlock()
		return nil
	}

	cmdCtx := CommandContext{
		SessionID:    sessionID,
		Owner:        "group:4001",
		IsGroup:      true,
		CallerUserID: "admin-1",
		RouteScope:   modelservice.Scope{Platform: "test", GroupID: "4001"},
		Reply:        replyFunc,
	}

	err := exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdCompact})
	if err != nil {
		t.Fatalf("compact failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		count := len(receiptOrder)
		mu.Unlock()
		if count >= 2 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(receiptOrder) < 2 {
		t.Fatalf("expected 2 receipts, got: %v", receiptOrder)
	}
	if receiptOrder[0] != "已开始群聊上下文压缩总结..." {
		t.Errorf("first receipt MUST be start receipt, got: %q", receiptOrder[0])
	}
	if receiptOrder[1] != "群聊上下文压缩总结完成。" {
		t.Errorf("second receipt MUST be completion receipt, got: %q", receiptOrder[1])
	}
}

func TestExecutor_LockedAdminRejected(t *testing.T) {
	tmpDir := t.TempDir()
	secCtrl := security.NewController(tmpDir)

	scope := newTestScope(t, map[string]string{
		AdminQQIDsEnv: "admin-1",
	})

	engine := &llm.Engine{
		Scope:          scope,
		Security:       secCtrl,
		SessionManager: llm.NewSessionManager(),
		ModelName:      "mock-model",
	}

	exec := NewExecutor(engine)

	// Lock the admin caller
	adminPrincipal, err := security.NewPrincipal("qq", "admin-1")
	if err != nil {
		t.Fatalf("NewPrincipal failed: %v", err)
	}
	if err := secCtrl.Lock(adminPrincipal, "admin locked"); err != nil {
		t.Fatalf("Lock failed: %v", err)
	}

	var replies []string
	replyFunc := func(ctx context.Context, text string, isIntermediate bool) error {
		replies = append(replies, text)
		return nil
	}

	cmdCtx := CommandContext{
		SessionID:    "test:group:1001",
		Owner:        "group:1001",
		IsGroup:      true,
		CallerUserID: "admin-1",
		RouteScope:   modelservice.Scope{Platform: "qq"},
		Reply:        replyFunc,
	}

	// 1. Locked admin tries /reset
	err = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdReset})
	if !errors.Is(err, security.ErrLocked) {
		t.Fatalf("expected ErrLocked, got: %v", err)
	}
	if len(replies) == 0 || !strings.HasPrefix(replies[0], "[FrostAgent 错误] "+security.RejectGatewayMsg+" (Ref_ID: ") {
		t.Errorf("expected RejectGatewayMsg, got: %v", replies)
	}

	// 2. Locked admin tries /unban admin-1
	replies = nil
	err = exec.Execute(context.Background(), cmdCtx, ParsedCommand{Type: CmdUnban, Args: []string{"admin-1"}})
	if !errors.Is(err, security.ErrLocked) {
		t.Fatalf("expected ErrLocked on unban attempt, got: %v", err)
	}
	if len(replies) == 0 || !strings.HasPrefix(replies[0], "[FrostAgent 错误] "+security.RejectGatewayMsg+" (Ref_ID: ") {
		t.Errorf("expected RejectGatewayMsg on unban, got: %v", replies)
	}

	// Verify admin is still locked
	if err := secCtrl.CheckAccess(adminPrincipal); !errors.Is(err, security.ErrLocked) {
		t.Fatalf("expected admin to remain locked, got err=%v", err)
	}
}
