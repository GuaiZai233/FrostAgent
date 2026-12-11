package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestScheduledTaskToolUsesTrustedCurrentConversation(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const instance = "synthetic-timer-instance"
	if _, err := db.SQL.Exec(`INSERT INTO instances(id,name,created_at) VALUES (?, ?, 'now')`, instance, instance); err != nil {
		t.Fatal(err)
	}
	config, err := instanceconfig.OpenDatabase(db, instance, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Update("ADMIN_QQ_IDS", "1234", false); err != nil {
		t.Fatal(err)
	}
	scope := runtimescope.New(config, nil, nil)
	defer scope.Cancel()
	service := scheduledtasks.New(db, instance, nil, nil, nil, nil)
	tool := ScheduleTaskTool(service, scope)
	trusted := llm.RunContext{ActorUserID: "1234", ActorPlatform: "qq", AdapterID: "onebot", SessionID: "group:4321", IncomingUserMessage: true, RouteScope: modelrouter.Scope{Platform: "qq", GroupID: "4321"}}
	const input = `{"name":"fixture","kind":"agent","cron":"0 9 * * *","timezone":"Asia/Shanghai","content":"fixture message","enabled":false,"target_id":"7777"}`
	for _, mutate := range []func(*llm.RunContext){
		func(run *llm.RunContext) { run.ActorUserID = "7777" },
		func(run *llm.RunContext) { run.Mock = true },
		func(run *llm.RunContext) { run.Proactive = true },
		func(run *llm.RunContext) { run.IncomingUserMessage = false }, // Detached admin completion.
		func(run *llm.RunContext) { run.ActorPlatform = "system" },
	} {
		run := trusted
		mutate(&run)
		denied := llm.WithRunContext(ctx, run)
		if out, err := tool.ExecuteContext(denied, input); tool.IsEnabledForContext(denied) || err != nil || !strings.Contains(out, "只能由 QQ 管理员") {
			t.Fatalf("tool access not denied: %q %v", out, err)
		}
	}
	trustedCtx := llm.WithRunContext(ctx, trusted)
	if out, err := tool.ExecuteContext(trustedCtx, input); !tool.IsEnabledForContext(trustedCtx) || err != nil || !strings.Contains(out, "已保存未启用") {
		t.Fatalf("trusted creation: %q %v", out, err)
	}
	tasks, err := service.List(ctx)
	if err != nil || len(tasks) != 1 || tasks[0].TargetID != "4321" || tasks[0].MessageType != "group" || tasks[0].Enabled {
		t.Fatalf("expected one paused task bound to the current group: %+v %v", tasks, err)
	}
}
