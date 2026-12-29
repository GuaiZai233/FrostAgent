// Package modelservice is the business contract for the public model service.
// Neither the lifecycle manager nor callers need to know the provider's ID,
// endpoint, credential storage or upstream protocol.
package modelservice

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

const Name = "model"

type Workload string

const (
	WorkloadDialogue      Workload = "dialogue"
	WorkloadSubagent      Workload = "subagent"
	WorkloadVision        Workload = "vision"
	WorkloadMedia         Workload = "media"
	WorkloadReflection    Workload = "reflection"
	WorkloadMemoryExtract Workload = "memory_extract"
	WorkloadGroupCompact  Workload = "group_compact"
	WorkloadEmbedding     Workload = "embedding"
)

type BindingMode string

const (
	BindingModel          BindingMode = "model"
	BindingDisabled       BindingMode = "disabled"
	BindingFollowDialogue BindingMode = "follow_dialogue"
)

var (
	ErrDisabled     = errors.New("model workload is disabled")
	ErrInputTooLong = errors.New("memory input exceeds model window")
	ErrNoStream     = errors.New("model does not support streaming")
)

type Scope struct {
	Platform string
	GroupID  string
}

func (s Scope) Normalized() Scope {
	return Scope{Platform: strings.ToLower(strings.TrimSpace(s.Platform)), GroupID: strings.TrimSpace(s.GroupID)}
}

// Target is the effective selection, not the provider's configuration. Mode
// preserves the distinction between a dedicated model and inline attachments.
// EmbeddingFingerprint identifies the vector space, not a credential revision.
type Target struct {
	Mode                 BindingMode
	ModelID              string
	ModelDisplayName     string
	UpstreamModel        string
	MaxInputTokens       int
	Capabilities         []string
	InlineMedia          bool
	Streaming            bool
	EmbeddingFingerprint string
}

func (t Target) DisplayNameOrUpstream() string {
	if t.ModelDisplayName != "" {
		return t.ModelDisplayName
	}
	return t.UpstreamModel
}

func (t Target) HasCapability(capability string) bool {
	want := strings.ToLower(strings.TrimSpace(capability))
	if want == "" {
		return false
	}
	for _, value := range t.Capabilities {
		if strings.ToLower(strings.TrimSpace(value)) == want {
			return true
		}
	}
	return false
}

// Session belongs to the provider. Capture once per turn (or indexing pass),
// including any routing and credential state. Consumers never receive this
// interface: each operation must re-enter the same live service generations.
// A non-nil emit requests synchronous incremental visible text. Pass the live
// operation context so a shorter provider deadline or revocation stops blocked
// callbacks. Only the final response authorizes tool calls and reports usage.
type Session interface {
	CatalogRevision() int64
	Resolve(context.Context, Workload, Scope) (Target, error)
	Chat(ctx context.Context, workload Workload, req core.ChatRequest, timeout time.Duration, emit func(context.Context, string) error) (*core.ChatResponse, error)
	Embed(context.Context, core.EmbeddingRequest) (*core.EmbeddingResponse, error)
}
