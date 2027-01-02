//go:build plugins

// Package modelts adapts the controlled TypeScript fixture to the business
// model service. It has no access to the official model catalog.
package modelts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
)

type session struct {
	ext          *pluginpoc.Extension
	capabilities *Capabilities
	config       configSnapshot
	usage        *tokenusage.Store
	log          *logs.Store
}

func (h *Capabilities) Provide(run *pluginlife.Run, ext *pluginpoc.Extension, usage *tokenusage.Store, log *logs.Store) error {
	if ext == nil || !h.Owns(ext.Identity()) {
		return pluginpoc.ErrDenied
	}
	return modelservice.Provide(run, func(ctx context.Context) (modelservice.Session, error) {
		s := &session{ext: ext, capabilities: h, config: h.snapshot(), usage: usage, log: log}
		var snapshot struct {
			Revision int64 `json:"revision"`
		}
		if err := s.call(ctx, "snapshot", nil, nil, &snapshot); err != nil {
			return nil, err
		}
		if snapshot.Revision != s.config.Revision {
			return nil, modelservice.ErrFailed
		}
		return s, nil
	})
}

func (s *session) CatalogRevision() int64 { return s.config.Revision }

func (s *session) record(module string, usage *core.Usage) {
	if err := s.usage.Record(module, usage); err != nil && s.log != nil {
		s.log.Error(logs.SYSTEM, "Token 用量保存失败，统计可能不完整: "+err.Error())
	}
}

type wireResolveRequest struct {
	Workload string `json:"workload"`
	Platform string `json:"platform,omitempty"`
	GroupID  string `json:"group_id,omitempty"`
}

type wireTarget struct {
	Mode                 string   `json:"mode"`
	ModelID              string   `json:"model_id"`
	ModelDisplayName     string   `json:"model_display_name"`
	UpstreamModel        string   `json:"upstream_model"`
	MaxInputTokens       int      `json:"max_input_tokens"`
	Capabilities         []string `json:"capabilities"`
	InlineMedia          bool     `json:"inline_media"`
	Streaming            bool     `json:"streaming"`
	EmbeddingFingerprint string   `json:"embedding_fingerprint"`
}

func (s *session) Resolve(ctx context.Context, workload modelservice.Workload, scope modelservice.Scope) (modelservice.Target, error) {
	var wire wireTarget
	normalized := scope.Normalized()
	input := wireResolveRequest{Workload: string(workload), Platform: normalized.Platform, GroupID: normalized.GroupID}
	if err := s.call(ctx, "resolve", input, nil, &wire); err != nil {
		return modelservice.Target{}, err
	}
	mode := modelservice.BindingMode(wire.Mode)
	switch mode {
	case modelservice.BindingDisabled:
		return modelservice.Target{Mode: mode}, modelservice.ErrDisabled
	case modelservice.BindingModel, modelservice.BindingFollowDialogue:
	default:
		return modelservice.Target{}, modelservice.ErrFailed
	}
	if wire.ModelID == "" || wire.UpstreamModel == "" {
		return modelservice.Target{Mode: mode}, modelservice.ErrFailed
	}
	return modelservice.Target{
		Mode:                 mode,
		ModelID:              wire.ModelID,
		ModelDisplayName:     wire.ModelDisplayName,
		UpstreamModel:        wire.UpstreamModel,
		MaxInputTokens:       wire.MaxInputTokens,
		Capabilities:         slices.Clone(wire.Capabilities),
		InlineMedia:          wire.InlineMedia,
		Streaming:            wire.Streaming,
		EmbeddingFingerprint: wire.EmbeddingFingerprint,
	}, nil
}

type wireChatRequest struct {
	Workload string           `json:"workload"`
	Request  core.ChatRequest `json:"request"`
}

type wireChatResponse struct {
	Message         wireMessage `json:"message"`
	Usage           *wireUsage  `json:"usage"`
	OutputTruncated bool        `json:"output_truncated"`
	Unusable        bool        `json:"unusable,omitempty"`
	ErrorStatus     int         `json:"error_status,omitempty"`
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls"`
	ToolCallID string         `json:"tool_call_id"`
}

type wireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireUsage struct {
	PromptTokens       int           `json:"prompt_tokens"`
	CompletionTokens   int           `json:"completion_tokens"`
	TotalTokens        int           `json:"total_tokens"`
	Reported           *wireReported `json:"reported,omitempty"`
	CachedPromptTokens *int          `json:"cached_prompt_tokens,omitempty"`
}

type wireReported struct {
	Prompt     bool `json:"prompt"`
	Completion bool `json:"completion"`
	Total      bool `json:"total"`
}

func (w *wireUsage) coreUsage() *core.Usage {
	if w == nil {
		return nil
	}
	out := &core.Usage{
		PromptTokens:       w.PromptTokens,
		CompletionTokens:   w.CompletionTokens,
		TotalTokens:        w.TotalTokens,
		CachedPromptTokens: w.CachedPromptTokens,
	}
	if w.Reported != nil {
		out.Reported = &core.UsageReported{Prompt: w.Reported.Prompt, Completion: w.Reported.Completion, Total: w.Reported.Total}
	}
	return out
}

func (w wireChatResponse) coreResponse() (*core.ChatResponse, error) {
	if w.ErrorStatus != 0 {
		if w.ErrorStatus < 100 || w.ErrorStatus > 599 {
			return nil, modelservice.ErrFailed
		}
		return nil, modelservice.HTTPError{StatusCode: w.ErrorStatus}
	}
	if w.Unusable {
		return nil, modelservice.ErrFailed
	}
	content := w.Message.Content
	if content != nil {
		if _, ok := content.(string); !ok {
			return nil, modelservice.ErrFailed
		}
	}
	role := core.MessageRole(strings.ToLower(strings.TrimSpace(w.Message.Role)))
	if role == "" {
		role = core.RoleAssistant
	}
	if role != core.RoleAssistant && role != core.RoleTool && role != core.RoleUser && role != core.RoleSystem {
		return nil, modelservice.ErrFailed
	}
	calls := make([]core.ToolCall, 0, len(w.Message.ToolCalls))
	for _, wire := range w.Message.ToolCalls {
		callType := wire.Type
		if callType == "" {
			callType = "function"
		}
		calls = append(calls, core.ToolCall{
			ID: wire.ID, Type: callType,
			Function: core.ToolCallFunction{Name: wire.Function.Name, Arguments: wire.Function.Arguments},
		})
	}
	return &core.ChatResponse{
		Message: core.ChatMessage{
			Role: role, Content: content, ToolCalls: calls, ToolCallID: w.Message.ToolCallID,
		},
		Usage:           w.Usage.coreUsage(),
		OutputTruncated: w.OutputTruncated,
	}, nil
}

// Keep prior providers' private continuation data and local bookkeeping out
// of guest requests. The selected provider owns its own upstream model.
func guestRequest(req core.ChatRequest) core.ChatRequest {
	req.Model, req.TraceID, req.UsageModule = "", "", ""
	req.Messages = slices.Clone(req.Messages)
	for i := range req.Messages {
		req.Messages[i].ProviderState = nil
	}
	return req
}

func (s *session) Chat(ctx context.Context, workload modelservice.Workload, req core.ChatRequest, timeout time.Duration, emit func(context.Context, string) error) (*core.ChatResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	module, err := modelservice.UsageModule(workload, req.UsageModule)
	if err != nil {
		return nil, err
	}
	target, checked := modelservice.ResolvedChatTarget(ctx)
	if !checked {
		target, err = s.Resolve(ctx, workload, modelservice.Scope(req.Route))
		if err != nil {
			return nil, err
		}
	}
	if workload == modelservice.WorkloadMemoryExtract || workload == modelservice.WorkloadReflection {
		req, err = modelservice.LimitMemoryChat(req, target.MaxInputTokens)
		if err != nil {
			return nil, err
		}
	}
	input := wireChatRequest{Workload: string(workload), Request: guestRequest(req)}
	operation := "chat"
	if emit != nil {
		if !target.Streaming {
			return nil, modelservice.ErrNoStream
		}
		operation = "stream"
	}
	var wire wireChatResponse
	if err := s.call(ctx, operation, input, emit, &wire); err != nil {
		return nil, err
	}
	// A decoded 2xx response may have consumed tokens even when it cannot
	// be delivered. As with the native observer, record once before validation.
	if wire.ErrorStatus == 0 {
		s.record(module, wire.Usage.coreUsage())
	}
	return wire.coreResponse()
}

type wireEmbeddingRequest struct {
	Input    []string `json:"input"`
	Platform string   `json:"platform,omitempty"`
	GroupID  string   `json:"group_id,omitempty"`
}

type wireEmbeddingResponse struct {
	Unusable    bool        `json:"unusable,omitempty"`
	Vectors     [][]float32 `json:"vectors"`
	Usage       *wireUsage  `json:"usage"`
	ErrorStatus int         `json:"error_status,omitempty"`
}

func (s *session) Embed(ctx context.Context, req core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	scope := modelservice.Scope{Platform: req.Route.Platform, GroupID: req.Route.GroupID}
	if _, err := s.Resolve(ctx, modelservice.WorkloadEmbedding, scope); err != nil {
		return nil, err
	}
	normalized := scope.Normalized()
	input := wireEmbeddingRequest{
		Input: slices.Clone(req.Input), Platform: normalized.Platform, GroupID: normalized.GroupID,
	}
	var wire wireEmbeddingResponse
	if err := s.call(ctx, "embed", input, nil, &wire); err != nil {
		return nil, err
	}
	if wire.ErrorStatus != 0 {
		if wire.ErrorStatus < 100 || wire.ErrorStatus > 599 {
			return nil, modelservice.ErrFailed
		}
		return nil, modelservice.HTTPError{StatusCode: wire.ErrorStatus}
	}
	usage := wire.Usage.coreUsage()
	s.record(string(modelservice.WorkloadEmbedding), usage)
	if wire.Unusable || len(wire.Vectors) == 0 || len(wire.Vectors) != len(req.Input) {
		return nil, modelservice.ErrFailed
	}
	// A nonzero JS number may still underflow in the float32 index.
	for _, vector := range wire.Vectors {
		if len(vector) != len(wire.Vectors[0]) || !slices.ContainsFunc(vector, func(x float32) bool { return x != 0 }) {
			return nil, modelservice.ErrFailed
		}
	}
	return &core.EmbeddingResponse{Vectors: wire.Vectors, Usage: usage}, nil
}

func (s *session) call(ctx context.Context, operation string, input any, emit func(context.Context, string) error, output any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// Embedding and metadata calls may arrive without a transport deadline.
	// Match the native provider default; never replace an earlier caller limit.
	if _, ok := ctx.Deadline(); !ok || operation == "embed" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 120*time.Second)
		defer cancel()
	}
	call, release, err := s.capabilities.begin(ctx, pluginpoc.CapabilityIdentity(s.ext.Identity()), s.config, emit)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return modelservice.ErrFailed
	}
	defer release()
	frame := struct {
		Token string `json:"token"`
		Input any    `json:"input"`
	}{call.token, input}
	value, err := s.ext.CallService(ctx, modelservice.Name, operation, frame)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	// The pinned guest performs one HTTP exchange synchronously. A failed
	// transport can only return a generic bridge error to guest code.
	if call.failure != nil && (err == nil || errors.Is(err, pluginpoc.ErrRuntime)) {
		return call.failure
	}
	if err != nil {
		return modelservice.ErrFailed
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return modelservice.ErrFailed
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(output); err != nil || decoder.More() {
		return modelservice.ErrFailed
	}
	return nil
}
