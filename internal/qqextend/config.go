package qqextend

import (
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const ToolName = "qq_extend_messages"
const TargetGroupsKey = "QQ_EXTEND_MESSAGES_TARGET_GROUPS"
const TargetUsersKey = "QQ_EXTEND_MESSAGES_TARGET_USERS"

// ConfiguredTargets deliberately excludes process and injected environment
// fallback: an empty instance setting must revoke all cross-session targets.
func ConfiguredTargets(scope *runtimescope.Scope) string {
	return configuredTargets(scope, TargetGroupsKey)
}

// ConfiguredUserTargets mirrors ConfiguredTargets for cross-session private
// targets: an empty instance setting must revoke every target user.
func ConfiguredUserTargets(scope *runtimescope.Scope) string {
	return configuredTargets(scope, TargetUsersKey)
}

func configuredTargets(scope *runtimescope.Scope, key string) string {
	if scope == nil || scope.Config == nil {
		return ""
	}
	return scope.Config.Get(key)
}

func ParseGroupID(raw string) (int64, error) {
	return parseTargetID(raw, "目标群号")
}

func ParseUserID(raw string) (int64, error) {
	return parseTargetID(raw, "目标用户 QQ 号")
}

// validTargetID is the shared numeric format of both whitelists.
func validTargetID(raw string) bool {
	id, err := strconv.ParseInt(raw, 10, 64)
	return err == nil && id > 0 && strconv.FormatInt(id, 10) == raw
}

func parseTargetID(raw, label string) (int64, error) {
	if !validTargetID(raw) {
		return 0, fmt.Errorf("%s必须为正整数", label)
	}
	return strconv.ParseInt(raw, 10, 64)
}

// ParseTargetGroups rejects the entire configuration when any entry is invalid.
func ParseTargetGroups(raw string) ([]string, error) {
	return parseTargetIDs(raw, "目标群号")
}

// ParseTargetUsers rejects the entire configuration when any entry is invalid.
func ParseTargetUsers(raw string) ([]string, error) {
	return parseTargetIDs(raw, "目标用户 QQ 号")
}

func parseTargetIDs(raw, label string) ([]string, error) {
	targets := []string{}
	seen := map[string]bool{}
	for _, item := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' || unicode.IsSpace(r) }) {
		if _, err := parseTargetID(item, label); err != nil {
			return nil, err
		}
		if !seen[item] {
			targets = append(targets, item)
			seen[item] = true
		}
	}
	return targets, nil
}

// TargetAllowed matches either whitelist: both share the same numeric ID
// format, and any parse failure fails closed.
func TargetAllowed(raw, targetID string) bool {
	targets, err := parseTargetIDs(raw, "")
	if err != nil {
		return false
	}
	return slices.Contains(targets, targetID)
}
