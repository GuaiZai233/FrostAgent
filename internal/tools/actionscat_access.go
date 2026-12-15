package tools

import (
	"context"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/actionscat"
	"github.com/GuaiZai233/FrostAgent/internal/admincmd"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

// A bound instance takes precedence over any scope on the caller. Only the
// legacy switches of an unbound router fall back to the request's scope.
func actionsCatCapabilityEnabled(ctx context.Context, scopes []*runtimescope.Scope, name string) bool {
	scope := runtimescope.First(scopes)
	if scope == nil {
		scope = runtimescope.FromContext(ctx)
	}
	return llm.ToolEnabledForScope(scope, name)
}

func actionsCatMockSession(ctx context.Context) bool {
	run, ok := llm.RunContextFromContext(ctx)
	return ok && run.Mock
}

// The same gate runs for direct management calls and for routed actions,
// before checking configuration or parsing potentially sensitive arguments.
func actionsCatManagementDenied(ctx context.Context, scopes []*runtimescope.Scope, action, operation string) string {
	run, ok := llm.RunContextFromContext(ctx)
	if !ok {
		return "无法获取调用者会话上下文，拒绝执行管理操作"
	}
	if run.Mock {
		return "模拟会话模式下禁用 ActionsCat " + operation
	}
	if !admincmd.IsAdmin(run.ActorUserID, scopes...) {
		return "权限不足: actionscat action=" + action + " 仅允许管理员 (ADMIN_QQ_IDS) 执行"
	}
	return ""
}

// scheduleDeliveryContext derives routing exclusively from the trusted caller.
func scheduleDeliveryContext(ctx context.Context) *actionscat.DeliveryContext {
	run, _ := llm.RunContextFromContext(ctx)
	platform, userID := strings.TrimSpace(run.ActorPlatform), strings.TrimSpace(run.ActorUserID)
	if platform == "" || userID == "" {
		return nil
	}
	groupID := strings.TrimSpace(run.RouteScope.GroupID)
	messageType, targetID := "private", userID
	if groupID != "" {
		messageType, targetID = "group", groupID
	}
	return &actionscat.DeliveryContext{
		Platform: platform, AdapterID: run.AdapterID, MessageType: messageType, TargetID: targetID,
		SessionID: run.SessionID, UserID: userID, GroupID: groupID,
	}
}
