package sticker

import (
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
	Describe(imageBase64, mimeType string) (description string, keywords []string, suspectedInappropriate bool, err error)
}

type Summarizer struct {
	*runtimescope.Scope
	store     *Store
	vision    VisionCaller
	queue     chan string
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
		queue:  make(chan string, 256),
		stop:   make(chan struct{}),
	}
}

func (s *Summarizer) Start() {
	s.startOnce.Do(func() {
		s.wg.Add(1)
		if !s.Go(s.worker) {
			s.wg.Done()
		}
	})
}

func (s *Summarizer) Enqueue(id string) {
	if s.Context().Err() != nil {
		return
	}
	select {
	case s.queue <- id:
	default:
		s.Log().Warn(logs.SYSTEM, fmt.Sprintf("sticker summarizer: queue full, dropping %s", id[:12]))
	}
}

func (s *Summarizer) EnqueueUnsummarized() int {
	if s.Context().Err() != nil {
		return 0
	}
	entries := s.store.Unsummarized()
	count := 0
	for _, e := range entries {
		select {
		case s.queue <- e.ID:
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
		case id := <-s.queue:
			s.process(id)
		}
	}
}

func (s *Summarizer) process(id string) {
	if s.vision == nil {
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

	desc, keywords, suspectedInappropriate, err := s.vision.Describe(b64, mime)
	if err != nil {
		if errors.Is(err, modelrouter.ErrDisabled) {
			return
		}
		s.Log().Error(logs.SYSTEM, fmt.Sprintf("sticker summarizer: vision call failed for %s: %v", id[:12], err))
		return
	}

	if err := s.store.UpdateSummary(id, desc, keywords, suspectedInappropriate); err != nil {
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
