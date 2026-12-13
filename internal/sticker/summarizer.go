package sticker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"os"
	"strings"
	"sync"
)

type VisionCaller interface {
	DescribeContext(ctx context.Context, imageBase64, mimeType string) (description string, keywords []string, suspectedInappropriate bool, err error)
}

type summaryJob struct {
	id  string
	gen *collectionGeneration
}

type Summarizer struct {
	*runtimescope.Scope
	store     *Store
	vision    VisionCaller
	queue     chan summaryJob
	gate      collectionGate
	started   bool // protected by gate.mu
	wg        sync.WaitGroup
	stop      chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
}

func NewSummarizer(store *Store, vision VisionCaller, scopes ...*runtimescope.Scope) *Summarizer {
	s := NewInactiveSummarizer(store, vision, runtimescope.First(scopes))
	s.Start()
	return s
}

// NewInactiveSummarizer lets a runtime wire the queue and stealer without
// admitting a worker or issuing vision requests before publication.
func NewInactiveSummarizer(store *Store, vision VisionCaller, scope *runtimescope.Scope) *Summarizer {
	return &Summarizer{
		Scope:  scope,
		store:  store,
		vision: vision,
		queue:  make(chan summaryJob, 256),
		gate:   collectionGate{current: newCollectionGeneration(scope.Context(), nil)},
		stop:   make(chan struct{}),
	}
}

func (s *Summarizer) Start() {
	s.startOnce.Do(func() {
		s.gate.mu.Lock()
		defer s.gate.mu.Unlock()
		s.wg.Add(1)
		s.started = s.Go(s.worker)
		if !s.started {
			s.wg.Done()
		}
	})
}

func (s *Summarizer) Enqueue(id string) {
	s.gate.mu.RLock()
	defer s.gate.mu.RUnlock()
	if s.gate.current.resumes() {
		s.enqueueLocked(id)
	}
}

func (s *Summarizer) enqueueLocked(id string) {
	select {
	case s.queue <- summaryJob{id, s.gate.current}:
	default:
		s.Log().Warn(logs.SYSTEM, fmt.Sprintf("sticker summarizer: queue full, dropping %.12s", id))
	}
}

func (s *Summarizer) EnqueueUnsummarized() int {
	s.gate.mu.RLock()
	defer s.gate.mu.RUnlock()
	return s.enqueueUnsummarizedLocked()
}

func (s *Summarizer) enqueueUnsummarizedLocked() int {
	if !s.gate.current.resumes() {
		return 0
	}
	entries := s.store.Unsummarized()
	count := 0
	for _, e := range entries {
		select {
		case s.queue <- summaryJob{e.ID, s.gate.current}:
			count++
		default:
		}
	}
	return count
}

func (s *Summarizer) Stop() {
	s.startOnce.Do(func() {}) // fence concurrent or late Start before waiting
	s.stopOnce.Do(func() { close(s.stop) })
	s.wg.Wait()
}

func (s *Summarizer) worker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.Context().Done():
			return
		case <-s.stop:
			return
		case job := <-s.queue:
			s.process(job)
		}
	}
}

func (s *Summarizer) process(job summaryJob) {
	id, gen := job.id, job.gen
	if s.vision == nil || !gen.active() {
		return
	}

	entry, ok := s.store.Get(id)
	if !ok || entry.Status != StatusUnsummarized {
		return
	}

	filePath, ok := s.store.FilePath(id)
	if !ok {
		return
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		s.Log().Error(logs.SYSTEM, fmt.Sprintf("sticker summarizer: read %s: %v", id[:12], err))
		return
	}

	mime := guessMimeType(entry.FileName)
	b64 := base64.StdEncoding.EncodeToString(data)

	// Admission, not the potentially slow provider call, holds the grant lock.
	if s.gate.commit(gen, nil, gen.ctx.Err) != nil {
		return
	}
	desc, keywords, suspectedInappropriate, err := s.vision.DescribeContext(gen.ctx, b64, mime)
	if err != nil {
		if errors.Is(err, modelrouter.ErrDisabled) {
			return
		}
		s.Log().Error(logs.SYSTEM, fmt.Sprintf("sticker summarizer: vision call failed for %s: %v", id[:12], err))
		return
	}

	if err := s.gate.commit(gen, nil, func() error {
		return s.store.UpdateSummary(id, desc, keywords, suspectedInappropriate)
	}); err != nil {
		s.Log().Error(logs.SYSTEM, fmt.Sprintf("sticker summarizer: update %s: %v", id[:12], err))
	} else {
		s.Log().Info(logs.SYSTEM, fmt.Sprintf("sticker summarizer: %s => %q %v", id[:12], desc, keywords))
	}
}

func guessMimeType(fileName string) string {
	lower := strings.ToLower(fileName)
	switch {
	case strings.HasSuffix(lower, ".gif"):
		return "image/gif"
	case strings.HasSuffix(lower, ".png"):
		return "image/png"
	case strings.HasSuffix(lower, ".webp"):
		return "image/webp"
	default:
		return "image/jpeg"
	}
}

// VisionResult is the structured output from the vision model.
type VisionResult struct {
	Description            string   `json:"description"`
	Keywords               []string `json:"keywords"`
	SuspectedInappropriate *bool    `json:"suspected_inappropriate"`
}

func ParseVisionResult(raw string) (string, []string, bool, error) {
	raw = strings.TrimSpace(raw)

	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start >= 0 && end > start {
		raw = raw[start : end+1]
	}

	var result VisionResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return "", nil, false, fmt.Errorf("parse vision result: %w", err)
	}
	if result.SuspectedInappropriate == nil {
		return "", nil, false, fmt.Errorf("parse vision result: missing suspected_inappropriate")
	}
	result.Description = strings.TrimSpace(result.Description)
	if result.Description == "" {
		return "", nil, false, fmt.Errorf("parse vision result: empty description")
	}
	return result.Description, result.Keywords, *result.SuspectedInappropriate, nil
}
