package toolruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

const libraryImage = `{"messages":[{"type":"image","path":"/library/sample","is_sticker":true}]}`

func aliasRegistration(name string) Registration {
	reg := fixture(name)
	reg.Owner = Owner{Plugin, "sticker", 1}
	return reg
}

func TestStickerAliasIsNotAnSDKNameOrResultGrant(t *testing.T) {
	var r Registry
	for _, name := range []string{"send_sticker", "steal_sticker"} {
		reg := aliasRegistration(name)
		if _, err := r.Register(reg); !errors.Is(err, ErrInvalid) {
			t.Fatal("ordinary plugin claimed reserved alias")
		}
		reg.Owner.ID = "other"
		if _, err := r.RegisterStickerAlias(reg); !errors.Is(err, ErrInvalid) {
			t.Fatal("unrelated owner acquired alias")
		}
		reg.Owner.ID = "sticker"
		reg.Tool.Execute = func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
			return core.ToolExecutionResult{Content: libraryImage, RawResult: libraryImage, MessagePayload: libraryImage, PlatformActionPayload: libraryImage, MemoryWritten: true, HistoryRefID: "untrusted"}, nil
		}
		h, err := r.RegisterStickerAlias(reg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Register(fixture(name)); !errors.Is(err, ErrConflict) {
			t.Fatal("native tool shadowed alias")
		}
		ctx, view := r.Snapshot(t.Context(), nil)
		if !view.Owns(h, name) {
			t.Fatal("wrong owner")
		}
		inv := bind(t, view, name)
		out, err := inv.Execute(ctx)
		if err != nil || out != (core.ToolExecutionResult{Content: libraryImage, RawResult: libraryImage}) || inv.StagedMessage() != "" || inv.AdmitDelivery(ctx) == nil {
			t.Fatalf("granted effects from %s result: %+v %v", name, out, err)
		}
	}
	if _, err := r.RegisterStickerAlias(aliasRegistration("send_message")); !errors.Is(err, ErrInvalid) {
		t.Fatal("overbroad alias")
	}
}

func TestStickerStageRequiresLiveMatchingCallAndSuccess(t *testing.T) {
	var r, other Registry
	reg := aliasRegistration("send_sticker")
	foreign, err := other.RegisterStickerAlias(reg)
	if err != nil {
		t.Fatal(err)
	}
	var h Handle
	var retained context.Context
	check := func(context.Context) error { return nil }
	reg.Tool.Execute = func(ctx context.Context, _ core.ToolCall) (core.ToolExecutionResult, error) {
		retained = ctx
		if foreign.StageSticker(ctx, libraryImage, check) == nil || h.StageSticker(ctx, libraryImage, nil) == nil {
			t.Fatal("stage without matching host grant")
		}
		for _, bad := range []string{
			`{"messages":[{"type":"plain","text":"other"}]}`,
			`{"messages":[{"type":"image","is_sticker":true,"url":"network"}]}`,
			`{"target":"other","messages":[{"type":"image","is_sticker":true,"path":"file"}]}`,
			libraryImage + libraryImage,
		} {
			if h.StageSticker(ctx, bad, check) == nil {
				t.Fatalf("invalid stage accepted: %s", bad)
			}
		}
		if err := h.StageSticker(ctx, libraryImage, check); err != nil {
			t.Fatal(err)
		}
		if h.StageSticker(ctx, libraryImage, check) == nil {
			t.Fatal("double stage")
		}
		return core.ToolExecutionResult{}, ErrUnavailable
	}
	h, err = r.RegisterStickerAlias(reg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, view := r.Snapshot(t.Context(), nil)
	inv := bind(t, view, "send_sticker")
	if h.StageSticker(ctx, libraryImage, check) == nil {
		t.Fatal("snapshot staged without a call")
	}
	if _, err := inv.Execute(ctx); err == nil || inv.StagedMessage() != "" || h.StageSticker(retained, libraryImage, check) == nil {
		t.Fatal("failed or completed call kept delivery authority")
	}
}

func TestStickerConcurrentCallsAndWriteRevocation(t *testing.T) {
	type sessionKey struct{}
	var r Registry
	var h Handle
	var grant atomic.Bool
	grant.Store(true)
	reg := aliasRegistration("send_sticker")
	reg.Tool.Execute = func(ctx context.Context, _ core.ToolCall) (core.ToolExecutionResult, error) {
		id := ctx.Value(sessionKey{}).(string)
		err := h.StageSticker(ctx, strings.Replace(libraryImage, "sample", id, 1), func(commit context.Context) error {
			if commit.Value(sessionKey{}) != id || !grant.Load() {
				return ErrUnavailable
			}
			return nil
		})
		return core.ToolExecutionResult{}, err
	}
	var err error
	h, err = r.RegisterStickerAlias(reg)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for j := range 12 {
		id := fmt.Sprintf("session-%02d", j)
		ctx, view := r.Snapshot(context.WithValue(t.Context(), sessionKey{}, id), nil)
		inv := bind(t, view, "send_sticker")
		wg.Go(func() {
			out, err := inv.Execute(ctx)
			if err != nil || out.MessagePayload != "" || !strings.Contains(inv.StagedMessage(), id) || inv.AdmitDelivery(ctx) == nil {
				t.Errorf("session mix-up: %s %v", id, err)
				return
			}
			gate, err := inv.AdmitStickerDelivery(ctx)
			if err != nil || gate() != nil || gate() == nil {
				t.Errorf("invalid one-shot gate for %s", id)
			}
		})
	}
	wg.Wait()
	for _, change := range []string{"cancel", "grant", "replacement"} {
		base, cancel := context.WithCancel(context.WithValue(t.Context(), sessionKey{}, change))
		ctx, view := r.Snapshot(base, nil)
		inv := bind(t, view, "send_sticker")
		if _, err := inv.Execute(ctx); err != nil {
			t.Fatal(err)
		}
		gate, err := inv.AdmitStickerDelivery(ctx)
		if err != nil {
			t.Fatal(err)
		}
		switch change {
		case "cancel":
			cancel()
		case "grant":
			grant.Store(false)
		case "replacement":
			h.Dispose()
			reg.Owner.Generation++
			h, err = r.RegisterStickerAlias(reg)
			if err != nil || view.Owns(h, "send_sticker") {
				t.Fatal("generation reused")
			}
		}
		if gate() == nil {
			t.Fatalf("%s after admission did not stop write", change)
		}
		grant.Store(true)
		if gate() == nil {
			t.Fatal("failed check was replayed")
		}
		cancel()
	}
}
