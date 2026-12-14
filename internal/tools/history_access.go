package tools

import (
	"context"

	"github.com/GuaiZai233/FrostAgent/internal/chathistory"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/toolhistory"
)

// Bind archive access to a trusted run before exposing query operations. The
// tools cannot choose a scope, fetch a raw tool record or write to the stores.
type historySource func() (*chathistory.Recorder, *toolhistory.Store)

// NativeHistoryTools borrows the same archives as the generation's recorder.
func NativeHistoryTools(chat *chathistory.Recorder, calls *toolhistory.Store) (Tool, Tool) {
	source := historySource(func() (*chathistory.Recorder, *toolhistory.Store) { return chat, calls })
	return chatHistoryTool(source.openChat), toolHistoryTool(source.openCalls)
}

// Direct constructors also support engines populated after tool creation.
func engineHistory(engine *llm.Engine) historySource {
	return func() (*chathistory.Recorder, *toolhistory.Store) { return engine.ChatHistory, engine.ToolHistory }
}

func NewChatHistoryTool(engine *llm.Engine) Tool {
	return chatHistoryTool(engineHistory(engine).openChat)
}

func NewToolHistoryTool(engine *llm.Engine) Tool {
	return toolHistoryTool(engineHistory(engine).openCalls)
}

const chatAccessDenied = "当前会话没有聊天档案访问权限"

func (source historySource) openChat(ctx context.Context) (chatReader, string) {
	run, ok := llm.RunContextFromContext(ctx)
	if !ok || run.ActorUserID == "" || run.ActorPlatform == "" || run.Mock {
		return chatReader{}, chatAccessDenied
	}
	chat, calls := source()
	if chat == nil {
		return chatReader{}, "聊天档案暂不可用"
	}
	scope := chathistory.Scope{Platform: run.ActorPlatform, MessageType: "private", TargetID: run.ActorUserID}
	if run.RouteScope.GroupID != "" {
		if memory.CanonicalPlatform(run.RouteScope.Platform) != memory.CanonicalPlatform(run.ActorPlatform) {
			// No reader is granted. Search reports this after parsing its input.
			return chatReader{}, ""
		}
		scope.MessageType, scope.TargetID = "group", run.RouteScope.GroupID
	}
	reader := chatReader{search: func(ctx context.Context, q chathistory.Query) ([]chathistory.Record, error) {
		return chat.Store.Search(ctx, scope, q)
	}}
	if calls != nil {
		reader.references = func(ctx context.Context, messageID string) ([]string, error) {
			return calls.References(ctx, scope, messageID)
		}
	}
	return reader, ""
}

func (source historySource) openCalls(ctx context.Context) (readModelRecord, string) {
	run, ok := llm.RunContextFromContext(ctx)
	scope, allowed := llm.ToolHistoryScope(run)
	if !ok || !allowed {
		return nil, "当前会话没有工具历史访问权限"
	}
	_, calls := source()
	if calls == nil {
		return nil, "工具历史暂不可用"
	}
	return func(ctx context.Context, ref string) (toolhistory.Record, error) {
		record, err := calls.Read(ctx, scope, ref)
		if err != nil {
			return toolhistory.Record{}, err
		}
		return calls.ModelRecord(ctx, record), nil
	}, ""
}
