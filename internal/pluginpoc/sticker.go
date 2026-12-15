//go:build plugins

package pluginpoc

import (
	"context"
	"slices"
	"strconv"
	"sync"

	"github.com/GuaiZai233/FrostAgent/internal/plugins"
)

// StickerVM is one serialized instance of the pinned business package. The
// caller supplies a fresh, invocation-bound bridge; policy calls have none.
// Network lookups, storage commits and platform delivery happen outside JS.
type StickerVM struct {
	*resourceMonitor
	vm     *vm
	gate   chan struct{}
	life   context.Context
	cancel context.CancelFunc
	next   uint64
	once   sync.Once
	err    error
}

type StickerBridge func(context.Context, string, string) (string, error)

func OpenSticker(ctx context.Context, pkg plugins.Verified, grants []string) (*StickerVM, string, error) {
	if pkg.ID() != plugins.Sticker || !slices.Equal(grants, pkg.Permissions()) {
		return nil, "", ErrDenied
	}
	v, err := newVM(ctx, pkg.Script()+"\nP8.dispatch;")
	if err != nil {
		return nil, "", err
	}
	life, cancel := context.WithCancel(context.Background())
	s := &StickerVM{resourceMonitor: v.resourceMonitor, vm: v, gate: make(chan struct{}, 1), life: life, cancel: cancel}
	start, err := s.call(ctx, "start", "", nil)
	if err != nil {
		cancel()
		return nil, "", err
	}
	return s, start, nil
}

func (s *StickerVM) Call(ctx context.Context, method, payload string, bridge StickerBridge) (string, error) {
	switch method {
	case "invoke":
		if bridge == nil {
			return "", ErrDenied
		}
	case "observe", "policy", "collected":
		if bridge != nil {
			return "", ErrDenied
		}
	default:
		return "", ErrInvalid
	}
	return s.call(ctx, method, payload, bridge)
}

func (s *StickerVM) call(ctx context.Context, method, payload string, bridge StickerBridge) (string, error) {
	if len(payload) > 96<<10 {
		return "", ErrQuota
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-s.life.Done():
		return "", ErrDenied
	case s.gate <- struct{}{}:
	}
	defer func() { <-s.gate }()
	if s.life.Err() != nil {
		return "", ErrDenied
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.life, cancel)
	defer stop()
	s.next++
	req := request{1, strconv.FormatUint(s.next, 10), method, payload}
	var serve service
	var rejected error
	if bridge != nil {
		serve = func(ctx context.Context, r request) (string, error) {
			if s.life.Err() != nil || rejected != nil {
				return "", ErrDenied
			}
			data, err := bridge(ctx, r.Method, r.Payload)
			rejected = err
			return data, err
		}
	}
	// A confirmation may return 32 KiB of JSON inside the string envelope.
	// Native requests keep the original P6 limits, including the 4 KiB payload.
	out, err := s.vm.callBounded(ctx, req, serve, 256<<10, 32<<10)
	if rejected != nil {
		// A denied call is not a VM failure, even if the SDK rejects its Promise.
		return "", rejected
	}
	return out, err
}

func (s *StickerVM) Close() error {
	s.once.Do(func() {
		s.cancel()
		s.gate <- struct{}{}
		defer func() { <-s.gate }()
		data, err := s.vm.call(context.Background(), request{1, "stop", "stop", ""}, nil)
		s.vm = nil
		if err != nil || data != "disposed" {
			s.err = ErrRuntime
		}
	})
	return s.err
}
