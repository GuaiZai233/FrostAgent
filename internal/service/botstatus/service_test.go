package botstatus

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	v1 "github.com/GuaiZai233/FrostAgent/gen/proto/frostagent/v1"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/groupsummary"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter/modeltest"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"

	"connectrpc.com/connect"
)

func TestGetOverviewUsesEffectiveInstanceAndControlPlaneSettings(t *testing.T) {
	tests := []struct {
		name               string
		instanceEnv        string
		wantBotName        string
		effectiveWSAddress string
	}{
		{
			name:               "configured",
			instanceEnv:        "BOT_NAME=Instance Fox\n",
			wantBotName:        "Instance Fox",
			effectiveWSAddress: ":4321",
		},
		{
			name:        "fallbacks",
			wantBotName: "助手",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			instancePath := filepath.Join(dir, "instance.env")
			globalPath := filepath.Join(dir, "global.env")
			if err := os.WriteFile(instancePath, []byte(tt.instanceEnv), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(globalPath, nil, 0600); err != nil {
				t.Fatal(err)
			}
			instanceConfig, err := instanceconfig.Open(instancePath, false)
			if err != nil {
				t.Fatal(err)
			}
			globalConfig, err := instanceconfig.Open(globalPath, true)
			if err != nil {
				t.Fatal(err)
			}
			scope := runtimescope.New(instanceConfig, globalConfig, nil)
			t.Cleanup(scope.Cancel)
			service := New(&llm.Engine{Scope: scope}, "test", tt.effectiveWSAddress)

			response, err := service.GetOverview(
				context.Background(),
				connect.NewRequest(&v1.GetOverviewRequest{}),
			)
			if err != nil {
				t.Fatal(err)
			}
			if response.Msg.GetBotName() != tt.wantBotName {
				t.Fatalf("bot name = %q, want %q", response.Msg.GetBotName(), tt.wantBotName)
			}
			wantWSAddress := tt.effectiveWSAddress
			if wantWSAddress == "" {
				wantWSAddress = "127.0.0.1:11023"
			}
			if response.Msg.GetWsListenAddr() != wantWSAddress {
				t.Fatalf("WS address = %q, want %q", response.Msg.GetWsListenAddr(), wantWSAddress)
			}
		})
	}
}

func displayNameTestCatalog(cfg *modelrouter.Configuration) {
	cfg.Endpoints = []modelrouter.Endpoint{
		{ID: "fixture", DisplayName: "Fixture Endpoint", BaseURL: "https://example.com/v1", Enabled: true},
		{ID: "backup", DisplayName: "Backup Endpoint", BaseURL: "https://backup.example/v1", Enabled: true},
	}
	cfg.Models = []modelrouter.Model{
		{ID: "known", DisplayName: "Fixture Chat", EndpointID: "fixture", UpstreamModel: "fixture-chat[1m]", Enabled: true},
		{ID: "shared-a", DisplayName: "Primary", EndpointID: "fixture", UpstreamModel: "fixture-shared", Enabled: true},
		{ID: "shared-b", DisplayName: "Backup", EndpointID: "backup", UpstreamModel: "fixture-shared", Enabled: true},
		{ID: "retired", DisplayName: "Retired Model", EndpointID: "backup", UpstreamModel: "fixture-retired"},
	}
}

func newDisplayNameTestRouter(t *testing.T) *modelrouter.Manager {
	t.Helper()
	router := modelrouter.New(filepath.Join(t.TempDir(), "router.json"))
	cfg := router.Draft()
	displayNameTestCatalog(&cfg)
	cfg.GlobalBindings[modelrouter.WorkloadDialogue] = modelrouter.Binding{Mode: modelrouter.BindingModel, ModelID: "shared-a"}
	cfg.GroupOverrides = []modelrouter.GroupOverride{{
		Platform: "qq", GroupID: "fixture-group",
		Bindings: map[modelrouter.Workload]modelrouter.Binding{modelrouter.WorkloadDialogue: {Mode: modelrouter.BindingModel, ModelID: "shared-b"}},
	}}
	if err := router.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Publish(); err != nil {
		t.Fatal(err)
	}
	return router
}

func catalogService(t *testing.T, engine *llm.Engine, router *modelrouter.Manager) *Service {
	t.Helper()
	client, admin := modeltest.Bind(t, router)
	engine.Models = client
	return New(engine, "test", "").WithCatalog(func(ctx context.Context) func(string) string {
		names, _ := router.PublishedModelDisplayNames(ctx)
		return names.Resolve
	}, admin)
}

func TestGetOverviewReportsUpstreamAndDisplayNames(t *testing.T) {
	service := catalogService(t, &llm.Engine{}, newDisplayNameTestRouter(t))
	response, err := service.GetOverview(context.Background(), connect.NewRequest(&v1.GetOverviewRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if response.Msg.CurrentModel != "fixture-shared" || response.Msg.CurrentModelDisplayName != "Primary" {
		t.Fatalf("overview model = %q / %q", response.Msg.CurrentModel, response.Msg.CurrentModelDisplayName)
	}
}

func TestGetSessionContextReportsUpstreamAndDisplayNames(t *testing.T) {
	const sessionID = "private:fixture-user"
	sessions := llm.NewSessionManager()
	session := sessions.GetOrCreate(sessionID)
	service := catalogService(t, &llm.Engine{SessionManager: sessions}, newDisplayNameTestRouter(t))
	for upstream, display := range map[string]string{
		"fixture-chat[1m]": "Fixture Chat",
		"fixture-shared":   "fixture-shared",
		"fixture-unknown":  "fixture-unknown",
		"":                 "",
	} {
		session.SetLastPromptTrace("fixture prompt", upstream)
		response, err := service.GetSessionContext(context.Background(), connect.NewRequest(&v1.GetSessionContextRequest{SessionId: sessionID}))
		if err != nil {
			t.Fatal(err)
		}
		if response.Msg.Model != upstream || response.Msg.ModelDisplayName != display {
			t.Errorf("session model = %q / %q, want %q / %q", response.Msg.Model, response.Msg.ModelDisplayName, upstream, display)
		}
	}
}

func TestGetSessionContextPreservesPromptAndMockRedaction(t *testing.T) {
	const sessionID = "private:fixture-user"
	const upstream = "fixture-chat[1m]"
	ctx := context.Background()
	sessions := llm.NewSessionManager()
	session := sessions.GetOrCreate(sessionID)
	session.SetLastPromptTrace("fixture system prompt", upstream)
	session.SetLastActualRequest(session.Epoch(), upstream, core.ChatRequest{Messages: []core.ChatMessage{
		{Role: core.RoleUser, Content: "fixture request"},
	}})
	service := catalogService(t, &llm.Engine{SessionManager: sessions}, newDisplayNameTestRouter(t))
	includePrompt := false
	response, err := service.GetSessionContext(ctx, connect.NewRequest(&v1.GetSessionContextRequest{SessionId: sessionID, IncludePrompt: &includePrompt}))
	if err != nil {
		t.Fatal(err)
	}
	if response.Msg.PromptText != "" || response.Msg.SystemPrompt != "" || response.Msg.ActualRequestJson != "" {
		t.Fatal("prompt redaction did not suppress diagnostic fields")
	}
	if response.Msg.Model != upstream || response.Msg.ModelDisplayName != "Fixture Chat" {
		t.Fatal("prompt redaction removed model metadata")
	}

	session.MarkMock()
	response, err = service.GetSessionContext(ctx, connect.NewRequest(&v1.GetSessionContextRequest{SessionId: sessionID}))
	if err != nil {
		t.Fatal(err)
	}
	if response.Msg.Model != "" || response.Msg.ModelDisplayName != "" || response.Msg.SystemPrompt != "" || response.Msg.ActualRequestJson != "" {
		t.Fatal("inspector exposed mock metadata or prompt fields")
	}
}

func TestDerivePlatform(t *testing.T) {
	tests := []struct {
		sessionID string
		want      string
	}{
		{"fixture:group:123", "fixture"},
		{"onebot:group:123", "onebot"},
		{"qq:group:123", "onebot"},
		{"QQ:group:123", "onebot"},
		{"telegram:group:999", "telegram"},
		{"group:12345", "onebot"},
		{"GROUP:12345", "onebot"},
		{"private:12345", "onebot"},
		{"discord_group_123", "discord"},
		{"telegram_123", "telegram"},
		{"some_random_id", "unknown"},
		{"invalid", "unknown"},
	}

	for _, tt := range tests {
		got := derivePlatform(tt.sessionID)
		if got != tt.want {
			t.Errorf("derivePlatform(%q) = %q, want %q", tt.sessionID, got, tt.want)
		}
	}
}

func TestIsGroupSession(t *testing.T) {
	tests := []struct {
		sessionID string
		want      bool
	}{
		{"group:12345", true},
		{"GROUP:12345", true},
		{"qq:group:100001", true},
		{"QQ:GROUP:100001", true},
		{"fixture:group:12345", true},
		{"Fixture:Group:12345", true},
		{"onebot:group:12345", true},
		{"private:12345", false},
		{"PRIVATE:12345", false},
		{"fixture:private:12345", false},
		{"onebot:private:12345", false},
		{"qq:private:12345", false},
		{"some_random_id", false},
		{"", false},
	}

	for _, tt := range tests {
		got := isGroupSession(tt.sessionID)
		if got != tt.want {
			t.Errorf("isGroupSession(%q) = %v, want %v", tt.sessionID, got, tt.want)
		}
	}
}

func TestGetSessionsAndGroupSummary(t *testing.T) {
	tempDir := t.TempDir()
	storePath := filepath.Join(tempDir, "group_summaries.json")
	store, err := groupsummary.NewStore(storePath)
	if err != nil {
		t.Fatalf("failed to create group summary store: %v", err)
	}

	sessionManager := llm.NewSessionManager()
	sessionManager.SetGroupSummaryStore(store)

	engine := &llm.Engine{
		SessionManager:    sessionManager,
		GroupSummaryStore: store,
		StartedAt:         time.Now(),
		ModelName:         "test-model",
	}

	svc := New(engine, "test-v1", "")

	// 1. Add active session in sessionManager
	activeSession := sessionManager.GetOrCreate("qq:group:100001")
	activeSession.SetGroupName("王源粉丝群")
	activeSession.AppendGroupCompactMessage("User (123): hello", 20)

	// 2. Add durable group summary and cached group name
	sessionManager.SetGroupName("fixture:group:999999", "Fixture测试群")
	if _, err := store.Upsert("fixture:group:999999", "persisted summary for fixture", 0); err != nil {
		t.Fatalf("failed to upsert summary: %v", err)
	}

	// 3. Call GetSessions
	resp, err := svc.GetSessions(context.Background(), connect.NewRequest(&v1.GetSessionsRequest{}))
	if err != nil {
		t.Fatalf("GetSessions failed: %v", err)
	}

	if len(resp.Msg.Sessions) != 2 {
		t.Fatalf("expected 2 sessions, got %d", len(resp.Msg.Sessions))
	}

	sessionMap := make(map[string]*v1.SessionInfo)
	for _, s := range resp.Msg.Sessions {
		sessionMap[s.SessionId] = s
	}

	// Verify qq group session
	qqSession, ok := sessionMap["qq:group:100001"]
	if !ok {
		t.Fatalf("missing qq session")
	}
	if qqSession.Platform != "onebot" {
		t.Errorf("expected platform 'onebot', got %q", qqSession.Platform)
	}
	if qqSession.GroupName != "王源粉丝群" {
		t.Errorf("expected group name '王源粉丝群', got %q", qqSession.GroupName)
	}

	// Verify fixture persisted group session
	fixtureSession, ok := sessionMap["fixture:group:999999"]
	if !ok {
		t.Fatalf("missing fixture session")
	}
	if fixtureSession.Platform != "fixture" {
		t.Errorf("expected platform 'fixture', got %q", fixtureSession.Platform)
	}
	if fixtureSession.GroupName != "Fixture测试群" {
		t.Errorf("expected group name 'Fixture测试群', got %q", fixtureSession.GroupName)
	}
	if fixtureSession.GroupSummary != "persisted summary for fixture" {
		t.Errorf("expected group summary 'persisted summary for fixture', got %q", fixtureSession.GroupSummary)
	}

	// 4. Delete group summary
	delResp, err := svc.DeleteGroupSummary(context.Background(), connect.NewRequest(&v1.DeleteGroupSummaryRequest{
		SessionId: "fixture:group:999999",
	}))
	if err != nil {
		t.Fatalf("DeleteGroupSummary failed: %v", err)
	}
	if !delResp.Msg.Success {
		t.Errorf("DeleteGroupSummary returned success=false, error: %s", delResp.Msg.Error)
	}

	// Verify it was deleted from store
	_, exists, _ := store.Get("fixture:group:999999")
	if exists {
		t.Errorf("expected summary for fixture:group:999999 to be deleted")
	}
}

func TestGetSessionContext(t *testing.T) {
	tempDir := t.TempDir()
	storePath := filepath.Join(tempDir, "group_summaries.json")
	store, err := groupsummary.NewStore(storePath)
	if err != nil {
		t.Fatalf("failed to create group summary store: %v", err)
	}

	sessionManager := llm.NewSessionManager()
	sessionManager.SetGroupSummaryStore(store)

	engine := &llm.Engine{
		SessionManager:    sessionManager,
		GroupSummaryStore: store,
		StartedAt:         time.Now(),
		ModelName:         "test-model",
	}

	svc := New(engine, "test-v1", "")

	sessionID := "aiohttp:group:100001"
	sess := sessionManager.GetOrCreate(sessionID)
	sess.AppendGroupCompactMessage(llm.GroupCompactMessage{
		Role:      "user",
		Sender:    "User1",
		SenderID:  "101",
		Content:   "早上好",
		MessageID: "msg_1",
		Time:      "09:30",
	}, 20)
	sess.AppendGroupCompactMessage(llm.GroupCompactMessage{
		Role:      "user",
		Sender:    "User2",
		SenderID:  "102",
		Content:   "今天天气真好",
		MessageID: "msg_2",
		Time:      "09:31",
	}, 20)

	snap, ok := sess.SnapshotGroupCompact(2)
	if !ok {
		t.Fatalf("expected SnapshotGroupCompact to succeed")
	}
	sess.CommitGroupCompact(snap, "群友互道早安并讨论天气很好")
	sess.AppendGroupCompactMessage(llm.GroupCompactMessage{
		Role:      "user",
		Sender:    "User3",
		SenderID:  "103",
		Content:   "中午去吃什么？",
		MessageID: "msg_3",
		Time:      "09:35",
	}, 20)

	resp, err := svc.GetSessionContext(context.Background(), connect.NewRequest(&v1.GetSessionContextRequest{
		SessionId:   sessionID,
		RecentLimit: 20,
	}))
	if err != nil {
		t.Fatalf("GetSessionContext failed: %v", err)
	}

	if resp.Msg.SessionId != sessionID {
		t.Errorf("expected session_id %s, got %s", sessionID, resp.Msg.SessionId)
	}
	if resp.Msg.RunningSummary != "群友互道早安并讨论天气很好" {
		t.Errorf("expected running_summary %q, got %q", "群友互道早安并讨论天气很好", resp.Msg.RunningSummary)
	}
	if len(resp.Msg.SummaryGroups) != 1 {
		t.Fatalf("expected 1 summary group, got %d", len(resp.Msg.SummaryGroups))
	}
	if resp.Msg.SummaryGroups[0].StartMessageId != "msg_1" || resp.Msg.SummaryGroups[0].EndMessageId != "msg_2" {
		t.Errorf("unexpected summary group range: %v -> %v", resp.Msg.SummaryGroups[0].StartMessageId, resp.Msg.SummaryGroups[0].EndMessageId)
	}
	if len(resp.Msg.SummaryGroups[0].StructuredMessages) != 2 {
		t.Fatalf("expected 2 structured summary messages, got %d", len(resp.Msg.SummaryGroups[0].StructuredMessages))
	}
	firstStructured := resp.Msg.SummaryGroups[0].StructuredMessages[0]
	if firstStructured.SenderId != "101" || firstStructured.MessageId != "msg_1" || firstStructured.Time != "09:30" {
		t.Errorf("unexpected structured summary metadata: %+v", firstStructured)
	}
	if len(resp.Msg.RecentMessages) != 1 {
		t.Fatalf("expected 1 recent message, got %d", len(resp.Msg.RecentMessages))
	}
	if len(resp.Msg.RecentStructuredMessages) != 1 {
		t.Fatalf("expected 1 recent structured message, got %d", len(resp.Msg.RecentStructuredMessages))
	}
	recentStructured := resp.Msg.RecentStructuredMessages[0]
	if recentStructured.SenderId != "103" || recentStructured.MessageId != "msg_3" || recentStructured.Time != "09:35" {
		t.Errorf("unexpected recent structured metadata: %+v", recentStructured)
	}

	// Before LLM invocation, system_prompt and model should be empty (never fabricated)
	if resp.Msg.SystemPrompt != "" {
		t.Errorf("expected empty system_prompt before request, got %q", resp.Msg.SystemPrompt)
	}
	if resp.Msg.Model != "" {
		t.Errorf("expected empty model before request, got %q", resp.Msg.Model)
	}

	// Simulate dynamic prompt assembly and LLM request trace
	expectedSysPrompt := "You are FrostAgent\nCurrent Time: 2026-08-23 10:00:00\nDialogue few-shots..."
	sess.SetLastPromptTrace(expectedSysPrompt, "gpt-4o-mini")

	respAfter, err := svc.GetSessionContext(context.Background(), connect.NewRequest(&v1.GetSessionContextRequest{
		SessionId: sessionID,
	}))
	if err != nil {
		t.Fatalf("GetSessionContext after trace failed: %v", err)
	}
	if respAfter.Msg.SystemPrompt != expectedSysPrompt {
		t.Errorf("expected system_prompt %q, got %q", expectedSysPrompt, respAfter.Msg.SystemPrompt)
	}
	if respAfter.Msg.Model != "gpt-4o-mini" {
		t.Errorf("expected model 'gpt-4o-mini', got %q", respAfter.Msg.Model)
	}
}
