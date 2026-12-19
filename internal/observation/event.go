// Package observation carries best-effort foreground notifications. It has no
// command, authorization, arbitrary payload or subscriber-to-host reply channel.
package observation

import (
	"strconv"
	"time"

	"github.com/google/uuid"
)

type Kind string

const (
	RunStarted    Kind = "agent.run.started"
	RunCompleted  Kind = "agent.run.completed"
	ToolInvoked   Kind = "tool.invoked"
	ToolCompleted Kind = "tool.completed"
	MessageSent   Kind = "message.sent"
)

// Event is a detached value. RequestID and InvocationID are fresh correlation
// IDs, never session, actor, model call, registration or authorization tokens.
type Event struct {
	ID            string  `json:"id"`
	Type          Kind    `json:"type"`
	InstanceID    string  `json:"instanceId"`
	TimestampMS   int64   `json:"timestampMs"`
	SchemaVersion int     `json:"schemaVersion"`
	RequestID     string  `json:"requestId"`
	Owner         string  `json:"owner"`
	Payload       Payload `json:"payload"`
}

type Payload struct {
	InvocationID string `json:"invocationId,omitempty"`
	// A completion describes the local return, not a successful side effect.
	ReturnedError bool `json:"returnedError,omitempty"`
}

// Publisher is held by the host, never by Feed users. No public API accepts
// an Event, event type, request ID, owner, host context or arbitrary attributes.
type Publisher struct{ bus *Bus }

type Run struct {
	bus *Bus
	id  string
}

func (b *Bus) Publisher() Publisher { return Publisher{b} }

func (p Publisher) StartRun() Run {
	if p.bus == nil {
		return Run{}
	}
	r := Run{p.bus, uuid.NewString()}
	r.emit(RunStarted, "host.agent", Payload{})
	return r
}

func (r Run) Complete(returnedError bool) {
	r.emit(RunCompleted, "host.agent", Payload{ReturnedError: returnedError})
}

func (r Run) StartTool(external bool) func(returnedError bool) {
	if r.bus == nil {
		return func(bool) {}
	}
	owner := "host.builtin"
	if external {
		owner = "host.external"
	}
	id := uuid.NewString()
	r.emit(ToolInvoked, owner, Payload{InvocationID: id})
	return func(returnedError bool) {
		r.emit(ToolCompleted, owner, Payload{InvocationID: id, ReturnedError: returnedError})
	}
}

func (r Run) Sent() { r.emit(MessageSent, "host.messages", Payload{}) }

// DeliveryRef is inert correlation data for final ACKs that arrive after the
// dialogue returns. It carries no publisher, engine, callback or caller values.
type DeliveryRef struct{ generation, request string }

func (r Run) DeliveryRef() DeliveryRef {
	if r.bus == nil {
		return DeliveryRef{}
	}
	return DeliveryRef{r.bus.generation, r.id}
}

func (p Publisher) Confirm(ref DeliveryRef) {
	if p.bus != nil && ref.generation == p.bus.generation && ref.request != "" {
		Run{p.bus, ref.request}.Sent()
	}
}

// Sequence assignment and all offers share a single linearization point. A
// consumer can reject a repeated ID with one high-water mark per generation.
func (r Run) emit(kind Kind, owner string, payload Payload) {
	b := r.bus
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.started || b.closed || b.ctx.Err() != nil || len(b.subs) == 0 {
		return
	}
	b.sequence++
	item := delivery{sequence: b.sequence, event: Event{
		ID: b.generation + ":" + strconv.FormatUint(b.sequence, 10), Type: kind, InstanceID: b.instance,
		TimestampMS: time.Now().UnixMilli(), SchemaVersion: 1, RequestID: r.id, Owner: owner, Payload: payload,
	}}
	// A concurrent replacement must not receive an event already offered to
	// its predecessor. Never queue events for an unpublished candidate.
	var owners map[string]uint64
	for s := range b.subs {
		if r := s.run; r != nil {
			if !r.Active() {
				continue
			}
			if previous := owners[r.ID()]; previous != 0 && previous != r.Generation {
				continue
			}
			if owners == nil {
				owners = make(map[string]uint64)
			}
			owners[r.ID()] = r.Generation
		}
		select {
		case s.queue <- item:
		default:
			s.dropped.Add(1)
		}
	}
}
