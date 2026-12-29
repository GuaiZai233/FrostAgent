package modelservice

import (
	"context"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// LegacyConsumer bridges components whose lifetime is still the whole instance.
// Only new requests follow the published dependency. Snapshots keep the exact
// service and consumer run they entered, including across a disable/enable.
func LegacyConsumer(version string, client *Client) pluginlife.Definition {
	return pluginlife.Definition{
		ID: "model-consumers", Version: version, Source: pluginlife.Native,
		RequiresServices: []string{Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			if client == nil {
				return pluginlife.ErrOperation
			}
			if err := run.Own(func() error {
				client.run.CompareAndSwap(run, nil)
				return nil
			}); err != nil {
				return err
			}
			return run.Stage(func(_ context.Context, _ *pluginlife.Run) error {
				client.run.Store(run)
				return nil
			}, nil)
		},
	}
}

func (s *Snapshot) IsUnavailable(ctx context.Context, w Workload, scope Scope) bool {
	_, err := s.Resolve(ctx, w, scope)
	return err != nil
}

// These bindings preserve the existing component timeouts without requiring
// the runtime host to know the set of workloads or any model names.
func (c *Client) Dialogue(timeout time.Duration) *Provider {
	return c.Provider(WorkloadDialogue, timeout)
}
func (c *Client) Subagent() *Provider      { return c.Provider(WorkloadSubagent, 120*time.Second) }
func (c *Client) Vision() *Provider        { return c.Provider(WorkloadVision, 120*time.Second) }
func (c *Client) Media() *Provider         { return c.Provider(WorkloadMedia, 180*time.Second) }
func (c *Client) MemoryExtract() *Provider { return c.Provider(WorkloadMemoryExtract, 120*time.Second) }
func (c *Client) GroupCompact() *Provider  { return c.Provider(WorkloadGroupCompact, 120*time.Second) }
func (c *Client) Reflection(timeout time.Duration) *Provider {
	return c.Provider(WorkloadReflection, timeout)
}

func (c *Client) CheckEmbedding(ctx context.Context) error {
	_, err := c.Snapshot(ctx).Resolve(ctx, WorkloadEmbedding, Scope{})
	return err
}

func (c *Client) MemoryChat(ctx context.Context, route core.RouteContext, req core.ChatRequest) (*core.ChatResponse, error) {
	req.Route = route
	return c.Provider(WorkloadReflection, 120*time.Second).Chat(ctx, req)
}
