package core

import "context"

// ToolExecutionResult separates model-visible content from execution metadata.
// MemoryWritten describes a completed durable write. MessagePayload is a
// requested delivery, whose success still depends on the adapter acknowledgement.
type ToolExecutionResult struct {
	HistoryRestricted bool
	// HistoryModelPrivate marks that the model-facing copy kept in tool history
	// must be replaced by a fixed notice. The current turn still receives
	// Content; only later archive reads are denied the original text.
	HistoryModelPrivate bool
	// ContextPin is a verified, JSON-encoded excerpt pending result inspection.
	// Only the dialogue loop may commit it, never the interruptible worker.
	ContextPin string
	// RawResult preserves the logical MCP response before display formatting.
	RawResult      string
	HistoryRefID   string
	Content        string
	MemoryWritten  bool
	MessagePayload string
	// PlatformActionPayload is prepared by a native tool and dispatched only
	// after the same security checks as message delivery.
	PlatformActionPayload string
}

type PlatformActionResult struct {
	Content string
	// Failed indicates that the receipt includes a rejected or unconfirmed action.
	Failed       bool
	MessagesSent int
	StickerSent  bool
	// ExternalMessagesSent counts sends outside the originating conversation.
	ExternalMessagesSent int
}

// StructuredToolExecutor is optional; existing string-returning tools remain valid.
type StructuredToolExecutor interface {
	ExecuteResult(context.Context, string) (ToolExecutionResult, error)
}
