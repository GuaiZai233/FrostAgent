package core

import "encoding/json"

// ──────────────────────────────────────────────
//  LLM Chat Types — single source of truth
// ──────────────────────────────────────────────

// ChatRequest represents a request to an LLM.
// 调用 LLM 时传入的所有参数,对应 OpenAI Chat Completions API 的请求体。
type ChatRequest struct {
	Model      string
	Messages   []ChatMessage
	Tools      []Tool
	ToolChoice string // "auto", "none", or a specific tool name
	MaxTokens  int
	// BoundedOutput opts into an explicit upstream output limit and a
	// truncated response with usage when the provider reaches that limit.
	// Callers must not execute tool calls from truncated responses.
	BoundedOutput bool
	Temperature   float64
	Route         RouteContext
	TraceID       string
	// UsageModule is local accounting metadata and is never sent upstream.
	UsageModule string
	// RetryPreHeaderTimeout enables transport retries for foreground dialogue.
	RetryPreHeaderTimeout bool `json:"-"`
}

type EmbeddingRequest struct {
	Model string
	Input []string
	Route RouteContext
}

type EmbeddingResponse struct {
	Vectors [][]float32
	Usage   *Usage
}

// RouteContext carries non-wire routing metadata. Providers must never encode
// it into an OpenAI request body.
type RouteContext struct {
	Platform string
	GroupID  string
}

// ChatResponse represents a response from an LLM.
type ChatResponse struct {
	Message ChatMessage
	Usage   *Usage
	// OutputTruncated reports that the provider stopped at the output token
	// limit, so the message may be incomplete.
	OutputTruncated bool
}

// ChatStreamEvent represents a single streaming event.
type ChatStreamEvent struct {
	Content string
	Done    bool
	Error   error
}

// ChatMessage represents a single message in the conversation.
type ChatMessage struct {
	// SyntheticToolCall marks an adapter-created call pairing a runtime event
	// with tool output. Never infer it from model-generated IDs or arguments.
	SyntheticToolCall bool `json:"-"`
	// SystemTrigger marks a transient system message that initiates generation.
	SystemTrigger bool `json:"-"`
	Role          MessageRole
	Content       any // string | []ContentPart
	ToolCalls     []ToolCall
	ToolCallID    string
	ProviderState *ProviderState `json:"provider_state,omitempty"`
}

// ProviderState preserves opaque reasoning/signature items for tool continuations.
// It is replayed only to the same endpoint, protocol and model with unmodified content.
type ProviderState struct {
	Format      string          `json:"format"`
	Model       string          `json:"model"`
	Content     json.RawMessage `json:"content"`
	Fingerprint string          `json:"fingerprint"`
}

// ContentPart represents a piece of multimodal content (text/image/audio/video).
type ContentPart struct {
	Type       string      `json:"type"`
	Text       string      `json:"text,omitempty"`
	ImageURL   *ImageURL   `json:"image_url,omitempty"`
	InputAudio *InputAudio `json:"input_audio,omitempty"`
	VideoURL   *VideoURL   `json:"video_url,omitempty"`
}

// ImageURL represents a URL or Base64 image source.
type ImageURL struct {
	URL string `json:"url"`
}

// InputAudio is inline audio in the OpenAI Chat Completions shape: raw
// standard Base64 without a data URL prefix, plus a short format name such as
// "mp3" or "wav".
type InputAudio struct {
	Data   string `json:"data"`
	Format string `json:"format"`
}

// VideoURL carries a video as a Base64 data URL ("data:video/mp4;base64,...").
type VideoURL struct {
	URL string `json:"url"`
}

// ToolCall represents an LLM's request to call a tool.
type ToolCall struct {
	ID       string
	Type     string // "function"
	Function ToolCallFunction
}

// ToolCallFunction holds the function details of a tool call.
type ToolCallFunction struct {
	Name      string
	Arguments string // JSON-encoded arguments
}

// Tool is the metadata structure passed to LLM as function definition.
type Tool struct {
	Name        string
	Description string
	Parameters  map[string]any
}

// Usage tracks token usage.
type Usage struct {
	PromptTokens     int // 输入消耗
	CompletionTokens int // 输出消耗
	TotalTokens      int
	// Reported preserves field presence, including an explicitly reported zero.
	// Nil keeps manually constructed Usage values compatible with older callers.
	Reported           *UsageReported
	CachedPromptTokens *int
}

type UsageReported struct {
	Prompt     bool
	Completion bool
	Total      bool
}
