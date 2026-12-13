// Package runtimescope owns the work admitted during one instance activation.
package runtimescope

import (
	"context"
	"github.com/GuaiZai233/FrostAgent/internal/envinject"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
)

type Scope struct {
	Config     *instanceconfig.Store
	Global     *instanceconfig.Store
	Logger     *logs.Store
	instanceID string
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	stopped    bool
	wg         sync.WaitGroup
}

func New(config, global *instanceconfig.Store, logger *logs.Store) *Scope {
	ctx, cancel := context.WithCancel(context.Background())
	return &Scope{Config: config, Global: global, Logger: logger, ctx: ctx, cancel: cancel}
}
func (s *Scope) InstanceID() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.instanceID != "" {
		return s.instanceID
	}
	if s.Config != nil {
		return s.Config.Get("INSTANCE_ID")
	}
	return ""
}

func (s *Scope) SetInstanceID(id string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.instanceID = id
	s.mu.Unlock()
}

// Lifetime carries cancellation only, without the privileged Scope value.
// Use it as the parent of work that must not inherit runtime capabilities.
func (s *Scope) Lifetime() context.Context {
	if s == nil {
		return context.Background()
	}
	return s.ctx
}

func (s *Scope) Context() context.Context {
	if s == nil {
		return context.Background()
	}
	return WithContext(s.ctx, s)
}

func (s *Scope) BotLoopRevision() uint64 {
	if s == nil || s.Config == nil {
		return 0
	}
	return s.Config.BotLoopRevision()
}

func (s *Scope) Getenv(k string) string {
	if s == nil {
		return os.Getenv(k)
	}
	if instanceconfig.GlobalKeys[k] {
		if s.Global == nil {
			return ""
		}
		return s.Global.Get(k)
	}
	if instanceconfig.SharedKeys[k] {
		if s.Config != nil {
			if v := s.Config.Get(k); strings.TrimSpace(v) != "" {
				return v
			}
		}
		if s.Global != nil {
			if v := s.Global.Get(k); strings.TrimSpace(v) != "" {
				return v
			}
		}
		if (s.Config != nil && s.Config.IsDatabase()) || (s.Global != nil && s.Global.IsDatabase()) {
			return ""
		}
		return os.Getenv(k)
	}
	if s.Config == nil {
		return ""
	}
	return s.instanceValue(k, s.Config.Get(k))
}

// TryReadInstanceSettings reads instance-only settings together without waiting
// for a settings writer. The callback must not block or retain the getter.
func (s *Scope) TryReadInstanceSettings(read func(get func(string) string) bool) bool {
	if s == nil || s.Config == nil {
		return read(s.Getenv)
	}
	return s.Config.TryRead(func(get func(string) string) bool {
		return read(func(k string) string { return s.instanceValue(k, get(k)) })
	})
}

func (s *Scope) instanceValue(k, value string) string {
	if value == "" && s.Config.IsDatabase() {
		if injected, ok := envinject.LookupApplied(k); ok {
			return injected
		}
	}
	return value
}
func (s *Scope) Log() *logs.Store {
	if s == nil || s.Logger == nil {
		return logs.General
	}
	return s.Logger
}

// Enter must happen before starting work; cancellation prevents any future admission.
func (s *Scope) Enter() (func(), bool) {
	if s == nil {
		return func() {}, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return func() {}, false
	}
	s.wg.Add(1)
	return s.wg.Done, true
}
func (s *Scope) Go(fn func()) bool {
	done, ok := s.Enter()
	if !ok {
		return false
	}
	go func() { defer done(); fn() }()
	return true
}
func (s *Scope) Cancel() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.stopped = true
	s.cancel()
	s.mu.Unlock()
}
func (s *Scope) Wait() {
	if s != nil {
		s.wg.Wait()
	}
}

func First(scopes []*Scope) *Scope {
	if len(scopes) > 0 {
		return scopes[0]
	}
	return nil
}

type contextKey struct{}

func WithContext(ctx context.Context, s *Scope) context.Context {
	return context.WithValue(ctx, contextKey{}, s)
}
func FromContext(ctx context.Context) *Scope {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(contextKey{}).(*Scope)
	return s
}

func (s *Scope) LookupEnv(k string) (string, bool) {
	if s == nil {
		return os.LookupEnv(k)
	}
	if instanceconfig.GlobalKeys[k] {
		if s.Global == nil {
			return "", false
		}
		v, ok := s.Global.Snapshot()[k]
		return v, ok
	}
	if instanceconfig.SharedKeys[k] {
		if s.Config != nil {
			if v, ok := s.Config.Snapshot()[k]; ok && strings.TrimSpace(v) != "" {
				return v, true
			}
		}
		if s.Global != nil {
			if v, ok := s.Global.Snapshot()[k]; ok && strings.TrimSpace(v) != "" {
				return v, true
			}
		}
		if (s.Config != nil && s.Config.IsDatabase()) || (s.Global != nil && s.Global.IsDatabase()) {
			return "", false
		}
		return os.LookupEnv(k)
	}
	if s.Config == nil {
		return "", false
	}
	v, ok := s.Config.Snapshot()[k]
	if !ok && s.Config.IsDatabase() {
		if injected, exists := envinject.LookupApplied(k); exists {
			return injected, true
		}
	}
	return v, ok
}
func (s *Scope) CheckOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	for _, v := range strings.Split(s.Getenv("WS_ALLOWED_ORIGINS"), ",") {
		if strings.TrimSpace(v) == origin {
			return true
		}
	}
	return false
}
