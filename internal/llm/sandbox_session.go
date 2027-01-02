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
	destination  *sandbox.DestinationBackend
	idleFor      time.Duration
	timer        *time.Timer
	timerVersion uint64
	releasing    chan struct{}
}

// SandboxSessionUse keeps the sandbox alive across a turn or detached task.
// A zero value is safe to wait on and finish.
type SandboxSessionUse struct {
	ready   <-chan struct{}
	runtime context.Context
	done    func()
}

func (u SandboxSessionUse) Wait(ctx context.Context) bool {
	if u.ready != nil {
		select {
		case <-u.ready:
		case <-ctx.Done():
			return false
		case <-u.runtime.Done():
			return false
		}
	}
	return ctx.Err() == nil && (u.runtime == nil || u.runtime.Err() == nil)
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
	ctx := e.sandboxLifetime()
	s := &e.sandboxSessions
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return SandboxSessionUse{runtime: ctx}
	}
	if s.sessions == nil {
		s.sessions = make(map[string]*sandboxSession)
		if e.agentRun == nil {
			context.AfterFunc(ctx, s.cancelReleases)
		}
	}
	entry := s.sessions[id]
	if entry == nil {
		entry = &sandboxSession{}
		s.sessions[id] = entry
	}
	if entry.timer != nil {
		entry.timer.Stop()
		entry.timer = nil
	}
	entry.users++
	return SandboxSessionUse{ready: entry.releasing, runtime: ctx, done: func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		entry.users--
		if entry.users == 0 && entry.releasing == nil {
			e.scheduleSandboxReleaseLocked(id, entry)
		}
	}}
}

func (e *Engine) sandboxLifetime() context.Context {
	if e.agentRun != nil {
		return e.agentRun.Context()
	}
	return e.Context()
}

func (e *Engine) reserveRunSandbox(run RunContext) SandboxSessionUse {
	if run.Mock {
		return SandboxSessionUse{}
	}
	return e.ReserveSandboxSession(run.SessionID)
}

// TrackSandboxImport opts an already reserved session into idle release on the
// destination where the attachment was verified or written.
func (e *Engine) TrackSandboxImport(id string, destination *sandbox.DestinationBackend, idleFor time.Duration) {
	s := &e.sandboxSessions
	s.mu.Lock()
	defer s.mu.Unlock()
	// An upload finishing on a retired gateway must not overwrite a record
	// for an import that already completed on the replacement gateway.
	if entry := s.sessions[id]; entry != nil && destination != nil && destination.MatchesCurrentDestination() {
		entry.destination = destination
		entry.idleFor = idleFor
	}
}

func (s *sandboxSessions) cancelReleases() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, entry := range s.sessions {
		if entry.timer != nil {
			entry.timer.Stop()
		}
	}
	clear(s.sessions)
}

func (e *Engine) scheduleSandboxReleaseLocked(id string, entry *sandboxSession) {
	if entry.destination == nil || e.sandboxLifetime().Err() != nil {
		delete(e.sandboxSessions.sessions, id)
		return
	}
	entry.timerVersion++
	version := entry.timerVersion
	entry.timer = time.AfterFunc(entry.idleFor, func() { e.releaseIdleSandbox(id, entry, version) })
}

func (e *Engine) releaseIdleSandbox(id string, entry *sandboxSession, version uint64) {
	runtime, done, ok := e.enterBackground()
	if !ok {
		return
	}
	defer done()
	s := &e.sandboxSessions
	s.mu.Lock()
	// Stop can race a timer callback. Verify this callback still owns the
	// current idle window after taking the same lock as reservations.
	if s.sessions[id] != entry || entry.timer == nil || entry.timerVersion != version {
		s.mu.Unlock()
		return
	}
	entry.timer = nil
	entry.releasing = make(chan struct{})
	destination := entry.destination
	s.mu.Unlock()

	var needsRelease bool
	if !runCanceled(runtime) {
		ctx, cancel := context.WithTimeout(runtime, sandbox.DefaultExecutionTimeout)
		err := destination.Release(ctx, id)
		cancel()
		needsRelease = err != nil && !errors.Is(err, sandbox.ErrSandboxDestinationChanged)
		if needsRelease && !errors.Is(err, sandbox.ErrSandboxDisabled) && runtime.Err() == nil {
			e.Log().Warn(logs.SYSTEM, fmt.Sprintf("释放空闲沙箱会话 %s 失败: %v", id, err))
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	close(entry.releasing)
	entry.releasing = nil
	if !needsRelease || runtime.Err() != nil {
		entry.destination = nil
		if entry.users == 0 {
			delete(s.sessions, id)
		}
	}
	// An unconfirmed release leaves the session eligible, but only a later
	// use finishing can start a new idle window. Do not retry on a timer here.
}
