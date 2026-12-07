package llm

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
)

type sandboxSessions struct {
	mu       sync.Mutex
	sessions map[string]*sandboxSession
}

type sandboxSession struct {
	users        int
	idleFor      time.Duration
	timer        *time.Timer
	timerVersion uint64
	stopOnCancel func() bool
	releasing    chan struct{}
}

// SandboxSessionUse keeps the sandbox alive across a turn or detached task.
// A zero value is safe to wait on and finish.
type SandboxSessionUse struct {
	ready <-chan struct{}
	done  func()
}

func (u SandboxSessionUse) Wait(ctx context.Context) bool {
	if u.ready != nil {
		select {
		case <-u.ready:
		case <-ctx.Done():
			return false
		}
	}
	return ctx.Err() == nil
}

func (u SandboxSessionUse) Done() {
	if u.done != nil {
		u.done()
	}
}

// ReserveSandboxSession registers interest without blocking the OneBot reader.
// The caller must Wait before using the sandbox and call Done exactly once.
func (e *Engine) ReserveSandboxSession(id string) SandboxSessionUse {
	if e == nil || e.SandboxBackend == nil || id == "" {
		return SandboxSessionUse{}
	}
	s := &e.sandboxSessions
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.sessions[id]
	if entry == nil {
		if s.sessions == nil {
			s.sessions = make(map[string]*sandboxSession)
		}
		entry = &sandboxSession{}
		s.sessions[id] = entry
	}
	if entry.timer != nil {
		entry.timer.Stop()
		entry.stopOnCancel()
		entry.timer = nil
	}
	entry.users++
	return SandboxSessionUse{ready: entry.releasing, done: func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		entry.users--
		if entry.users == 0 && entry.releasing == nil {
			e.scheduleSandboxReleaseLocked(id, entry)
		}
	}}
}

func (e *Engine) reserveRunSandbox(run RunContext) SandboxSessionUse {
	if run.Mock {
		return SandboxSessionUse{}
	}
	return e.ReserveSandboxSession(run.SessionID)
}

// TrackSandboxImport opts an already reserved session into idle release.
func (e *Engine) TrackSandboxImport(id string, idleFor time.Duration) {
	s := &e.sandboxSessions
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry := s.sessions[id]; entry != nil {
		entry.idleFor = idleFor
	}
}

func (e *Engine) scheduleSandboxReleaseLocked(id string, entry *sandboxSession) {
	ctx := e.Context()
	if entry.idleFor == 0 || ctx.Err() != nil {
		delete(e.sandboxSessions.sessions, id)
		return
	}
	entry.timerVersion++
	version := entry.timerVersion
	timer := time.AfterFunc(entry.idleFor, func() { e.releaseIdleSandbox(id, entry, version) })
	entry.timer = timer
	entry.stopOnCancel = context.AfterFunc(ctx, func() { timer.Stop() })
}

func (e *Engine) releaseIdleSandbox(id string, entry *sandboxSession, version uint64) {
	s := &e.sandboxSessions
	s.mu.Lock()
	// Stop can race a timer callback. Verify this callback still owns the
	// current idle window after taking the same lock as reservations.
	if entry.timer == nil || entry.timerVersion != version {
		s.mu.Unlock()
		return
	}
	entry.stopOnCancel()
	entry.timer = nil
	entry.releasing = make(chan struct{})
	s.mu.Unlock()

	done, ok := e.Enter()
	if ok {
		defer done()
		ctx, cancel := context.WithTimeout(e.Context(), sandbox.DefaultExecutionTimeout)
		err := e.SandboxBackend.Release(ctx, id)
		cancel()
		if err != nil && !errors.Is(err, sandbox.ErrSandboxDisabled) && e.Context().Err() == nil {
			e.Log().Warn(logs.SYSTEM, fmt.Sprintf("释放空闲沙箱会话 %s 失败: %v", id, err))
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	close(entry.releasing)
	entry.releasing = nil
	entry.idleFor = 0
	if entry.users == 0 {
		delete(s.sessions, id)
	}
}
