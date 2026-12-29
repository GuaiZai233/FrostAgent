package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/state"
)

// OpenAI-compatible structures for API communication.
type chatRequest struct {
	Model     string        `json:"model"`
	Messages  []chatMessage `json:"messages"`
	Tools     []any         `json:"tools,omitempty"`
	MaxTokens int           `json:"max_tokens,omitempty"`
	// ToolChoice is sent only when the caller sets one.
	ToolChoice    any            `json:"tool_choice,omitempty"`
	Stream        bool           `json:"stream,omitempty"`
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
}

type chatMessage struct {
	Role             string     `json:"role"`
	Content          any        `json:"content"`
	ToolCalls        []toolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	ReasoningContent *string    `json:"reasoning_content,omitempty"`
}

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatChoice struct {
	Message      chatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

type chatError struct {
	Message string `json:"message"`
}

type chatResponse struct {
	Choices []chatChoice `json:"choices"`
	Usage   *apiUsage    `json:"usage,omitempty"`
	Error   *chatError   `json:"error,omitempty"`
}

// Client implements the core.LLMProvider interface for OpenAI-compatible APIs.
type Client struct {
	Logger       *logs.Store
	RequestURL   string
	EndpointID   string
	EmbeddingURL string
	BaseURL      string
	APIKey       string
	HTTPClient   *http.Client
	Stream       bool
	// EmitText receives visible text only, never reasoning or partial tools.
	// Returning an error stops reading and closes the upstream response.
	EmitText func(string) error
	// LegacyTokenLimit is kept for compatibility with callers that configure
	// the client directly; Chat Completions uses max_tokens for all routes.
	LegacyTokenLimit bool
	// ObserveUsage is called once for each decoded successful API response,
	// even if its content cannot be used by the caller.
	ObserveUsage func(*core.Usage)
}

// HTTPError preserves the upstream response body for administrator diagnostics.
type HTTPError struct {
	Status     string
	StatusCode int
	Body       string
}

func (e *HTTPError) HTTPStatus() int {
	if e == nil {
		return 0
	}
	return e.StatusCode
}

func (e *HTTPError) InputTooLong() bool { return e != nil && IsInputTooLong(e) }

func (e *HTTPError) Error() string {
	if e == nil {
		return ""
	}
	if e.Body != "" {
		return e.Body
	}
	return e.Status
}

const defaultHTTPTimeout = 120 * time.Second

const reasoningStateFormat = "openai_chat_completions"

const (
	staySilentFallbackToolName   = "stay_silent"
	staySilentFallbackToolCallID = "fallback_stay_silent"
)

func NewClient(baseURL, apiKey string) *Client {
	return NewClientWithTimeout(baseURL, apiKey, defaultHTTPTimeout)
}

// NewClientWithTimeout creates an isolated OpenAI-compatible client with a
// caller-specific total HTTP timeout. Long-running background jobs should use
// their own client instead of widening the foreground chat timeout.
func NewClientWithTimeout(baseURL, apiKey string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	return &Client{
		BaseURL: baseURL,
		APIKey:  apiKey,
		HTTPClient: &http.Client{
			Timeout: timeout,
		},
	}
}

// Chat sends a request to the LLM and returns the response message.
func (c *Client) Chat(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
	fullURL := c.RequestURL
	if fullURL == "" {
		var err error
		fullURL, err = url.JoinPath(c.BaseURL, "chat/completions")
		if err != nil {
			return nil, fmt.Errorf("failed to join url path: %w", err)
		}
	}
	origin := state.Origin{EndpointID: c.EndpointID, URL: fullURL}
	// Convert core request to OpenAI format
	openAIReq := chatRequest{
		Model: req.Model,
	}
	if c.Stream {
		openAIReq.Stream = true
		openAIReq.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	dashScopeAudio := c.Stream && isDashScopeOmni(fullURL, req.Model)
	if req.BoundedOutput && req.MaxTokens > 0 {
		openAIReq.MaxTokens = req.MaxTokens
	}
	if len(req.Tools) > 0 && req.ToolChoice != "" {
		if req.ToolChoice == "auto" || req.ToolChoice == "none" {
			openAIReq.ToolChoice = req.ToolChoice
		} else {
			openAIReq.ToolChoice = map[string]any{"type": "function", "function": map[string]any{"name": req.ToolChoice}}
		}
	}

	// Convert core.Tool to OpenAI function-call format
	for _, t := range req.Tools {
		openAIReq.Tools = append(openAIReq.Tools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Parameters,
			},
		})
	}

	for _, msg := range req.Messages {
		cm := chatMessage{
			Role:       string(msg.Role),
			Content:    msg.Content,
			ToolCallID: msg.ToolCallID,
		}
		if dashScopeAudio {
			cm.Content = dashScopeAudioContent(cm.Content)
		}
		if msg.Role == core.RoleAssistant {
			if state.Matches(msg, reasoningStateFormat, req.Model, origin) {
				if err := json.Unmarshal(msg.ProviderState.Content, &cm.ReasoningContent); err != nil {
					return nil, fmt.Errorf("decode Chat Completions reasoning state: %w", err)
				}
			}
			// Tool-enabled thinking APIs require this field on every assistant
			// turn, including synthetic, rewritten, and pre-upgrade history.
			// An empty wire-only placeholder never replays mismatched state.
			if cm.ReasoningContent == nil && len(req.Tools) > 0 {
				empty := ""
				cm.ReasoningContent = &empty
			}
		}
		for _, tc := range msg.ToolCalls {
			cm.ToolCalls = append(cm.ToolCalls, toolCall{
				ID:   tc.ID,
				Type: tc.Type,
				Function: struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				}{
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				},
			})
		}
		openAIReq.Messages = append(openAIReq.Messages, cm)
	}

	jsonData, err := json.Marshal(openAIReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	logReq := openAIReq
	if core.HasInlineMedia(req.Messages) {
		// Audio and video are request-local: log placeholders, never the bytes.
		redacted := core.WithoutInlineMedia(req.Messages)
		logReq.Messages = make([]chatMessage, len(openAIReq.Messages))
		copy(logReq.Messages, openAIReq.Messages)
		for i := range logReq.Messages {
			logReq.Messages[i].Content = redacted[i].Content
		}
	}
	logReq = compactHistoricalToolResultsForLogging(logReq)
	if logData, err := json.Marshal(logReq); err == nil {
		c.log().LLMRequest(string(logData), req.TraceID)
	} else {
		c.log().LLMRequest(string(jsonData), req.TraceID)
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", fullURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	if c.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	resp, err := c.HTTPClient.Do(httpReq)
	if err != nil {
		c.log().Error(logs.HTTP, fmt.Sprintf("HTTP request failed: %v", err), req.TraceID)
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		c.log().Error(logs.HTTP, fmt.Sprintf("API error (status %d): %s", resp.StatusCode, string(body)), req.TraceID)
		return nil, &HTTPError{Status: resp.Status, StatusCode: resp.StatusCode, Body: string(body)}
	}

	var openAIResp chatResponse
	if c.Stream {
		emit := c.EmitText
		var sinkErr error
		if emit != nil {
			emit = func(text string) error {
				sinkErr = c.EmitText(text)
				return sinkErr
			}
		}
		openAIResp, err = decodeChatStream(resp.Body, emit)
		if sinkErr != nil {
			// The sink belongs to the consumer. Never log arbitrary callback errors.
			return nil, sinkErr
		}
		if err != nil {
			c.log().Error(logs.LLM_RESPONSE, err.Error(), req.TraceID)
			return nil, err
		}
		if aggregated, err := json.Marshal(openAIResp); err == nil {
			c.log().LLMResponse(string(aggregated), req.TraceID)
		}
	} else {
		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			c.log().Error(logs.HTTP, fmt.Sprintf("failed to read response body: %v", err), req.TraceID)
			return nil, fmt.Errorf("failed to read response: %w", err)
		}
		if err := json.Unmarshal(respBody, &openAIResp); err != nil {
			c.log().LLMResponse(fmt.Sprintf("[malformed response body: len=%d]", len(respBody)), req.TraceID)
			return nil, fmt.Errorf("failed to decode response: %w", err)
		}
		c.log().LLMResponse(string(respBody), req.TraceID)
	}

	if openAIResp.Error != nil {
		c.log().Error(logs.LLM_RESPONSE, fmt.Sprintf("API returned error: %s", openAIResp.Error.Message), req.TraceID)
		return nil, fmt.Errorf("API returned error: %s", openAIResp.Error.Message)
	}

	if len(openAIResp.Choices) > 0 && openAIResp.Choices[0].FinishReason == "error" {
		return nil, fmt.Errorf("Chat Completions response finished with an error")
	}

	usage := openAIResp.Usage.coreUsage(false)
	if c.ObserveUsage != nil {
		c.ObserveUsage(usage)
	}

	if len(openAIResp.Choices) == 0 {
		for _, tool := range req.Tools {
			if tool.Name != staySilentFallbackToolName {
				continue
			}
			c.log().Warn(logs.LLM_RESPONSE, "LLM response contained no choices; falling back to stay_silent", req.TraceID)
			return &core.ChatResponse{
				Message: core.ChatMessage{
					Role: core.RoleAssistant,
					ToolCalls: []core.ToolCall{{
						ID:   staySilentFallbackToolCallID,
						Type: "function",
						Function: core.ToolCallFunction{
							Name:      tool.Name,
							Arguments: "{}",
						},
					}},
				},
				Usage: usage,
			}, nil
		}
		c.log().Error(logs.LLM_RESPONSE, "LLM response contained no choices", req.TraceID)
		return nil, fmt.Errorf("no choices in response")
	}

	if openAIResp.Choices[0].FinishReason == "content_filter" {
		return nil, fmt.Errorf("Chat Completions response was filtered")
	}

	// Map back to core response
	choice := openAIResp.Choices[0].Message
	coreMsg := core.ChatMessage{
		Role:    core.MessageRole(choice.Role),
		Content: choice.Content,
	}
	for _, tc := range choice.ToolCalls {
		coreMsg.ToolCalls = append(coreMsg.ToolCalls, core.ToolCall{
			ID:   tc.ID,
			Type: tc.Type,
			Function: core.ToolCallFunction{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		})
	}
	if coreMsg.Role == core.RoleAssistant && choice.ReasoningContent != nil {
		state.Remember(&coreMsg, reasoningStateFormat, req.Model, *choice.ReasoningContent, origin)
	}
	return &core.ChatResponse{
		Message:         coreMsg,
		Usage:           usage,
		OutputTruncated: openAIResp.Choices[0].FinishReason == "length",
	}, nil
}

func (c *Client) log() *logs.Store {
	if c.Logger != nil {
		return c.Logger
	}
	return logs.General
}

const maxHistoricalToolOutputBytes = 256

// compactHistoricalToolResultsForLogging creates a shallow-copied chatRequest for logging where
// historical tool results (tools called in previous turns that are followed by subsequent
// assistant messages) have large outputs (stdout/stderr) folded into a reference placeholder.
// This prevents quadratic memory amplification across turns in logs.Store, while keeping
// current-turn tool executions and tool call commands fully unredacted.
func compactHistoricalToolResultsForLogging(req chatRequest) chatRequest {
	lastAssistantIdx := -1
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "assistant" {
			lastAssistantIdx = i
			break
		}
	}
	if lastAssistantIdx <= 0 {
		return req
	}

	var needsCopy bool
	for i := 0; i < lastAssistantIdx; i++ {
		if req.Messages[i].Role == "tool" {
			needsCopy = true
			break
		}
	}
	if !needsCopy {
		return req
	}

	copied := req
	copied.Messages = make([]chatMessage, len(req.Messages))
	copy(copied.Messages, req.Messages)

	for i := 0; i < lastAssistantIdx; i++ {
		if copied.Messages[i].Role != "tool" {
			continue
		}
		msg := copied.Messages[i]
		str, ok := msg.Content.(string)
		if !ok {
			continue
		}

		var r struct {
			ExitCode                  *int   `json:"exit_code"`
			TimedOut                  bool   `json:"timed_out"`
			Stdout                    string `json:"stdout"`
			Stderr                    string `json:"stderr"`
			StdoutTruncated           bool   `json:"stdout_truncated"`
			StderrTruncated           bool   `json:"stderr_truncated"`
			FrostAgentStdoutTruncated bool   `json:"frostagent_stdout_truncated,omitempty"`
			FrostAgentStderrTruncated bool   `json:"frostagent_stderr_truncated,omitempty"`
			DurationMs                int64  `json:"duration_ms"`
		}
		if err := json.Unmarshal([]byte(str), &r); err == nil && (r.Stdout != "" || r.Stderr != "" || r.ExitCode != nil) {
			changed := false
			if len(r.Stdout) > maxHistoricalToolOutputBytes {
				r.Stdout = fmt.Sprintf("[historical stdout omitted: len=%d, see TOOL log]", len(r.Stdout))
				changed = true
			}
			if len(r.Stderr) > maxHistoricalToolOutputBytes {
				r.Stderr = fmt.Sprintf("[historical stderr omitted: len=%d, see TOOL log]", len(r.Stderr))
				changed = true
			}
			if changed {
				if b, err := json.Marshal(r); err == nil {
					msg.Content = string(b)
					copied.Messages[i] = msg
				}
			}
		} else if len(str) > maxHistoricalToolOutputBytes {
			msg.Content = fmt.Sprintf("[historical output omitted: len=%d, see TOOL log]", len(str))
			copied.Messages[i] = msg
		}
	}

	return copied
}
