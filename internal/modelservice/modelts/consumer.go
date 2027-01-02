//go:build plugins

package modelts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
)

// BindDependency is reached only after the ordinary declared-dependency and
// availability checks. One VM dispatch owns one unexported native snapshot.
func BindDependency(_ context.Context, run *pluginlife.Run, name string) (pluginpoc.ExtensionClient, error) {
	if name != modelservice.Name {
		return nil, nil
	}
	return &consumer{models: modelservice.ForRun(run)}, nil
}

type consumer struct {
	models   *modelservice.Client
	snapshot *modelservice.Snapshot
	stream   <-chan streamPart
}

type streamPart struct {
	delta string
	final *core.ChatResponse
	err   error
}

func decodeRequest(value, dst any) bool {
	raw, err := json.Marshal(value)
	if err != nil || value == nil {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(dst) == nil
}

// DecodeChat checks the same public request fields for both ordinary consumers
// and controlled bindings that impose a narrower workload or routing scope.
func DecodeChat(input any) (modelservice.Workload, core.ChatRequest, error) {
	var q wireChatRequest
	if !decodeRequest(input, &q) || q.Workload == "" || q.Request.UsageModule != "" || q.Request.TraceID != "" || q.Request.Model != "" {
		return "", core.ChatRequest{}, pluginlife.ErrOperation
	}
	for _, m := range q.Request.Messages {
		if m.ProviderState != nil {
			return "", core.ChatRequest{}, pluginlife.ErrOperation
		}
	}
	return modelservice.Workload(q.Workload), q.Request, nil
}

func (*consumer) WaitsForProvider(operation string) bool {
	switch operation {
	case "snapshot", "resolve", "chat", "stream", "embed":
		return true
	}
	return false
}

func (*consumer) AllowsLargePayload(operation string) bool {
	return operation == "chat" || operation == "stream" || operation == "embed"
}

func (c *consumer) Call(ctx context.Context, operation string, input any) (any, error) {
	if c.stream != nil {
		if operation != "stream" || input != nil {
			return nil, pluginlife.ErrOperation
		}
		return c.next(ctx)
	}
	if c.snapshot == nil {
		c.snapshot = c.models.Snapshot(ctx)
	}
	ctx = c.models.WithSnapshot(ctx, c.snapshot)
	switch operation {
	case "snapshot":
		if input != nil {
			return nil, pluginlife.ErrOperation
		}
		if c.snapshot.ProviderGeneration() == 0 {
			return nil, pluginlife.ErrRetired
		}
		return map[string]int64{"revision": c.snapshot.CatalogRevision()}, nil
	case "resolve":
		var q wireResolveRequest
		if !decodeRequest(input, &q) || q.Workload == "" {
			return nil, pluginlife.ErrOperation
		}
		target, err := c.snapshot.Resolve(ctx, modelservice.Workload(q.Workload), modelservice.Scope{Platform: q.Platform, GroupID: q.GroupID})
		if err != nil {
			return modelError(err)
		}
		return target, nil
	case "embed":
		var q wireEmbeddingRequest
		if !decodeRequest(input, &q) || len(q.Input) == 0 {
			return nil, pluginlife.ErrOperation
		}
		_, p, err := c.models.EmbeddingSession(ctx, modelservice.Scope{Platform: q.Platform, GroupID: q.GroupID})
		if err != nil {
			return modelError(err)
		}
		out, err := p.Embed(ctx, core.EmbeddingRequest{Input: q.Input})
		if err != nil {
			return modelError(err)
		}
		return out, nil
	case "chat", "stream":
		workload, req, err := DecodeChat(input)
		if err != nil {
			return nil, err
		}
		provider := c.models.Provider(workload, 0)
		if operation == "chat" {
			r, err := provider.Chat(ctx, req)
			if err != nil {
				return modelError(err)
			}
			return publicResponse(r), nil
		}
		// The VM bridge is synchronous. Pull one visible delta per call to
		// avoid VM re-entry or buffering the entire stream. Dispatch exit
		// cancels the request even if the guest stops pulling early.
		parts := make(chan streamPart)
		c.stream = parts
		go func() {
			r, err := provider.Stream(ctx, req, func(live context.Context, text string) error {
				select {
				case parts <- streamPart{delta: text}:
					return nil
				case <-live.Done():
					return live.Err()
				}
			})
			select {
			case parts <- streamPart{final: r, err: err}:
			case <-ctx.Done():
			}
		}()
		return c.next(ctx)
	default:
		return nil, pluginlife.ErrOperation
	}
}

func (c *consumer) next(ctx context.Context) (any, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case part := <-c.stream:
		if part.err != nil || part.final != nil {
			c.stream = nil
			if part.err != nil {
				return modelError(part.err)
			}
			return map[string]any{"response": publicResponse(part.final)}, nil
		}
		return map[string]string{"delta": part.delta}, nil
	}
}

func publicResponse(response *core.ChatResponse) core.ChatResponse {
	out := *response
	out.Message.ProviderState = nil
	return out
}

// Return only stable public classifications. Lifecycle and cancellation errors
// go through the bridge's normal failure handling and cannot be swallowed.
func modelError(err error) (any, error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, pluginlife.ErrRetired) || errors.Is(err, pluginlife.ErrOperation) {
		return nil, err
	}
	status, _ := modelservice.HTTPStatus(err)
	return map[string]any{"error": map[string]any{"status": status, "retryable": modelservice.Retryable(err), "disabled": errors.Is(err, modelservice.ErrDisabled), "input_too_long": modelservice.InputTooLong(err), "no_stream": errors.Is(err, modelservice.ErrNoStream)}}, nil
}
