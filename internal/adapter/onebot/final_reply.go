package onebot

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/tools"
)

// parseFinalMessages is shared by rendering and echo detection, including the
// renderer's existing use of partially decoded messages on a field type error.
func parseFinalMessages(final string) ([]tools.Msg, error) {
	var output struct {
		Messages []tools.Msg `json:"messages"`
	}
	err := json.Unmarshal([]byte(final), &output)
	return output.Messages, err
}

func plainFinalReplyText(final string) (string, bool) {
	messages, _ := parseFinalMessages(final)
	if len(messages) == 0 {
		return final, true
	}
	return plainVisibleText(messages)
}

// outboundVisible is the rendered form of one outbound OneBot message for
// restatement checks: the leading reply/@ decoration actually attached, then the
// plain text actually sent (so mention spacing and decoration placement count).
// Two messages are the same on screen only when these are equal. ok is false for
// anything with media, stickers or other non-text content.
func outboundVisible(message any) (llm.RenderedReply, bool) {
	var segments []tools.OneBotSegment
	switch m := message.(type) {
	case string:
		// A string body is parsed as CQ codes: a real code is a face or image on
		// screen, while escaped entities are literal text. Text that merely looks
		// like the start of a code (no complete token) stays plain.
		if historyCQCode.MatchString(m) {
			return llm.RenderedReply{}, false
		}
		return llm.RenderedReply{Text: historyCQTextEscape.Replace(m)}, true
	case []tools.OneBotSegment:
		segments = m
	default:
		return llm.RenderedReply{}, false
	}
	var decoration, body strings.Builder
	inBody := false
	for _, segment := range segments {
		switch segment.Type {
		case "reply", "at":
			if inBody {
				return llm.RenderedReply{}, false
			}
			key := "id"
			if segment.Type == "at" {
				key = "qq"
			}
			decoration.WriteString(segment.Type + "=" + strconv.Quote(fmt.Sprint(segment.Data[key])) + ";")
		case "text":
			text, ok := segment.Data["text"].(string)
			if !ok {
				return llm.RenderedReply{}, false
			}
			inBody = true
			body.WriteString(text)
		default:
			return llm.RenderedReply{}, false
		}
	}
	if !inBody {
		return llm.RenderedReply{}, false
	}
	return llm.RenderedReply{Decoration: decoration.String(), Text: body.String()}, true
}

// plainVisibleText is the text the user sees for a plain-only message chain, as
// the OneBot renderer joins it. Anything else (media, mentions, stickers) has no
// comparable plain text. Both the delivered replies and a structured final are
// compared through it, so equal on-screen text is recognized as a restatement.
func plainVisibleText(messages []tools.Msg) (string, bool) {
	for _, message := range messages {
		// Do not inspect media paths or normalize quotes/mentions into plain text.
		if message.Type != "plain" || message.IsSticker {
			return "", false
		}
	}
	segments, err := tools.BuildOneBotMessage(messages)
	if err != nil || len(segments) == 0 {
		return "", false
	}
	var body strings.Builder
	for _, segment := range segments {
		text, ok := segment.Data["text"].(string)
		if segment.Type != "text" || !ok {
			return "", false
		}
		body.WriteString(text)
	}
	return body.String(), true
}

// outboundMessageBody returns the "message" field of an action's params.
func outboundMessageBody(params any) any {
	if m, ok := params.(map[string]any); ok {
		return m["message"]
	}
	return nil
}
