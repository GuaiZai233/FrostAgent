package llm

import (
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
	messages []core.ChatMessage
	savedAt  time.Time
	session  string
}

// subagentRunStore keeps recent subagent transcripts per session. The zero
// value is ready to use.
type subagentRunStore struct {
	mu   sync.Mutex
	runs []subagentSavedRun // oldest first
}

func (s *subagentRunStore) pruneLocked(now time.Time) {
	kept := s.runs[:0]
	for _, run := range s.runs {
		if now.Sub(run.savedAt) < subagentResumeTTL {
			kept = append(kept, run)
		}
	}
	clear(s.runs[len(kept):])
	s.runs = kept
}

// put stores a run and reports whether it can be resumed later.
func (s *subagentRunStore) put(session string, run subagentSavedRun, now time.Time) bool {
	if session == "" || run.runID == "" {
		return false
	}
	if data, err := json.Marshal(run.messages); err != nil || len(data) > subagentResumeMaxBytes {
		return false
	}
	run.session, run.savedAt = session, now
	run.messages = append([]core.ChatMessage(nil), run.messages...)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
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

// SubagentResumeLatest as a resume ID selects the most recent saved run of
// the same agent and owner in the session. It lets the main model continue a
// delegation that was interrupted before its run ID was returned.
const SubagentResumeLatest = "latest"

// take removes and returns a run when the session, session epoch, owner and
// agent match. A run can be resumed by one task at a time; it is stored again
// when that task finishes.
func (s *subagentRunStore) take(session, owner, runID, agent string, epoch uint64, now time.Time) (subagentSavedRun, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	// Newest first, so SubagentResumeLatest picks the most recent match.
	for i := len(s.runs) - 1; i >= 0; i-- {
		run := s.runs[i]
		if run.session == session && (run.runID == runID || runID == SubagentResumeLatest) && run.owner == owner && run.agent == agent && run.epoch == epoch {
			s.runs = append(s.runs[:i], s.runs[i+1:]...)
			return run, true
		}
	}
	return subagentSavedRun{}, false
}
