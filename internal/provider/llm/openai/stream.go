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
	arguments strings.Builder
}

func decodeChatStream(body io.Reader) (chatResponse, error) {
	reader := bufio.NewReader(body)
	var usage *apiUsage
	var content, reasoning strings.Builder
	var hasContent, hasReasoning bool
	choice := chatChoice{Message: chatMessage{Role: "assistant"}}
	tools := make(map[int]*streamedToolCall)
	for {
		event, data, err := readChatEvent(reader)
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
		for _, update := range chunk.Choices {
			// The request uses the default of one choice, and Chat returns choice zero.
			if update.Index != 0 {
				continue
			}
			if update.FinishReason == "error" {
				return chatResponse{}, fmt.Errorf("Chat Completions stream finished with an error")
			}
			if update.FinishReason != "" {
				choice.FinishReason = update.FinishReason
			}
			delta := update.Delta
			if delta.Role != "" {
				choice.Message.Role = delta.Role
			}
			if delta.Content != nil {
				hasContent = true
				content.WriteString(*delta.Content)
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
	if delta.Function.Name != "" {
		t.call.Function.Name = delta.Function.Name
	}
	t.arguments.WriteString(delta.Function.Arguments)
}

// readChatEvent reads a complete SSE event. Data lines are joined with LF and
// comment, id, and retry lines have no effect on a Chat Completions response.
func readChatEvent(reader *bufio.Reader) (event, data string, err error) {
	var payload strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", "", err
		}
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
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
