//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/sticker"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

// initialize runs before publication. Reverse connections can arrive before
// StartBackground and must never see Go tools in an opted-in instance.
func (p *pluginSet) initialize(r *Runtime) {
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

// changeSticker is serialized by the same operation/instance locks as P7.
// A durable opt-in precedes activation: a failed VM must not wake the Go path
// on restart. Only a confirmed rollback returns to that path.
func (p *pluginSet) changeSticker(ctx context.Context, r *Runtime, next plugins.Entry, cmd plugins.Command) error {
	if cmd.Action == "install" || cmd.Action == "upgrade" {
		if err := pluginCache(p.dir, cmd.ID, false); err != nil {
			return err
		}
	}
	p.retireSticker()
	if err := next.Save(ctx, p.db, p.instance); err != nil {
		p.failures[cmd.ID] = "sticker update failed; reload and retry"
		return err
	}
	if cmd.Action == "uninstall" && pluginCache(p.dir, cmd.ID, true) != nil {
		p.failures[cmd.ID] = "cache cleanup failed"
	}
	if r == nil || p.stopped || r.Scope.Context().Err() != nil {
		return nil
	}
	switch cmd.Action {
	case "enable":
		disableStickers(r)
		p.activateSticker(ctx, r, next)
	case "rollback":
		if err := r.Engine.RestoreGoStickerProvider(); err != nil {
			p.failures[cmd.ID] = "Go sticker registration failed"
			return err
		}
		r.assembly.services.stickers.stealer.SetPolicy(nil)
	}
	return nil
}

// One immutable full-instance grant owns two handles, one JS VM and the
// collection callbacks. Never wait for the VM or an adapter under commitMu.
type stickerHost struct {
	set         *pluginSet
	runtime     *Runtime
	entry       plugins.Entry
	resolve     func(context.Context) (llm.RunContext, bool)
	vm          *pluginpoc.StickerVM
	send, steal toolruntime.Handle
	collection  *sticker.CollectionPolicy
	active      atomic.Bool
	commitMu    sync.Mutex
	life        context.Context
	cancel      context.CancelFunc
}

func (p *pluginSet) retireSticker() {
	h := p.sticker
	if h == nil {
		return
	}
	p.sticker = nil
	h.revoke()
	disableStickers(h.runtime)
	h.send.Dispose()
	h.steal.Dispose()
	if h.vm.Close() != nil {
		p.failures[plugins.Sticker] = "sticker disposal failed"
	}
}

func (h *stickerHost) revoke() {
	h.commitMu.Lock()
	defer h.commitMu.Unlock()
	h.active.Store(false)
	h.cancel()
}

func (h *stickerHost) valid() bool {
	return h.active.Load() && h.life.Err() == nil
}

func (h *stickerHost) commit(fn func() error) error {
	h.commitMu.Lock()
	defer h.commitMu.Unlock()
	if !h.valid() {
		return pluginpoc.ErrDenied
	}
	return fn()
}

func (p *pluginSet) activateSticker(ctx context.Context, r *Runtime, entry plugins.Entry) {
	pkg, err := entry.Activation()
	s := entry.Status()
	if err != nil || !s.AllSessions || s.StickerMode != plugins.PluginMode || pluginCache(p.dir, plugins.Sticker, false) != nil {
		p.failures[plugins.Sticker] = "sticker activation unavailable"
		return
	}
	vm, raw, err := pluginpoc.OpenSticker(ctx, pkg, s.Grants)
	if err != nil {
		p.failures[plugins.Sticker] = "sticker runtime unavailable"
		return
	}
	registry, resolve := r.Engine.StickerPluginHost()
	life, cancel := context.WithCancel(r.Scope.Context())
	h := &stickerHost{set: p, runtime: r, resolve: resolve, vm: vm, entry: entry, life: life, cancel: cancel}
	p.sticker = h
	if err := h.register(registry, raw); err != nil {
		p.retireSticker()
		p.failures[plugins.Sticker] = "sticker registration failed"
		return
	}
	h.active.Store(true)
	r.assembly.services.stickers.stealer.SetPolicy(h.collection)
}

func (h *stickerHost) register(registry *toolruntime.Registry, raw string) error {
	var start struct {
		Tools           []core.Tool `json:"tools"`
		Guidance        string      `json:"guidance"`
		ResumeSummaries bool        `json:"resumeSummaries"`
	}
	if registry == nil || json.Unmarshal([]byte(raw), &start) != nil || len(start.Tools) != 2 || start.Tools[0].Name == start.Tools[1].Name || start.Guidance == "" {
		return pluginpoc.ErrInvalid
	}
	owner := toolruntime.Owner{Source: toolruntime.Plugin, ID: plugins.Sticker, Generation: pluginGeneration.Add(1)}
	h.collection = &sticker.CollectionPolicy{Auto: h.observe, Commit: h.commit, ResumeSummaries: start.ResumeSummaries}
	for _, tool := range start.Tools {
		var dst *toolruntime.Handle
		switch tool.Name {
		case "send_sticker":
			dst = &h.send
		case "steal_sticker":
			dst = &h.steal
		default:
			return pluginpoc.ErrInvalid
		}
		handle, err := registry.RegisterStickerAlias(toolruntime.Registration{
			Owner: owner,
			Tool:  core.ToolBinding{Definition: tool, Execute: h.execute},
			Check: func(ctx context.Context) error { return h.check(ctx, tool.Name) },
		})
		if err != nil {
			return err
		}
		*dst = handle
	}
	return h.runtime.Engine.EnableStickerPlugin(h.send, start.Guidance, h.policy)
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

func (h *stickerHost) call(ctx context.Context, method string, input any, bridge pluginpoc.StickerBridge) (string, error) {
	if !h.valid() {
		return "", pluginpoc.ErrDenied
	}
	data, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	out, err := h.vm.Call(ctx, method, string(data), bridge)
	if errors.Is(err, pluginpoc.ErrRuntime) || (errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil) {
		// Do not re-enter Engine policy disposal on its own callback stack.
		h.revoke()
		h.runtime.Scope.Go(func() {
			p := h.set
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.sticker == h {
				p.retireSticker()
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
