package agentservice

import "github.com/GuaiZai233/FrostAgent/internal/core"

// Delivery contains the completed turn decisions used by trusted Go adapters.
// Content is the reviewed answer or a local notice. The adapter still decides
// whether it can send it. Only the trusted caller may supply effect flags, usage
// and the native error used for billing and failure handling.
type Delivery struct {
	Content          string
	MemoryWritten    bool
	Silent           bool
	StaySilentCalled bool
	Banned           bool
	OutputBlocked    bool
	Usage            core.Usage
	Error            error `json:"-"`
	LLMFailed        bool
}
