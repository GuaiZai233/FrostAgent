package onebot

import (
	"encoding/json"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/onebot/content"
	"github.com/GuaiZai233/FrostAgent/internal/adapter/parity"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/proactive"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"strconv"
	"strings"
)

const (
	defaultBotName    = "助手"
	defaultBotAliases = "Assistant,Bot"
)

// GroupWakeSignals records the equivalent observable reasons that caused a
// group message to enter the LLM response path. The fields are descriptive
// context only and do not establish a priority between at and alias matches.
type GroupWakeSignals struct {
	AtBot       bool
	Alias       bool
	Proactive   bool
	Poke        bool
	StickerOnly bool // Classification of the pristine inbound message, not a wake signal.
}

// Explicit reports whether the bot was explicitly addressed (via at or alias/name).
func (s GroupWakeSignals) Explicit() bool {
	return s.AtBot || s.Alias || s.Poke
}

// Any reports whether at least one direct group wake signal was detected.
func (s GroupWakeSignals) Any() bool {
	return s.AtBot || s.Alias || s.Poke || s.Proactive
}

// DetectGroupWakeSignals evaluates the OneBot at segment, configured
// literal names, and proactive reply probability once so routing and
// response-context generation use the same decision.
func DetectGroupWakeSignals(event model.OneBotEvent, scopes ...*runtimescope.Scope) GroupWakeSignals {
	return DetectGroupWakeSignalsWithRNG(event, nil, scopes...)
}

// DetectGroupWakeSignalsWithRNG evaluates group wake signals using an optional RNG function.
func DetectGroupWakeSignalsWithRNG(event model.OneBotEvent, rng func() float64, scopes ...*runtimescope.Scope) GroupWakeSignals {
	if event.PokeID != "" {
		return GroupWakeSignals{Poke: true}
	}
	atBot := IsMentionedBot(event)
	alias := IsBotNameMentioned(event, scopes...)
	if atBot || alias || event.MessageType != "group" {
		return GroupWakeSignals{
			AtBot: atBot,
			Alias: alias,
		}
	}
	scope := runtimescope.First(scopes)
	if scope != nil && scope.Getenv("GROUP_REPLY_ON_MENTION") == "false" {
		return GroupWakeSignals{
			AtBot: atBot,
			Alias: alias,
		}
	}
	var getenv func(string) string
	if scope != nil {
		getenv = scope.Getenv
	}
	groupIDStr := ""
	if event.GroupID != 0 {
		groupIDStr = strconv.FormatInt(event.GroupID, 10)
	}
	return GroupWakeSignals{
		AtBot:       atBot,
		Alias:       alias,
		Proactive:   proactive.RollGroupWithRand(getenv, groupIDStr, rng, "onebot"),
		StickerOnly: isStickerOnlyEvent(event),
	}
}

// HasGroupWakeSignal reports whether a group message explicitly addresses the
// bot, either through a OneBot at segment or a configured literal name/alias.
// The response pipeline intentionally treats the two signals as equivalent.
func HasGroupWakeSignal(event model.OneBotEvent) bool {
	return DetectGroupWakeSignals(event).Any()
}

func IsMentionedBot(event model.OneBotEvent) bool {
	if event.MessageType != "group" {
		return false
	}

	selfIDStr := strconv.FormatInt(event.SelfID, 10)
	for _, raw := range EventRawMessages(event) {
		segments := ParseMessageSegments(raw)
		/*
			In OneBot V11 protocol, underlying implementation of `at` component is different,
			so use type assertion here.
		*/
		for _, seg := range segments {
			if seg.Type == "at" {
				qqVal := seg.Data["qq"]
				var atQQ string

				switch v := qqVal.(type) {
				case string:
					atQQ = v
				case float64:
					atQQ = strconv.FormatFloat(v, 'f', -1, 64)
				case json.Number:
					atQQ = v.String()
				}

				if atQQ == selfIDStr {
					return true
				}
			}
		}
	}

	return false
}

// IsBotNameMentioned checks text segments only. Configuration values are
// treated as literal strings rather than regular expressions, so aliases such
// as ".*" cannot accidentally wake the bot for every group message.
func IsBotNameMentioned(event model.OneBotEvent, scopes ...*runtimescope.Scope) bool {
	if event.MessageType != "group" {
		return false
	}

	names := configuredBotNames(scopes...)
	if len(names) == 0 {
		return false
	}
	for _, raw := range EventRawMessages(event) {
		if rawMessageMentionsBot(raw, names) {
			return true
		}
	}
	return false
}

func rawMessageMentionsBot(raw json.RawMessage, names []string) bool {
	for _, segment := range ParseMessageSegments(raw) {
		if segment.Type != "text" {
			continue
		}
		text, ok := segment.Data["text"].(string)
		if !ok {
			continue
		}
		if parity.ContainsBotName(text, names) {
			return true
		}
	}
	return false
}

func configuredBotNames(scopes ...*runtimescope.Scope) []string {
	scope := runtimescope.First(scopes)
	name, nameSet := scope.LookupEnv("BOT_NAME")
	if !nameSet {
		name = defaultBotName
	}
	aliases, aliasesSet := scope.LookupEnv("BOT_ALIASES")
	if !aliasesSet {
		aliases = defaultBotAliases
	}

	values := append([]string{name}, strings.Split(aliases, ",")...)
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

// EventRawMessages returns all raw messages carried by a OneBot event.
// `messages` is a FrostAgent extension for multi-context input; `message` is
// kept as the standard OneBot fallback.
func EventRawMessages(event model.OneBotEvent) []json.RawMessage {
	if len(event.Messages) > 0 && string(event.Messages) != "null" {
		var raws []json.RawMessage
		if err := json.Unmarshal(event.Messages, &raws); err == nil {
			return raws
		}
	}
	if len(event.Message) > 0 && string(event.Message) != "null" {
		return []json.RawMessage{event.Message}
	}
	return nil
}

// ParseMessageSegments accepts OneBot segment arrays and CQ transport strings.
func ParseMessageSegments(raw json.RawMessage) []content.MessageSegment {
	return parseMessageSegments(raw, true)
}

// Reserved local commands accept plain strings and structured segments. A
// string containing CQ syntax must retain its original command semantics.
func parseCommandMessageSegments(raw json.RawMessage) []content.MessageSegment {
	return parseMessageSegments(raw, false)
}

func parseMessageSegments(raw json.RawMessage, decodeCQ bool) []content.MessageSegment {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}

	var segments []content.MessageSegment
	if err := json.Unmarshal(raw, &segments); err == nil {
		return content.NormalizeMessageSegments(segments)
	}

	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if !decodeCQ {
			return []content.MessageSegment{{Type: "text", Data: map[string]any{"text": text}}}
		}
		return content.NormalizeMessageSegments(parseCQSegments(text))
	}

	return nil
}

// Tokenize before unescaping so escaped CQ examples remain ordinary text.
func parseCQSegments(message string) []content.MessageSegment {
	var segments []content.MessageSegment
	appendText := func(text string) {
		if text != "" {
			segments = append(segments, content.MessageSegment{Type: "text", Data: map[string]any{"text": historyCQTextEscape.Replace(text)}})
		}
	}
	start := 0
	for _, match := range historyCQCode.FindAllStringIndex(message, -1) {
		appendText(message[start:match[0]])
		kind, params, _ := strings.Cut(message[match[0]+len("[CQ:"):match[1]-1], ",")
		data := make(map[string]any)
		for param := range strings.SplitSeq(params, ",") {
			if key, value, ok := strings.Cut(param, "="); ok {
				data[key] = historyCQDataEscape.Replace(value)
			}
		}
		segments = append(segments, content.MessageSegment{Type: kind, Data: data})
		start = match[1]
	}
	appendText(message[start:])
	return segments
}

// EventRouting captures the trusted ingress routing state evaluated on the pristine transport event.
type EventRouting struct {
	Derived      bool
	WakeSignals  GroupWakeSignals
	ReplyContext resolvedReplyContext
}

// SanitizeOneBotMessage rewrites unsafe text with sanitizedContent while preserving non-text routing segments.
func SanitizeOneBotMessage(raw json.RawMessage, sanitizedContent string) json.RawMessage {
	var segments []content.MessageSegment
	if json.Unmarshal(raw, &segments) == nil {
		segments = content.NormalizeMessageSegments(segments)
	}
	// Keep replacement text literal even if it contains CQ-looking syntax.
	replacement := content.MessageSegment{Type: "text", Data: map[string]any{"text": sanitizedContent}}
	var newSegments []content.MessageSegment
	hasText := false
	for _, seg := range segments {
		if seg.Type == "text" {
			if !hasText {
				newSegments = append(newSegments, replacement)
				hasText = true
			}
		} else {
			newSegments = append(newSegments, seg)
		}
	}
	if !hasText {
		newSegments = append(newSegments, replacement)
	}
	b, err := json.Marshal(newSegments)
	if err != nil {
		fallback, _ := json.Marshal([]content.MessageSegment{replacement})
		return fallback
	}
	return b
}
