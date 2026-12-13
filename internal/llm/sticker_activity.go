package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/GuaiZai233/FrostAgent/internal/sticker"
)

func hasStickerImage(content string) bool {
	var payload struct {
		Messages []struct {
			Type      string `json:"type"`
			IsSticker bool   `json:"is_sticker"`
		} `json:"messages"`
	}
	if json.Unmarshal([]byte(content), &payload) != nil {
		return false
	}
	for _, message := range payload.Messages {
		if message.Type == "image" && message.IsSticker || sticker.IsMessageType(message.Type) {
			return true
		}
	}
	return false
}

const (
	ignoreEnforceStickerMarker = "<ignore_enforce_sticker />"
	ignoreEnforceStickerReply  = runtimeGuidancePrefix + "你认为对话场景实在无法发送表情。你的行为被宽容，请寻找适宜的时机，不要过度依赖宽容。" + runtimeGuidanceSuffix
	stickerEnforcementPrompt   = runtimeGuidancePrefix + "你仍未发送表情。如果你认为对话场景实在无法发送/挑选不到适宜的表情，请调用 ignore_enforce_sticker 工具以放宽约束。此内部动作请仅输出 <ignore_enforce_sticker />。" + runtimeGuidanceSuffix
)

// These adapter notifications contain facts only. The selected provider owns
// the subscription, count mode and all activity state, including grace.
func (e *Engine) RecordIncomingMessage() { e.observePolicy(PolicyEvent{Event: "all_messages"}) }
func (e *Engine) RecordBotTurn()         { e.observePolicy(PolicyEvent{Event: "bot_turns"}) }
func (e *Engine) RecordBotMessage(isSticker bool) {
	e.observePolicy(PolicyEvent{Event: "ack", Sticker: isSticker})
}

func stickerTool(name string) bool { return name == "send_sticker" || name == "steal_sticker" }

func (e *Engine) stickerProvider(decide DialoguePolicy) *policyProvider {
	return &policyProvider{
		identity: new(byte),
		tool:     "send_sticker", companion: "send_message", marker: ignoreEnforceStickerMarker, action: "ignore_enforce_sticker",
		decide: func(ctx context.Context, event PolicyEvent) (PolicyDecision, error) {
			event.Activity = e.Getenv(sticker.ActivityEnvKey)
			event.Mode = e.Getenv(sticker.ActivityModeEnvKey)
			return decide(ctx, event)
		},
	}
}

// The default Go compatibility provider is not consulted when switched off.
// Rollback creates a fresh subscription, never a parallel shadow counter.
func (e *Engine) nativePolicy() *policyProvider {
	s := new(stickerActivityState)
	p := e.stickerProvider(s.decide)
	p.legacy = s
	return p
}

type stickerActivityState struct {
	mu           sync.Mutex
	level        int
	mode         string
	sinceSticker int
	grace        int
}

func (s *stickerActivityState) applyConfig(level int, mode string) {
	if s.level != level || s.mode != mode {
		s.level, s.mode = level, mode
		s.sinceSticker, s.grace = 0, 0
	}
}

func (s *stickerActivityState) prompt(remaining int) string {
	if s.grace > 0 {
		return WrapRuntimeGuidance(fmt.Sprintf("表情包发送约束已放宽，还剩 %d 轮回复。", s.grace))
	}
	unit := "个 Bot 对话轮次"
	if s.mode == sticker.ActivityAllMessages {
		unit = "条传入消息"
	}
	return WrapRuntimeGuidance(fmt.Sprintf("你的表情包发送积极性被设定，FrostAgent 强制你在还剩 %d %s之内发送一个表情。", remaining, unit))
}

func (s *stickerActivityState) decide(_ context.Context, in PolicyEvent) (PolicyDecision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyConfig(sticker.ActivityLevel(in.Activity), sticker.ActivityMode(in.Mode))
	interval := sticker.ActivityInterval(s.level)
	if interval == 0 {
		return PolicyDecision{}, nil
	}
	remaining := max(0, interval-s.sinceSticker)
	due := remaining == 0 && s.grace == 0
	d := PolicyDecision{Attempts: in.Attempts, Enforcing: in.Enforcing}
	if s.grace > 0 || remaining == interval {
		d.Enforcing, d.Attempts = false, 0
	}
	switch in.Event {
	case "bot_turns", "all_messages":
		if in.Event == s.mode {
			s.sinceSticker = min(interval, s.sinceSticker+1)
		}
	case "ack":
		if in.Sticker {
			s.sinceSticker, s.grace = 0, 0
		} else if s.grace > 0 {
			s.grace--
		}
	case "prepare":
		d.Pair = due
		d.Prompt = s.prompt(remaining)
		d.Enforcing = d.Enforcing || due
		if d.Enforcing {
			d.Enforcement = stickerEnforcementPrompt
		}
	case "pair":
		d.Pair = due && in.Tool == "send_message" && in.Next == "send_sticker"
	case "delivery":
		if due && !in.Sticker {
			d.Block = WrapRuntimeGuidance("表情包额度已到期，请先发送表情包或输出 <ignore_enforce_sticker /> 请求宽容。")
		}
	case "silence":
		if d.Enforcing {
			d.Block = stickerEnforcementPrompt
		}
	case "reply":
		if in.Silent && !d.Enforcing {
			break
		}
		d.Retry = in.Marker && (d.Enforcing || due) || !in.Sticker && (d.Enforcing || in.WillSend && due)
	case "batch":
		d.Retry = d.Enforcing || !in.Conflict && due
	}
	if d.Retry {
		d.Enforcing = true
		d.Attempts++
		if in.Marker || d.Attempts >= 3 {
			d.Reply = ignoreEnforceStickerReply
			s.grace, d.Attempts, d.Enforcing = 2, 0, false
		}
	}
	return d, nil
}
