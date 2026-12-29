package openai

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
)

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatChunk struct {
	Choices []struct {
		Index        int    `json:"index"`
		FinishReason string `json:"finish_reason"`
		Delta        struct {
			Role             string  `json:"role"`
			Content          *string `json:"content"`
			ReasoningContent *string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index *int `json:"index"`
				toolCall
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage   *apiUsage       `json:"usage"`
	Error   *chatError      `json:"error"`
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
}

type streamedToolCall struct {
	call      toolCall
	name      strings.Builder
	arguments strings.Builder
}

func decodeChatStream(body io.Reader, emit func(string) error) (chatResponse, error) {
	reader := chatEventReader{reader: bufio.NewReader(body)}
	var usage *apiUsage
	var content, reasoning strings.Builder
	var hasContent, hasReasoning bool
	choice := chatChoice{Message: chatMessage{Role: "assistant"}}
	tools := make(map[int]*streamedToolCall)
	for {
		event, data, err := reader.readEvent()
		if err != nil {
			return chatResponse{}, fmt.Errorf("read Chat Completions stream before [DONE]: %w", err)
		}
		if event != "error" && strings.TrimSpace(data) == "[DONE]" {
			break
		}
		var chunk chatChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return chatResponse{}, fmt.Errorf("decode Chat Completions stream event: %w", err)
		}
		if chunk.Error != nil {
			return chatResponse{}, fmt.Errorf("Chat Completions stream error: %s", chunk.Error.Message)
		}
		if event == "error" || len(chunk.Code) > 0 && chunk.Message != "" {
			return chatResponse{}, fmt.Errorf("Chat Completions stream error: %s", chunk.Message)
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		if choice.FinishReason == "content_filter" {
			// The result is already unusable. Drain only for usage and [DONE].
			continue
		}
		// Validate the entire frame before emitting. Only choice zero is requested;
		// it can appear once per frame and never again after a finish reason.
		selected := -1
		for i := range chunk.Choices {
			if chunk.Choices[i].Index != 0 {
				continue
			}
			if selected >= 0 || choice.FinishReason != "" {
				return chatResponse{}, fmt.Errorf("duplicate or late choice in Chat Completions stream")
			}
			selected = i
		}
		if selected < 0 {
			continue
		}
		update := chunk.Choices[selected]
		choice.FinishReason = update.FinishReason
		switch choice.FinishReason {
		case "error":
			return chatResponse{}, fmt.Errorf("Chat Completions stream finished with an error")
		case "content_filter":
			continue
		}
		delta := update.Delta
		if delta.Role != "" {
			choice.Message.Role = delta.Role
		}
		if delta.Content != nil {
			hasContent = true
			content.WriteString(*delta.Content)
			if emit != nil && *delta.Content != "" {
				if err := emit(*delta.Content); err != nil {
					return chatResponse{}, err
				}
			}
		}
		if delta.ReasoningContent != nil {
			hasReasoning = true
			reasoning.WriteString(*delta.ReasoningContent)
		}
		for _, tool := range delta.ToolCalls {
			if tool.Index == nil || *tool.Index < 0 {
				return chatResponse{}, fmt.Errorf("invalid tool call index in Chat Completions stream")
			}
			call := tools[*tool.Index]
			if call == nil {
				call = &streamedToolCall{}
				tools[*tool.Index] = call
			}
			call.append(tool.toolCall)
		}
	}
	if choice.FinishReason == "" {
		return chatResponse{}, fmt.Errorf("Chat Completions stream ended without a finish reason")
	}
	if hasContent {
		choice.Message.Content = content.String()
	}
	if hasReasoning {
		text := reasoning.String()
		choice.Message.ReasoningContent = &text
	}
	indices := make([]int, 0, len(tools))
	for index := range tools {
		indices = append(indices, index)
	}
	slices.Sort(indices)
	for _, index := range indices {
		tool := tools[index]
		tool.call.Function.Name = tool.name.String()
		tool.call.Function.Arguments = tool.arguments.String()
		choice.Message.ToolCalls = append(choice.Message.ToolCalls, tool.call)
	}
	return chatResponse{Choices: []chatChoice{choice}, Usage: usage}, nil
}

func (t *streamedToolCall) append(delta toolCall) {
	if delta.ID != "" {
		t.call.ID = delta.ID
	}
	if delta.Type != "" {
		t.call.Type = delta.Type
	}
	t.name.WriteString(delta.Function.Name)
	t.arguments.WriteString(delta.Function.Arguments)
}

type chatEventReader struct {
	reader  *bufio.Reader
	started bool
	skipLF  bool
}

// readLine recognizes all SSE line endings. Consume a CR immediately, skipping
// an optional LF on the next read so a CR-terminated event need not wait for
// more input from the server.
func (r *chatEventReader) readLine() (string, error) {
	var line strings.Builder
	for {
		b, err := r.reader.ReadByte()
		if err != nil {
			return "", err
		}
		if r.skipLF {
			r.skipLF = false
			if b == '\n' {
				continue
			}
		}
		switch b {
		case '\r':
			r.skipLF = true
			return line.String(), nil
		case '\n':
			return line.String(), nil
		default:
			line.WriteByte(b)
		}
	}
}

// readEvent reads a complete SSE event. Data lines are joined with LF and
// comment, id, and retry lines have no effect on a Chat Completions response.
func (r *chatEventReader) readEvent() (event, data string, err error) {
	var payload strings.Builder
	for {
		line, err := r.readLine()
		if err != nil {
			return "", "", err
		}
		if !r.started {
			line = strings.TrimPrefix(line, "\xef\xbb\xbf")
			r.started = true
		}
		if line == "" {
			if payload.Len() != 0 {
				return event, strings.TrimSuffix(payload.String(), "\n"), nil
			}
			event = ""
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event = value
		case "data":
			payload.WriteString(value)
			payload.WriteByte('\n')
		}
	}
}
