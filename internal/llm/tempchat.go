package llm

import (
	"time"
)

// tempChatToolBlocked reports whether a temporary conversation may not call the
// tool. The memory tool can write, so it is never available. Tools that read
// past conversations are also withheld when the run disabled memory.
func tempChatToolBlocked(name string, t *TempChat) bool {
	if t == nil {
		return false
	}
	switch name {
	case "memory":
		return true
	case "search_chat_history", "read_tool_history":
		return t.NoMemory
	}
	return false
}

// EphemeralMessages returns a private copy of the committed history, when
// includeHistory is set, followed by the prompt. Unlike PrepareTurnMessages it
// records nothing: neither the prompt nor the later reply reaches the session.
func (s *SessionContext) EphemeralMessages(includeHistory bool, prompt any) []ChatMessage {
	var messages []ChatMessage
	if includeHistory && s != nil {
		s.mu.Lock()
		messages = cloneMessages(s.History)
		s.unlockCheckpoint()
		// Mirror PrepareTurnMessages: request copies carry no recorded times.
		for i := range messages {
			messages[i].RecordedAt = time.Time{}
		}
	}
	return append(messages, ChatMessage{Role: "user", Content: prompt})
}
