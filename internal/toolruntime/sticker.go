package toolruntime

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
)

// RegisterStickerAlias is a separate host assembly operation, never a field
// in an SDK registration. The manager must verify the trusted package and its
// grants first. Normal Register still requires the plugin namespace.
func (r *Registry) RegisterStickerAlias(reg Registration) (Handle, error) {
	e, err := prepareStickerAlias(reg)
	if err != nil {
		return Handle{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registerLocked(e)
}

func prepareStickerAlias(reg Registration) (*entry, error) {
	alias := reg.Tool.Definition.Name
	if reg.Owner.Source != Plugin || reg.Owner.ID != "sticker" || (alias != "send_sticker" && alias != "steal_sticker") {
		return nil, ErrInvalid
	}
	reg.Tool.Definition.Name = "plugin__sticker__" + alias
	e, err := prepare(reg)
	if err != nil {
		return nil, err
	}
	e.name = alias
	return e, nil
}

// HasStickerSender verifies the host is installing a policy for this registry
// and this exact currently registered sender, not a stale/reused alias.
func (r *Registry) HasStickerSender(h Handle) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e := r.entries["send_sticker"]
	return e != nil && e.owner.Source == Plugin && h.registry == r && h.name == e.name && h.id == e.id
}

// Owns pins a policy to the same registration as the model request. It does
// not grant execution or replace Available's live authorization checks.
func (s *Snapshot) Owns(h Handle, name string) bool {
	return s.Has(name) && h.registry == s.registry && h.name == name && s.entries[name].id == h.id
}

type stagedSticker struct {
	payload string
	recheck Check
}

var closedStage stagedSticker

// StageSticker is for the trusted host bridge only. The bridge resolves a
// library ID to the local image and supplies its own live capability check.
// Re-encode only the supported fields; never forward arbitrary JSON, target,
// platform action or decoration options. Execution failure drops the stage.
func (h Handle) StageSticker(ctx context.Context, payload string, recheck Check) error {
	if h.name != "send_sticker" || recheck == nil || h.CheckPluginCall(ctx) != nil {
		return ErrUnavailable
	}
	var image struct {
		Messages []struct {
			Type      string `json:"type"`
			Path      string `json:"path"`
			URL       string `json:"url,omitempty"`
			IsSticker bool   `json:"is_sticker"`
		} `json:"messages"`
	}
	decoder := json.NewDecoder(strings.NewReader(payload))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&image) != nil || !json.Valid([]byte(payload)) || len(image.Messages) != 1 {
		return ErrInvalid
	}
	msg := image.Messages[0]
	if msg.Type != "image" || !msg.IsSticker || strings.TrimSpace(msg.Path) == "" {
		return ErrInvalid
	}
	if err := recheck(ctx); err != nil {
		return err
	}
	data, err := json.Marshal(image)
	if err != nil {
		return err
	}
	call := ctx.Value(pluginCallKey{}).(*pluginCall)
	if call.finished.Load() || !call.sticker.CompareAndSwap(nil, &stagedSticker{string(data), recheck}) {
		return ErrUnavailable
	}
	return nil
}

// StagedMessage is separate from the untrusted executor result. The dispatcher
// must inspect it alongside that result before attempting delivery.
func (i *Invocation) StagedMessage() string {
	if staged := i.sticker.Load(); staged != nil {
		return staged.payload
	}
	return ""
}

// IsStickerSender identifies the actual registration, never a JSON shape.
func (i *Invocation) IsStickerSender() bool {
	return i != nil && i.entry != nil && i.entry.name == "send_sticker"
}

// AdmitStickerDelivery consumes the original call(s) for one checked hook. A
// second, single-use check runs inside the adapter, immediately before write.
// No registry lock spans a grant/resource callback or platform I/O.
func (i *Invocation) AdmitStickerDelivery(ctx context.Context, paired ...*Invocation) (func() error, error) {
	item := i
	if len(paired) > 0 {
		if len(paired) != 1 || i.entry.owner.Source != Builtin || i.entry.name != "send_message" {
			return nil, ErrUnavailable
		}
		item = paired[0]
	}
	if !item.IsStickerSender() {
		return nil, ErrUnavailable
	}
	staged := item.sticker.Load()
	if item.entry.owner.Source != Builtin && staged == nil {
		return nil, ErrUnavailable
	}
	if err := i.admit(ctx, paired); err != nil {
		return nil, err
	}
	if staged != nil {
		if err := staged.recheck(ctx); err != nil {
			return nil, err
		}
	}
	var consumed atomic.Bool
	return func() error {
		if !consumed.CompareAndSwap(false, true) {
			return ErrUnavailable
		}
		if staged != nil {
			if err := staged.recheck(ctx); err != nil {
				return err
			}
		}
		return i.checkDelivery(ctx, paired)
	}, nil
}
