package proactive

import (
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
)

const (
	// EnvProbability is the environment variable for proactive reply probability.
	EnvProbability = "PROACTIVE_REPLY_PROBABILITY"

	// EnvEnabled is an optional environment variable to explicitly enable or disable proactive reply.
	EnvEnabled = "ENABLE_PROACTIVE_REPLY"

	// EnvGroupWhitelist is the environment variable for proactive reply group whitelist (comma-separated).
	EnvGroupWhitelist = "PROACTIVE_REPLY_GROUP_WHITELIST"

	// EnvWhitelistEnabled is the environment variable to explicitly enable or disable group whitelist mode.
	EnvWhitelistEnabled = "ENABLE_PROACTIVE_REPLY_WHITELIST"

	// PromptPrefix is prepended to the prompt when proactive reply is triggered.
	PromptPrefix = "此为触发主动回复逻辑的消息，**一般情况下，并没有在说你，不要自以为是**。请根据上下文、参与对话的成员，分析对话主体是谁。如果你认为值得插嘴，请回复；反之，对于你不感兴趣的话题/领域、说了一半的话、模棱两可的话等，请调用stay_silent工具静默。请尽量顺着人类的话来说，不要令人莫名其妙。不要默认人类在讲自己。触发主动回复逻辑的具体消息，可能不与中心事件直接相关，请调用send_message工具的mention_specific子类，精准找到对应的message id并引用它，避免莫名其妙和答非所问。\n请把本轮需要表达的正文和补充内容一次性放入send_message，发送经平台确认成功后，后端会自动结束本轮，不再请求最终回复；不要输出“已回复”“已发送”“完成”等状态确认，也无需再调用stay_silent。"

	// ImageInspectionGuidance applies when the turn offers image inspection.
	ImageInspectionGuidance = "如果你认为有必要看图以获得更完整的上下文，调用 inspect_message_image 工具获取图片内容。如果触发主动回复逻辑的消息上面一条正好有图片，**必须查看它**。"

	// MinProbability defines the minimum probability when proactive reply is turned on (0.01).
	MinProbability = 0.01

	// MaxProbability defines the maximum probability for proactive reply (1.00).
	MaxProbability = 1.00
)

// ParseProbability parses and normalizes a probability string.
// If val is <= 0 or empty/invalid, it returns 0 (disabled).
// If val > 0, it is clamped to [MinProbability, MaxProbability] with 2 decimal precision.
func ParseProbability(val string) float64 {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	p, err := strconv.ParseFloat(val, 64)
	if err != nil || p <= 0 {
		return 0
	}
	if p < MinProbability {
		p = MinProbability
	} else if p > MaxProbability {
		p = MaxProbability
	}
	// Round to 2 decimal places
	return math.Round(p*100) / 100
}

// GetProbability extracts the effective proactive reply probability from environment getter.
// Returns 0 if disabled or unset. Once opened, returns at least 0.01.
func GetProbability(getenv func(string) string) float64 {
	if getenv == nil {
		return 0
	}
	if strings.EqualFold(strings.TrimSpace(getenv(EnvEnabled)), "false") {
		return 0
	}
	raw := strings.TrimSpace(getenv(EnvProbability))
	if raw == "" {
		if strings.EqualFold(strings.TrimSpace(getenv(EnvEnabled)), "true") {
			return MinProbability
		}
		return 0
	}
	return ParseProbability(raw)
}

// Roll evaluates whether an inbound message hits the proactive reply probability.
func Roll(getenv func(string) string) bool {
	return RollWithRand(getenv, rand.Float64)
}

// RollWithRand evaluates whether an inbound message hits using a custom RNG function.
func RollWithRand(getenv func(string) string, rng func() float64) bool {
	return rollProbability(GetProbability(getenv), rng)
}

func rollProbability(prob float64, rng func() float64) bool {
	if prob <= 0 {
		return false
	}
	if rng == nil {
		rng = rand.Float64
	}
	roll := rng()
	return roll < prob
}

// ParseGroupWhitelist parses a comma-, newline-, semicolon-, or whitespace-delimited group ID string into a set.
// It normalizes platform prefixes if present (e.g. "Telegram:123" -> "telegram:123").
func ParseGroupWhitelist(raw string) map[string]struct{} {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	items := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r' || r == ' ' || r == '\t'
	})
	result := make(map[string]struct{}, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item != "" {
			result[item] = struct{}{}
			if p, gid, ok := strings.Cut(item, ":"); ok && p != "" {
				normP := NormalizePlatform(p)
				result[normP+":"+strings.TrimSpace(gid)] = struct{}{}
			}
		}
	}
	return result
}

// IsWhitelistEnabled reports whether group whitelist mode is enabled for proactive reply.
// Returns true if ENABLE_PROACTIVE_REPLY_WHITELIST is "true".
// Returns false if ENABLE_PROACTIVE_REPLY_WHITELIST is "false".
// If unset, returns true if PROACTIVE_REPLY_GROUP_WHITELIST contains at least one non-empty entry.
func IsWhitelistEnabled(getenv func(string) string) bool {
	return IsWhitelistEnabledWith(getenv, EnvWhitelistEnabled, EnvGroupWhitelist)
}

// IsWhitelistEnabledWith is IsWhitelistEnabled for an arbitrary pair of switch and list keys,
// so other features (e.g. group compact) can reuse the same switch semantics.
func IsWhitelistEnabledWith(getenv func(string) string, enabledKey, listKey string) bool {
	if getenv == nil {
		return false
	}
	en := strings.TrimSpace(getenv(enabledKey))
	if strings.EqualFold(en, "true") {
		return true
	}
	if strings.EqualFold(en, "false") {
		return false
	}
	whitelist := ParseGroupWhitelist(getenv(listKey))
	return len(whitelist) > 0
}

// NormalizePlatform canonicalizes messaging platform identifiers.
// OneBot and qq aliases are normalized to "qq".
func NormalizePlatform(platform string) string {
	p := strings.ToLower(strings.TrimSpace(platform))
	switch p {
	case "onebot", "qq":
		return "qq"
	default:
		return p
	}
}

// IsGroupAllowed checks if the given group ID (and optional platform) is permitted to trigger proactive reply.
// When whitelist mode is disabled, all groups are allowed (returns true).
// Once whitelist mode is enabled:
// - QQ/OneBot groups match bare entries ("123") or "qq:123" / "onebot:123".
// - Non-QQ platform groups (Telegram, Discord, etc.) strictly require platform-qualified entries ("platform:group_id").
// - Bare IDs in the whitelist are strictly isolated to the QQ family (Option B).
// - Empty whitelist under enabled mode rejects all groups.
func IsGroupAllowed(getenv func(string) string, groupID string, platforms ...string) bool {
	return IsGroupAllowedWith(getenv, EnvWhitelistEnabled, EnvGroupWhitelist, groupID, platforms...)
}

// IsGroupAllowedWith is IsGroupAllowed for an arbitrary pair of switch and list keys.
func IsGroupAllowedWith(getenv func(string) string, enabledKey, listKey, groupID string, platforms ...string) bool {
	if !IsWhitelistEnabledWith(getenv, enabledKey, listKey) {
		return true
	}
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return false
	}
	whitelist := ParseGroupWhitelist(getenv(listKey))
	if len(whitelist) == 0 {
		return false
	}

	platform := ""
	if len(platforms) > 0 {
		platform = strings.TrimSpace(platforms[0])
	}

	targetPlatform := NormalizePlatform(platform)
	targetGroupID := groupID
	// R2: When a platform argument is present, treat groupID as opaque to prevent colons
	// inside raw group IDs (e.g. "room:42") from overriding the platform identity or faking prefixes.
	// Only interpret a prefixed identity (e.g. "telegram:123") when no platform is supplied.
	if platform == "" {
		if p, gid, ok := strings.Cut(groupID, ":"); ok && p != "" {
			targetPlatform = NormalizePlatform(p)
			targetGroupID = strings.TrimSpace(gid)
		}
	}

	// Option B platform matching:
	// 1. QQ family (targetPlatform == "qq" or targetPlatform == ""):
	//    Accept bare ID (targetGroupID), or "qq:" / "onebot:" aliases.
	if targetPlatform == "qq" || targetPlatform == "" {
		if _, ok := whitelist[targetGroupID]; ok {
			return true
		}
		for _, alias := range []string{"qq", "onebot"} {
			if _, ok := whitelist[alias+":"+targetGroupID]; ok {
				return true
			}
		}
		return false
	}

	// 2. Non-QQ platforms (e.g. telegram, discord):
	//    Strictly require platform-qualified match (e.g. "telegram:123", "discord:123").
	//    Bare IDs and other platforms' entries MUST NOT match.
	if _, ok := whitelist[targetPlatform+":"+targetGroupID]; ok {
		return true
	}

	return false
}

// RollGroup evaluates whether an inbound group message hits the proactive reply probability and satisfies whitelist rules.
func RollGroup(getenv func(string) string, groupID string, platforms ...string) bool {
	return RollGroupWithRand(getenv, groupID, rand.Float64, platforms...)
}

// RollGroupWithRand evaluates whether an inbound group message hits using a custom RNG function and group whitelist check.
// Once whitelist mode is active, non-whitelist groups never trigger proactive reply.
func RollGroupWithRand(getenv func(string) string, groupID string, rng func() float64, platforms ...string) bool {
	if !IsGroupAllowed(getenv, groupID, platforms...) {
		return false
	}
	return rollProbability(GetGroupProbability(getenv, groupID, platforms...), rng)
}
