package runtimescope

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
)

// PositiveDuration reads a positive duration or uses the caller's default.
func (scope *Scope) PositiveDuration(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(scope.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		scope.Log().Warn(
			logs.SYSTEM,
			fmt.Sprintf("%s=%q 不是有效的正数时长，使用默认值 %s", name, raw, fallback),
		)
		return fallback
	}
	return value
}

// PositiveInt reads a positive integer or uses the caller's default.
func (scope *Scope) PositiveInt(name string, fallback int) int {
	raw := strings.TrimSpace(scope.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		scope.Log().Warn(logs.SYSTEM, fmt.Sprintf("%s=%q 不是有效的正整数，使用默认值 %d", name, raw, fallback))
		return fallback
	}
	return value
}
