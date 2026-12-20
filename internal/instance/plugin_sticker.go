//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// initialize runs before publication. Reverse connections can arrive before
// StartBackground and must never see Go tools in an opted-in instance.
func (p *pluginSet) initialize(r *Runtime) {
	p.runtime = r
	p.lifecycle = r.assembly.lifecycle
	entries, err := plugins.Read(context.Background(), p.db, p.instance)
	if err == nil {
		for _, e := range entries {
			if s := e.Status(); s.ID == plugins.Sticker && s.StickerMode == plugins.GoMode {
				return
			}
		}
	} else {
		p.failures[plugins.Sticker] = "sticker provider mode unavailable"
	}
	disableStickers(r)
}

func disableStickers(r *Runtime) {
	r.Engine.DisableStickerProvider()
	r.assembly.services.stickers.stealer.SetPolicy(&sticker.CollectionPolicy{})
}

// The opt-in is already durable when the Go provider is disabled. A failed
// activation stays opted in. Only an explicit, saved rollback restores Go.
func (p *pluginSet) applyStickerMode(ctx context.Context, r *Runtime, next *plugins.Entry, action string) error {
	switch action {
	case "enable":
		disableStickers(r)
		if failure, err := p.activate(ctx, r, next, nil); err != nil {
			p.failures[plugins.Sticker] = failure
		}
	case "rollback":
		if err := r.Engine.RestoreGoStickerProvider(); err != nil {
			p.failures[plugins.Sticker] = "Go sticker registration failed"
			return err
		}
		r.assembly.services.stickers.stealer.SetPolicy(nil)
	}
	return nil
}

// One immutable full-instance grant owns two handles and the collection
// callbacks. Never wait for the session or an adapter under commitMu.
type stickerHost struct {
	set         *pluginSet
	runtime     *Runtime
	entry       plugins.Entry
	resolve     func(context.Context) (llm.RunContext, bool)
	session     *pluginpoc.Session
	send, steal toolruntime.Handle
	collection  *sticker.CollectionPolicy
	active      atomic.Bool
	commitMu    sync.Mutex
	life        context.Context
	cancel      context.CancelFunc
}

func (h *stickerHost) deactivate() {
	h.revoke()
	disableStickers(h.runtime)
}

func (h *stickerHost) Resources() *pluginpoc.Resources {
	return h.session.Resources()
}

// Generation cleanup only disposes its own handles. The provider slot may
// already belong to the successor, including after an unsuccessful candidate.
func (h *stickerHost) UnregisterTools() {
	h.send.Dispose()
	h.steal.Dispose()
}

func (h *stickerHost) Close() error {
	h.cancel()
	h.UnregisterTools()
	return h.session.Close()
}

func (h *stickerHost) revoke() {
	h.commitMu.Lock()
	defer h.commitMu.Unlock()
	h.active.Store(false)
	h.cancel()
}

func (h *stickerHost) admitted() bool {
	return h.active.Load()
}

func (h *stickerHost) valid() bool {
	return h.admitted() && h.life.Err() == nil
}

func (h *stickerHost) commit(fn func() error) error {
	h.commitMu.Lock()
	defer h.commitMu.Unlock()
	if !h.valid() {
		return pluginpoc.ErrDenied
	}
	return fn()
}

type stickerCandidate struct {
	*stickerHost
	group    *toolruntime.PluginGroup
	guidance string
}

func (p *pluginSet) prepareSticker(ctx context.Context, r *Runtime, entry plugins.Entry, pkg plugins.Verified, run *pluginlife.Run) (*stickerCandidate, error) {
	s := entry.Status()
	if pkg.ID() != plugins.Sticker || !s.AllSessions || s.StickerMode != plugins.PluginMode || !slices.Equal(s.Grants, pkg.Permissions()) {
		return nil, errors.New("sticker activation unavailable")
	}
	session, declaration, err := pluginpoc.OpenVerified(ctx, pkg, s.Grants)
	if err != nil {
		return nil, errors.New("sticker runtime unavailable")
	}
	registry, resolve := r.Engine.StickerPluginHost()
	life, cancel := context.WithCancel(run.Context())
	h := &stickerHost{set: p, runtime: r, resolve: resolve, session: session, entry: entry, life: life, cancel: cancel}
	candidate := &stickerCandidate{stickerHost: h}
	if err := candidate.prepare(registry, declaration, run.Generation); err != nil {
		if h.Close() != nil {
			return nil, errors.New("sticker disposal failed")
		}
		return nil, errors.New("sticker registration failed")
	}
	return candidate, nil
}

func (c *stickerCandidate) prepare(registry *toolruntime.Registry, declaration pluginpoc.Declaration, generation uint64) error {
	h := c.stickerHost
	var metadata struct {
		Guidance        string `json:"guidance"`
		ResumeSummaries *bool  `json:"resumeSummaries"`
	}
	tools, subscriptions := declaration.Tools, declaration.Subscriptions
	if registry == nil || len(tools) != 2 || len(subscriptions) != 3 ||
		!slices.Contains(subscriptions, "policy") || !slices.Contains(subscriptions, "observe") || !slices.Contains(subscriptions, "collected") ||
		jsonv2.Unmarshal(declaration.Metadata, &metadata, jsonv2.RejectUnknownMembers(true)) != nil ||
		metadata.Guidance == "" || len(metadata.Guidance) > 64<<10 || metadata.ResumeSummaries == nil {
		return pluginpoc.ErrInvalid
	}
	owner := toolruntime.Owner{Source: toolruntime.Plugin, ID: plugins.Sticker, Generation: generation}
	h.collection = &sticker.CollectionPolicy{Auto: h.observe, Commit: h.commit, ResumeSummaries: *metadata.ResumeSummaries}
	reg := func(tool core.Tool) toolruntime.Registration {
		return toolruntime.Registration{
			Owner: owner,
			Tool:  core.ToolBinding{Definition: tool, Execute: h.execute},
			Check: func(ctx context.Context) error { return h.check(ctx, tool.Name) },
		}
	}
	group, err := registry.PrepareSticker(reg(tools[0]), reg(tools[1]))
	if err != nil {
		return err
	}
	c.group, c.guidance = group, metadata.Guidance
	h.send, h.steal = group.Handle("send_sticker"), group.Handle("steal_sticker")
	return nil
}

// Called with the set lock. Match collection commits' lock order: host
// admission -> collection -> policy -> registry. The old admission gate is
// acquired before the lifecycle graph lock; the final swap stays nonblocking.
// Neither JS nor disposal runs inside publication.
func (c *stickerCandidate) preparePublish(ctx context.Context, prior pluginRuntime) (func(), func(context.Context) (pluginRuntime, error), error) {
	h := c.stickerHost
	var old *stickerHost
	var previous []toolruntime.Handle
	var collection *sticker.CollectionPolicy
	if prior != nil {
		var ok bool
		old, ok = prior.(*stickerHost)
		if !ok {
			return nil, nil, pluginpoc.ErrDenied
		}
		old.commitMu.Lock()
		if !old.valid() || ctx.Err() != nil {
			old.commitMu.Unlock()
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			return nil, nil, pluginpoc.ErrDenied
		}
		previous = []toolruntime.Handle{old.send, old.steal}
		collection = old.collection
	} else if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var once sync.Once
	release := func() {
		if old != nil {
			once.Do(old.commitMu.Unlock)
		}
	}
	commit := func(ctx context.Context) (pluginRuntime, error) {
		stealer := h.runtime.assembly.services.stickers.stealer
		err := stealer.PublishPolicy(collection, h.collection, func() error {
			return h.runtime.Engine.PublishStickerPlugin(ctx, c.group, previous, c.guidance, h.policy, func() {
				if old != nil {
					old.active.Store(false)
				}
				h.active.Store(true)
			})
		})
		if err != nil {
			return nil, err
		}
		return h, nil
	}
	return release, commit, nil
}

func (h *stickerHost) check(ctx context.Context, name string) error {
	if !h.valid() || ctx.Err() != nil || !h.runtime.Engine.ToolEnabled(name) {
		return toolruntime.ErrUnavailable
	}
	run, ok := h.resolve(ctx)
	if !ok || run.ActorUserID == "" || run.AdapterID != "onebot" || !h.entry.Allows(run.SessionID) {
		return toolruntime.ErrUnavailable
	}
	return nil
}

func (h *stickerHost) call(ctx context.Context, method string, input any, bridge pluginpoc.Bridge) (string, error) {
	if !h.valid() {
		return "", pluginpoc.ErrDenied
	}
	data, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	out, err := h.session.Call(ctx, method, string(data), bridge)
	if errors.Is(err, pluginpoc.ErrRuntime) || (errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil) {
		// Do not re-enter Engine policy disposal on its own callback stack.
		h.revoke()
		h.runtime.Scope.Go(func() {
			p := h.set
			p.mu.Lock()
			defer p.mu.Unlock()
			if live := p.live[plugins.Sticker]; live != nil && live.pluginRuntime == h {
				h.deactivate()
				live.run.Fail(err)
				p.failures[plugins.Sticker] = "sticker runtime failed"
			}
		})
	}
	if err == nil && !h.valid() {
		return "", pluginpoc.ErrDenied
	}
	return out, err
}

func (h *stickerHost) policy(ctx context.Context, event llm.PolicyEvent) (decision llm.PolicyDecision, err error) {
	out, err := h.call(ctx, "policy", event, nil)
	if err == nil {
		err = json.Unmarshal([]byte(out), &decision)
	}
	return decision, err
}

func (h *stickerHost) observe(ctx context.Context, sessionID string) (decision sticker.CollectionDecision, err error) {
	if !h.entry.Allows(sessionID) {
		return decision, pluginpoc.ErrDenied
	}
	out, err := h.call(ctx, "observe", map[string]float64{"sample": rand.Float64()}, nil)
	if err == nil {
		err = json.Unmarshal([]byte(out), &decision)
	}
	return decision, err
}
