//go:build plugins

package instance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
)

// ModelExtensionAdapterConfig is the host-owned input for one controlled
// TypeScript model provider. It runs through the same Runtime lifecycle and
// public model service as the native provider. The Host only supplies the
// generic typed service binding; workload selection, endpoint and credentials
// stay inside the plugin and its authorized capabilities.
type ModelExtensionAdapterConfig struct {
	Runtime *Runtime
	Gate    *pluginpoc.CapabilityGate
	// Emits issues host-only stream tokens so a guest stream can deliver
	// synchronized incremental text without seeing consumer callbacks.
	Emits ModelEmitIssuer

	Identity            pluginpoc.ExtensionIdentity
	Version             string
	Source              pluginlife.Source
	Spec                pluginpoc.ExtensionSpec
	Script              pluginpoc.ControlledScript
	GrantedCapabilities []string
	OnStart             func(*pluginpoc.Extension)
}

// ModelEmitIssuer binds one host-generated stream token to the live plugin
// identity. The capability handler validates the caller scope before invoking
// the callback; stale generations and foreign identities are rejected.
type ModelEmitIssuer interface {
	IssueEmit(identity pluginpoc.CapabilityIdentity, emit func(context.Context, string) error) (token string, release func(), err error)
}

type modelExtensionState struct {
	runtime  *Runtime
	identity pluginpoc.ExtensionIdentity
}

func (s *modelExtensionState) validateHost(run *pluginlife.Run) error {
	if s == nil || s.runtime == nil || run == nil {
		return pluginpoc.ErrDenied
	}
	rt := s.runtime
	if rt.Engine == nil || rt.assembly == nil || rt.assembly.lifecycle == nil ||
		rt.Engine.InstanceID == "" || s.identity.Instance != rt.Engine.InstanceID ||
		s.identity.PluginID == "" || run.ID() != s.identity.PluginID {
		return pluginpoc.ErrDenied
	}
	if s.identity.Generation != 0 && s.identity.Generation != run.Generation {
		return pluginpoc.ErrDenied
	}
	if !rt.assembly.lifecycle.OwnsRun(run) {
		return pluginpoc.ErrDenied
	}
	return nil
}

var modelExtensionOperations = []string{"snapshot", "resolve", "chat", "stream", "embed"}

// NewControlledModelDefinition builds one pluginlife definition that provides
// the public model service from a pinned TypeScript fixture. The guest still
// declares all five operations; the Host binds the typed modelservice contract
// to that declaration instead of exposing a JSON-only approximation.
func NewControlledModelDefinition(cfg ModelExtensionAdapterConfig) (pluginlife.Definition, error) {
	if cfg.Runtime == nil || cfg.Runtime.Engine == nil || cfg.Runtime.Engine.InstanceID == "" ||
		cfg.Runtime.assembly == nil || cfg.Runtime.assembly.lifecycle == nil ||
		cfg.Gate == nil || cfg.Emits == nil || cfg.Identity.Instance != cfg.Runtime.Engine.InstanceID ||
		len(cfg.Spec.ProvidesServices) != 1 {
		return pluginlife.Definition{}, pluginpoc.ErrInvalid
	}
	service := cfg.Spec.ProvidesServices[0]
	if service.Name != modelservice.Name ||
		!slices.Equal(slices.Sorted(slices.Values(service.Operations)), slices.Sorted(slices.Values(modelExtensionOperations))) {
		return pluginlife.Definition{}, pluginpoc.ErrInvalid
	}
	state := &modelExtensionState{runtime: cfg.Runtime, identity: cfg.Identity}
	def, err := pluginpoc.NewExtensionDefinition(pluginpoc.ExtensionConfig{
		Identity:            cfg.Identity,
		Version:             cfg.Version,
		Source:              cfg.Source,
		Spec:                cfg.Spec,
		Script:              cfg.Script,
		Gate:                cfg.Gate,
		GrantedCapabilities: slices.Clone(cfg.GrantedCapabilities),
		OnStart:             cfg.OnStart,
		BindService: func(ctx context.Context, run *pluginlife.Run, ext *pluginpoc.Extension, provided pluginpoc.ExtensionServiceSpec) (bool, error) {
			if provided.Name != modelservice.Name {
				return false, nil
			}
			if err := modelservice.Provide(run, func(captureCtx context.Context) (modelservice.Session, error) {
				return newModelExtensionSession(captureCtx, ext, cfg.Emits)
			}); err != nil {
				return false, err
			}
			return true, nil
		},
	})
	if err != nil {
		return pluginlife.Definition{}, err
	}
	activate := def.Activate
	def.Activate = func(ctx context.Context, run *pluginlife.Run) error {
		if err := state.validateHost(run); err != nil {
			return err
		}
		return activate(ctx, run)
	}
	return def, nil
}

type modelExtensionSession struct {
	ext      *pluginpoc.Extension
	emits    ModelEmitIssuer
	revision int64
}

func newModelExtensionSession(ctx context.Context, ext *pluginpoc.Extension, emits ModelEmitIssuer) (modelservice.Session, error) {
	if ext == nil || emits == nil {
		return nil, pluginpoc.ErrDenied
	}
	var snapshot struct {
		Revision int64 `json:"revision"`
	}
	if err := callModelExtension(ctx, ext, "snapshot", nil, &snapshot); err != nil {
		return nil, err
	}
	if snapshot.Revision <= 0 {
		return nil, modelservice.ErrFailed
	}
	return &modelExtensionSession{ext: ext, emits: emits, revision: snapshot.Revision}, nil
}

func (s *modelExtensionSession) CatalogRevision() int64 { return s.revision }

type modelWireResolveRequest struct {
	Workload string `json:"workload"`
	Platform string `json:"platform,omitempty"`
	GroupID  string `json:"group_id,omitempty"`
}

type modelWireTarget struct {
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

func (s *modelExtensionSession) Resolve(ctx context.Context, workload modelservice.Workload, scope modelservice.Scope) (modelservice.Target, error) {
	var wire modelWireTarget
	normalized := scope.Normalized()
	input := modelWireResolveRequest{Workload: string(workload), Platform: normalized.Platform, GroupID: normalized.GroupID}
	if err := callModelExtension(ctx, s.ext, "resolve", input, &wire); err != nil {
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

type modelWireChatRequest struct {
	Workload  string           `json:"workload"`
	Request   core.ChatRequest `json:"request"`
	EmitToken string           `json:"emit_token,omitempty"`
}

type modelWireChatResponse struct {
	Message         modelWireMessage `json:"message"`
	Usage           *modelWireUsage  `json:"usage"`
	OutputTruncated bool             `json:"output_truncated"`
	ErrorStatus     int              `json:"error_status,omitempty"`
}

type modelWireMessage struct {
	Role       string              `json:"role"`
	Content    any                 `json:"content"`
	ToolCalls  []modelWireToolCall `json:"tool_calls"`
	ToolCallID string              `json:"tool_call_id"`
}

type modelWireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type modelWireUsage struct {
	PromptTokens       int                `json:"prompt_tokens"`
	CompletionTokens   int                `json:"completion_tokens"`
	TotalTokens        int                `json:"total_tokens"`
	Reported           *modelWireReported `json:"reported,omitempty"`
	CachedPromptTokens *int               `json:"cached_prompt_tokens,omitempty"`
}

type modelWireReported struct {
	Prompt     bool `json:"prompt"`
	Completion bool `json:"completion"`
	Total      bool `json:"total"`
}

func (w *modelWireUsage) coreUsage() *core.Usage {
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

func (w modelWireChatResponse) coreResponse() (*core.ChatResponse, error) {
	if w.ErrorStatus != 0 {
		if w.ErrorStatus < 100 || w.ErrorStatus > 599 {
			return nil, modelservice.ErrFailed
		}
		return nil, modelservice.HTTPError{StatusCode: w.ErrorStatus}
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

func extensionCapabilityIdentity(identity pluginpoc.ExtensionIdentity) pluginpoc.CapabilityIdentity {
	return pluginpoc.CapabilityIdentity{
		Instance: identity.Instance, PluginID: identity.PluginID,
		ArtifactID: identity.ArtifactID, ArtifactDigest: identity.ArtifactDigest,
		Generation: identity.Generation,
	}
}

func (s *modelExtensionSession) Chat(ctx context.Context, workload modelservice.Workload, req core.ChatRequest, timeout time.Duration, emit func(string) error) (*core.ChatResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	target, err := s.Resolve(ctx, workload, modelservice.Scope{Platform: req.Route.Platform, GroupID: req.Route.GroupID})
	if err != nil {
		return nil, err
	}
	input := modelWireChatRequest{Workload: string(workload), Request: req}
	operation := "chat"
	if emit != nil {
		if !target.Streaming {
			return nil, modelservice.ErrNoStream
		}
		identity := extensionCapabilityIdentity(s.ext.Identity())
		token, release, err := s.emits.IssueEmit(identity, func(_ context.Context, text string) error {
			return emit(text)
		})
		if err != nil {
			return nil, modelservice.ErrFailed
		}
		defer release()
		input.EmitToken = token
		operation = "stream"
	}
	var wire modelWireChatResponse
	if err := callModelExtension(ctx, s.ext, operation, input, &wire); err != nil {
		return nil, err
	}
	return wire.coreResponse()
}

type modelWireEmbeddingRequest struct {
	Input    []string `json:"input"`
	Platform string   `json:"platform,omitempty"`
	GroupID  string   `json:"group_id,omitempty"`
}

type modelWireEmbeddingResponse struct {
	Vectors     [][]float32     `json:"vectors"`
	Usage       *modelWireUsage `json:"usage"`
	ErrorStatus int             `json:"error_status,omitempty"`
}

func (s *modelExtensionSession) Embed(ctx context.Context, req core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	scope := modelservice.Scope{Platform: req.Route.Platform, GroupID: req.Route.GroupID}
	if _, err := s.Resolve(ctx, modelservice.WorkloadEmbedding, scope); err != nil {
		return nil, err
	}
	normalized := scope.Normalized()
	input := modelWireEmbeddingRequest{
		Input: slices.Clone(req.Input), Platform: normalized.Platform, GroupID: normalized.GroupID,
	}
	var wire modelWireEmbeddingResponse
	if err := callModelExtension(ctx, s.ext, "embed", input, &wire); err != nil {
		return nil, err
	}
	if wire.ErrorStatus != 0 {
		if wire.ErrorStatus < 100 || wire.ErrorStatus > 599 {
			return nil, modelservice.ErrFailed
		}
		return nil, modelservice.HTTPError{StatusCode: wire.ErrorStatus}
	}
	return &core.EmbeddingResponse{
		Vectors: wire.Vectors,
		Usage:   wire.Usage.coreUsage(),
	}, nil
}

func callModelExtension(ctx context.Context, ext *pluginpoc.Extension, operation string, input, output any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	value, err := ext.CallService(ctx, modelservice.Name, operation, input)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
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
