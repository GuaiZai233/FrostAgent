package instance

import (
	"context"

	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

// Recorders outlive individual readers and the agent that uses them.
type runtimeNativeTools struct {
	chat  *chathistory.Recorder
	calls *toolhistory.Store
}

func initRuntimeNativeTools(b *runtimeBuild) {
	scope := b.Scope
	b.nativeTools = &runtimeNativeTools{
		chat: chathistory.NewRecorder(chathistory.NewStore(b.db, b.instanceID), scope.Getenv,
			func(message string) { scope.Log().Warn(logs.SYSTEM, message) }),
		calls: toolhistory.NewStore(b.db, b.instanceID),
	}
}

func (r *Runtime) nativeToolHost() *tools.NativeToolHost {
	a, scope := r.assembly, r.Scope
	instance := scope.InstanceID()
	allow := a.allowNativeTool
	if r.Engine != nil {
		// Legacy dialogue and subagent snapshots already bind the request and
		// enforce their own turn policy. Preserve anonymous console discovery.
		allow = func(ctx context.Context, _ string) bool {
			current := runtimescope.FromContext(ctx)
			return current == nil || current == scope
		}
	}
	return &tools.NativeToolHost{InstanceID: instance, Scope: scope, Registry: a.tools, Allow: allow}
}

// Granting foreground access to ordinary extensions does not grant access to
// the archives or the configured balance query. The trusted request adapter
// must authorize this tool and the very same actor, route, turn and generation.
func (a *runtimeAssembly) allowNativeTool(ctx context.Context, name string) bool {
	turn, ok := a.foregroundTurn(ctx)
	if !ok || turn.request == nil || turn.request.native == nil || turn.platform == "" || runtimescope.FromContext(ctx) != a.scope {
		return false
	}
	run, ok := llm.ForegroundToolRun(ctx, turn.instance)
	return ok && run.SessionID == turn.session && run.Epoch == turn.epoch &&
		run.ActorPlatform == turn.platform && run.ActorUserID == turn.actor &&
		run.RouteScope.Platform == turn.routePlatform && run.RouteScope.GroupID == turn.group &&
		(run.Context == nil || run.Context.Err() == nil) && turn.request.native(name)
}
