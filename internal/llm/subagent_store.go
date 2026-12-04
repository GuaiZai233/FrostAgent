package llm

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

const (
	// subagentResumeTTL is how long a finished run can be resumed.
	subagentResumeTTL = 30 * time.Minute
	// subagentResumePerSession caps resumable runs kept per session.
	subagentResumePerSession = 4
	// subagentResumeMaxEntries caps resumable runs across all sessions.
	subagentResumeMaxEntries = 128
	// subagentResumeMaxBytes skips storing very large transcripts; such runs
	// are simply not resumable.
	subagentResumeMaxBytes = 512 << 10
)

// subagentSavedRun is a finished subagent transcript kept for resume_run_id.
// It lives only in memory and is lost on restart.
type subagentSavedRun struct {
	runID string
	agent string
	owner string
	// epoch is the session epoch at save time. A session reset changes the
	// epoch, which makes the run unresumable.
	epoch    uint64
	lifetime context.Context // Invalidated even if a removed session's ID and epoch are reused.
	messages []core.ChatMessage
	// notice holds the security warnings raised during the run; they are
	// shown again, outside the transcript, when the run is resumed.
	notice  string
	savedAt time.Time
	session string
	// seq is the save order, assigned under the store lock; "latest" and
	// restore order by it, not by the caller-sampled savedAt.
	seq uint64
	// explicitOnly survives a claim/restore. A newer unsaved run superseded
	// this checkpoint for latest, but its explicit run ID is still valid.
	explicitOnly bool
}

func (run subagentSavedRun) key() subagentRunKey {
	return subagentRunKey{session: run.session, owner: run.owner, agent: run.agent, epoch: run.epoch, lifetime: run.lifetime}
}

func (run subagentSavedRun) validAt(now time.Time) bool {
	return now.Sub(run.savedAt) < subagentResumeTTL && !subagentScopeCanceled(run.lifetime)
}

// subagentRunStore keeps recent subagent transcripts per session. The zero
// value is ready to use.
type subagentRunStore struct {
	mu   sync.Mutex
	runs []subagentSavedRun // oldest first
	// active counts runs per session/owner/agent that have not saved their
	// checkpoint yet.
	active  map[subagentRunKey]int
	nextSeq uint64
	// A checkpoint temporarily absent during resume cannot be marked in runs.
	// Keep the cutoff only until all active runs for that key finish.
	activeCutoff map[subagentRunKey]uint64
}

// Session IDs and numeric epochs can both be reused after deletion. The
// manager creates a distinct cancellation context for each live generation.
// A nil lifetime and zero epoch denote the legacy unmanaged-session scope.
type subagentRunKey struct {
	session, owner, agent string
	epoch                 uint64
	lifetime              context.Context
}

// begin marks a run as active until the returned release is called, which
// must happen after its checkpoint is saved.
func (s *subagentRunStore) begin(key subagentRunKey) (release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.beginLocked(key)
}

type subagentResumeOutcome int

const (
	subagentResumed subagentResumeOutcome = iota
	// subagentResumeBusy: "latest" was asked while a run of the agent was
	// still active, so its checkpoint may not be saved yet.
	subagentResumeBusy
	subagentResumeMissing
)

// resume takes a checkpoint and registers the resumed run as active in one
// step, so two concurrent "latest" requests cannot each take a different run.
func (s *subagentRunStore) resume(key subagentRunKey, runID string, now time.Time) (subagentSavedRun, func(), subagentResumeOutcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if runID == SubagentResumeLatest && s.active[key] > 0 {
		return subagentSavedRun{}, nil, subagentResumeBusy
	}
	run, ok := s.takeLocked(key, runID, now)
	if !ok {
		return subagentSavedRun{}, nil, subagentResumeMissing
	}
	return run, s.beginLocked(key), subagentResumed
}

// markUnsaved records that a newer run of the agent ended without a
// resumable checkpoint, so "latest" no longer selects older saved runs
// (explicit run IDs keep working).
func (s *subagentRunStore) markUnsaved(key subagentRunKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if subagentScopeCanceled(key.lifetime) {
		return
	}
	for i := range s.runs {
		run := &s.runs[i]
		if run.key() == key {
			run.explicitOnly = true
		}
	}
	if s.active[key] > 0 {
		if s.activeCutoff == nil {
			s.activeCutoff = make(map[subagentRunKey]uint64)
		}
		s.activeCutoff[key] = s.nextSeq
	}
}

func (s *subagentRunStore) beginLocked(key subagentRunKey) (release func()) {
	if s.active == nil {
		s.active = make(map[subagentRunKey]int)
	}
	s.active[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.active[key]--; s.active[key] <= 0 {
				delete(s.active, key)
				delete(s.activeCutoff, key)
			}
		})
	}
}

func (s *subagentRunStore) pruneLocked(now time.Time) {
	kept := s.runs[:0]
	for _, run := range s.runs {
		if run.validAt(now) {
			kept = append(kept, run)
		}
	}
	clear(s.runs[len(kept):])
	s.runs = kept
}

// subagentCheckpointFits reports whether a transcript is small enough to be
// stored for a later resume.
func subagentCheckpointFits(messages []core.ChatMessage) bool {
	data, err := json.Marshal(messages)
	return err == nil && len(data) <= subagentResumeMaxBytes
}

// put stores a run and reports whether it can be resumed later.
func (s *subagentRunStore) put(session string, run subagentSavedRun, now time.Time) bool {
	if session == "" || run.runID == "" {
		return false
	}
	if !subagentCheckpointFits(run.messages) {
		return false
	}
	run.session, run.savedAt = session, now
	run.messages = append([]core.ChatMessage(nil), run.messages...)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	if !run.validAt(now) {
		return false
	}
	s.nextSeq++
	run.seq = s.nextSeq
	// Drop an older copy of the same run, then keep the newest runs of this
	// session within the per-session limit, counting the one being added.
	sessionRuns := 0
	kept := make([]subagentSavedRun, 0, len(s.runs)+1)
	for i := len(s.runs) - 1; i >= 0; i-- {
		existing := s.runs[i]
		if existing.session == session {
			if existing.runID == run.runID || sessionRuns+1 >= subagentResumePerSession {
				continue
			}
			sessionRuns++
		}
		kept = append(kept, existing)
	}
	// kept is newest first; restore oldest-first order.
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	if overflow := len(kept) + 1 - subagentResumeMaxEntries; overflow > 0 {
		kept = kept[overflow:]
	}
	s.runs = append(kept, run)
	return true
}

// restore puts a claimed run back unchanged: its save time (and so its place
// in the "latest" order and its expiry) are kept, because the attempt that
// claimed it never used it.
func (s *subagentRunStore) restore(run subagentSavedRun, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	if !run.validAt(now) {
		return false
	}
	if cutoff, ok := s.activeCutoff[run.key()]; ok && run.seq <= cutoff {
		run.explicitOnly = true
	}
	pos := len(s.runs)
	for i, existing := range s.runs {
		if existing.seq > run.seq {
			pos = i
			break
		}
	}
	s.runs = append(s.runs, subagentSavedRun{})
	copy(s.runs[pos+1:], s.runs[pos:])
	s.runs[pos] = run
	// Runs saved while this one was claimed may have used its slot: the
	// oldest give way, as with put.
	for sessionRuns := 0; ; {
		sessionRuns = 0
		oldest := -1
		for i, existing := range s.runs {
			if existing.session == run.session {
				if oldest < 0 {
					oldest = i
				}
				sessionRuns++
			}
		}
		if sessionRuns <= subagentResumePerSession {
			break
		}
		s.runs = append(s.runs[:oldest], s.runs[oldest+1:]...)
	}
	if overflow := len(s.runs) - subagentResumeMaxEntries; overflow > 0 {
		s.runs = s.runs[overflow:]
	}
	for _, existing := range s.runs {
		if existing.session == run.session && existing.runID == run.runID {
			return true
		}
	}
	return false
}

// SubagentResumeLatest as a resume ID selects the most recent saved run of
// the same agent and owner in the session. It lets the main model continue a
// delegation that was interrupted before its run ID was returned.
const SubagentResumeLatest = "latest"

// take removes and returns a run when the session, session epoch, owner and
// agent match. A run can be resumed by one task at a time; it is stored again
// when that task finishes.
func (s *subagentRunStore) take(key subagentRunKey, runID string, now time.Time) (subagentSavedRun, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.takeLocked(key, runID, now)
}

func (s *subagentRunStore) takeLocked(key subagentRunKey, runID string, now time.Time) (subagentSavedRun, bool) {
	s.pruneLocked(now)
	// Newest first, so SubagentResumeLatest picks the most recent match.
	for i := len(s.runs) - 1; i >= 0; i-- {
		run := s.runs[i]
		if run.key() == key && (run.runID == runID || runID == SubagentResumeLatest) {
			if runID == SubagentResumeLatest && run.explicitOnly {
				// A newer run of this agent could not be checkpointed.
				return subagentSavedRun{}, false
			}
			s.runs = append(s.runs[:i], s.runs[i+1:]...)
			return run, true
		}
	}
	return subagentSavedRun{}, false
}
