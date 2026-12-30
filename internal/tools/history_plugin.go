package tools

import (
	"context"

	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// HistoryPlugin owns retrieval only. The recorders and their existing storage
// remain available independently of the tool generation.
func HistoryPlugin(version string, host *NativeToolHost, recorder *chathistory.Recorder, store *toolhistory.Store) (pluginlife.Definition, []llm.ToolExecutor) {
	def := pluginlife.Definition{ID: "history-tools", Source: pluginlife.Native, Version: version}
	if host == nil {
		return def, nil // offline owner discovery
	}
	chat, calls := nativeHistoryTools(recorder, store)
	var published nativeTools
	def.Activate = func(_ context.Context, r *pluginlife.Run) error {
		load := func() *pluginlife.Run { return r }
		return published.stage(host, r, historyBinding(host, chat, load), historyBinding(host, calls, load))
	}
	// The live registry already publishes and removes both model tools under
	// one lock. Only the permanent management entries need a visibility probe.
	view := func(tool Tool) Tool {
		t := historyBinding(host, tool, published.run)
		t.enabled = func() bool {
			r := published.run()
			return r != nil && r.Active()
		}
		t.disabledError = toolruntime.ErrUnavailable
		return t
	}
	return def, []llm.ToolExecutor{view(chat), view(calls)}
}

// Preserve the request's trusted actor and route while honoring retirement.
// A query which finishes after revocation must not return an archive result.
func historyBinding(host *NativeToolHost, tool Tool, load func() *pluginlife.Run) Tool {
	query := tool.executeContext
	name := tool.Name()
	tool.executeContext = func(ctx context.Context, args string) (string, error) {
		// A direct call through the console projection has no model snapshot.
		// Enforce the same switch and session restrictions at the reader too.
		r := load()
		run, _ := llm.RunContextFromContext(ctx)
		if r == nil || !host.allowed(ctx, name) || (run.TempChat != nil && run.TempChat.NoMemory) {
			return "", toolruntime.ErrUnavailable
		}
		leave, ok := r.Enter()
		if !ok {
			return "", toolruntime.ErrUnavailable
		}
		defer leave()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(r.Context(), cancel)
		defer stop()
		if err := ctx.Err(); err != nil {
			return "", err
		}
		result, err := query(ctx, args)
		if !host.allowed(ctx, name) || !r.Active() {
			return "", toolruntime.ErrUnavailable
		}
		if canceled := ctx.Err(); canceled != nil {
			return "", canceled
		}
		return result, err
	}
	return tool
}
