package instance

// These settings are read from the synchronized runtime scope at the point of
// use. They can change without stopping an instance or its open connections.
var hotInstanceSettings = map[string]bool{
	"LOG_STORAGE_MIB":              true,
	"CHAT_HISTORY_PRIVATE_ENABLED": true, "CHAT_HISTORY_GROUP_WHITELIST": true,
	"QQ_EXTEND_MESSAGES_TARGET_GROUPS": true,
	"QQ_EXTEND_MESSAGES_TARGET_USERS":  true,
	"SYSTEM_PROMPT":                    true, "BOT_NAME": true, "BOT_ALIASES": true,
	"ADMIN_QQ_IDS": true, "ADMIN_COMMAND_PREFIX": true, "SILENT_IGNORE_USER_IDS": true,
	"ENABLE_RUNTIME_STATUS_COMMAND": true,
	"ENABLE_THINKING_STATUS":        true,
	"ENABLE_POKE":                   true, "POKE_CUSTOM_TEXT": true, "POKE_COOLDOWN_SECONDS": true,
	"ENABLE_AT_IN_GROUP_MSG": true, "GROUP_REPLY_ON_MENTION": true,
	"ENABLE_REPLY_IN_GROUP_MSG": true, "MAX_CONTEXT_MESSAGES": true,
	"ENABLE_QUOTE_TRACE": true, "QUOTE_TRACE_DEPTH": true,
	"BOT_LOOP_USER_IDS": true, "BOT_LOOP_MAX_TURNS": true, "BOT_LOOP_MODE": true,
	"BOT_LOOP_ENABLED":            true,
	"GROUP_RAW_CONTEXT_MAX_CHARS": true,
	"MEMORY_EXTRACT_BATCH_MIN":    true, "MEMORY_EXTRACT_BATCH_MAX": true,
	"PROACTIVE_REPLY_PROBABILITY": true, "ENABLE_PROACTIVE_REPLY": true,
	"PROACTIVE_REPLY_GROUP_WHITELIST": true, "ENABLE_PROACTIVE_REPLY_WHITELIST": true,
	"PROACTIVE_REPLY_GROUP_PROBABILITIES": true,
	"ENABLE_GROUP_COMPACT_WHITELIST":      true, "GROUP_COMPACT_WHITELIST": true,
	"STICKER_ACTIVITY": true, "STICKER_ACTIVITY_MODE": true, "ENABLE_STICKER_CONFIRM": true, "ONEBOT_ACTION_TIMEOUT": true,
	"ACTIONSCAT_ENABLED": true, "ACTIONSCAT_ENDPOINT": true, "ACTIONSCAT_MANAGEMENT_TOKEN": true,
	"ACTIONSCAT_DISPATCH_TOKEN": true,
}

func onlyHotInstanceChanges(before, after map[string]string) bool {
	changed := false
	for key, old := range before {
		if current, exists := after[key]; !exists || current != old {
			changed = true
			if !hotInstanceSettings[key] {
				return false
			}
		}
	}
	for key, current := range after {
		if old, exists := before[key]; !exists || old != current {
			changed = true
			if !hotInstanceSettings[key] {
				return false
			}
		}
	}
	return changed
}

// The control-plane objects for these keys already read the SQL store or use
// an atomic manager. Other global keys may have constructor-time consumers.
var hotGlobalSettings = map[string]bool{
	"LISTEN_ADDR": true, "HTTP_ALLOWED_ORIGINS": true,
	"WS_ALLOWED_ORIGINS": true, "SANDBOX_ENABLED": true, "SANDBOX_ALLOW_NETWORK": true,
	"SANDBOX_BASE_URL": true, "SANDBOX_AUTH_TOKEN": true,
	"SANDBOX_SESSION_NAMESPACE": true, "SECURITY_CONTROL_MODE": true,
	"CONTROL_TOKEN":               true,
	"ALLOW_REMOTE_MCP_MANAGEMENT": true, "MCP_ENFORCE_LOCAL_TOKEN": true,
}

func needsGlobalRuntimeReload(before, after map[string]string) bool {
	for key, old := range before {
		if current, exists := after[key]; (!exists || current != old) && !hotGlobalSettings[key] {
			return true
		}
	}
	for key, current := range after {
		if old, exists := before[key]; (!exists || old != current) && !hotGlobalSettings[key] {
			return true
		}
	}
	return false
}
