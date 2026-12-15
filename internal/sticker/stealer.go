package sticker

import (
	"context"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"math/rand"
	"slices"
	"sync"
	"time"
)

const (
	stealProbability         = 0.25
	maxConcurrent            = 3
	maxObservedStickers      = 256
	observedStickerRetention = 24 * time.Hour
)

var (
	ErrStealerBusy       = errors.New("sticker stealer is busy")
	ErrStickerNotInScope = errors.New("sticker is not available in the current session context")
	ErrStickerNotStored  = errors.New("sticker is not in the collection")
)

type StealResult struct {
	ID        string
	Duplicate bool
}

// ImageLoader resolves one adapter-trusted image source into bytes. The model
// never supplies this function or the source behind it.
type ImageLoader func(context.Context) ([]byte, error)

type observedSticker struct {
	sessionID  string
	messageID  string
	index      int
	scope      string
	observedAt time.Time
}

type Stealer struct {
	*runtimescope.Scope
	store      *Store
	summarizer *Summarizer
	sem        chan struct{}
	random     func() float64
	gate       *collectionGate

	observedMu sync.Mutex
	observed   []*observedSticker
}

func NewStealer(store *Store, summarizer *Summarizer) *Stealer {
	var scope *runtimescope.Scope
	var gate *collectionGate
	if summarizer != nil {
		scope = summarizer.Scope
		gate = &summarizer.gate
	} else {
		gate = &collectionGate{current: newCollectionGeneration(scope.Context(), nil)}
	}
	return &Stealer{
		Scope:      scope,
		gate:       gate,
		store:      store,
		summarizer: summarizer,
		sem:        make(chan struct{}, maxConcurrent),
		random:     rand.Float64,
	}
}

// ResolveLocalImage loads a sticker already stored in this instance's
// collection from a platform-provided file name.
func (s *Stealer) ResolveLocalImage(fileName string) ([]byte, bool) {
	if s == nil || s.store == nil {
		return nil, false
	}
	return s.store.ResolveFileName(fileName)
}

// Observe registers lightweight metadata for one sticker from a trusted
// platform event. Automatic collection is admitted before any goroutine or
// image load is started; explicit collection resolves bytes on demand later.
func (s *Stealer) Observe(
	sessionID string,
	messageID string,
	index int,
	loader ImageLoader,
	autoCollect bool,
) {
	s.ObserveScoped(sessionID, messageID, index, "", loader, autoCollect)
}

// ObserveScoped registers lightweight metadata for one sticker scoped to a
// specific connection or upstream generation.
func (s *Stealer) ObserveScoped(
	sessionID string,
	messageID string,
	index int,
	scope string,
	loader ImageLoader,
	autoCollect bool,
) {
	if s == nil || sessionID == "" || messageID == "" || index < 0 || (autoCollect && loader == nil) {
		return
	}

	gen := s.gate.snapshot()
	if !gen.active() || (gen.policy != nil && scope == "") {
		return
	}
	now := time.Now()
	s.observedMu.Lock()
	if gen.ctx.Err() != nil {
		s.observedMu.Unlock()
		return
	}
	s.pruneObservedLocked(now)
	for _, existing := range s.observed {
		if existing.sessionID == sessionID && existing.messageID == messageID && existing.index == index && existing.scope == scope {
			s.observedMu.Unlock()
			return
		}
	}
	observation := &observedSticker{
		sessionID:  sessionID,
		messageID:  messageID,
		index:      index,
		scope:      scope,
		observedAt: now,
	}
	s.observed = append(s.observed, observation)
	s.pruneObservedLocked(now)
	s.observedMu.Unlock()

	if !autoCollect {
		return
	}
	// Sample synchronously before consuming a loader slot. Private messages
	// and quotes only provide trusted handles and never invoke this policy.
	decision := goCollectionDecision()
	if p := gen.policy; p != nil {
		if p.Auto == nil {
			return
		}
		var err error
		decision, err = p.Auto(gen.ctx, sessionID)
		if err != nil || !decision.Collect || !s.stillObserved(observation) {
			return
		}
	} else if s.random() > stealProbability {
		return
	}
	select {
	case s.sem <- struct{}{}:
	default:
		return
	}

	if !s.Go(func() {
		defer func() { <-s.sem }()
		if gen.policy != nil && (!gen.active() || !s.stillObserved(observation)) {
			return
		}
		data, err := loader(gen.ctx)
		if err == nil {
			_, err = s.collect(gen.ctx, data, gen, observation, decision, nil)
		}
		if err != nil {
			s.Log().Error(logs.SYSTEM, fmt.Sprintf(
				"sticker: automatic steal failed for session=%s message=%s index=%d: %v",
				sessionID,
				messageID,
				index,
				err,
			))
		}
	}) {
		<-s.sem
	}
}

// StealObserved collects a trusted sticker previously observed in the same
// session. Bytes are resolved on demand by the current platform adapter only
// after the message and index pass the session-scope check.
func (s *Stealer) StealObserved(
	ctx context.Context,
	sessionID string,
	messageID string,
	stickerIndex int,
	loader func(context.Context, string, int) ([]byte, error),
) (StealResult, string, error) {
	return s.StealObservedScoped(ctx, sessionID, messageID, stickerIndex, "", loader)
}

// StealObservedScoped collects a trusted sticker observed in the same session
// and matching the caller's connection/upstream scope.
func (s *Stealer) StealObservedScoped(
	ctx context.Context,
	sessionID string,
	messageID string,
	stickerIndex int,
	scope string,
	loader func(context.Context, string, int) ([]byte, error),
) (StealResult, string, error) {
	if s == nil || sessionID == "" || stickerIndex < 0 {
		return StealResult{}, "", ErrStickerNotInScope
	}

	gen := s.gate.snapshot()
	if gen.policy != nil {
		return StealResult{}, "", ErrStickerNotInScope
	}
	found, resolvedMessageID := s.findObserved(sessionID, messageID, stickerIndex, scope)
	if found == nil {
		return StealResult{}, resolvedMessageID, ErrStickerNotInScope
	}
	if loader == nil {
		return StealResult{}, resolvedMessageID, errors.New("sticker loader is unavailable")
	}

	data, err := loader(ctx, resolvedMessageID, stickerIndex)
	if err != nil {
		return StealResult{}, resolvedMessageID, fmt.Errorf("load observed sticker: %w", err)
	}

	result, err := s.steal(ctx, data, gen)
	return result, resolvedMessageID, err
}

// CollectObservedScoped is the explicit plugin path. Only a live invocation's
// original registration, connection and trusted observation can authorize it.
// Rechecks must not block: they also run inside the store's SQL transaction.
func (s *Stealer) CollectObservedScoped(ctx context.Context, sessionID, messageID string, stickerIndex int, scope string,
	loader func(context.Context, string, int) ([]byte, error), policy *CollectionPolicy, decision CollectionDecision,
	commit func(func() error) error, rechecks ...func() error,
) (StealResult, string, error) {
	if s == nil || sessionID == "" || scope == "" || stickerIndex < 0 || policy == nil || loader == nil || !decision.Collect || commit == nil {
		return StealResult{}, "", ErrStickerNotInScope
	}
	gen := s.gate.snapshot()
	if gen.policy != policy || !gen.active() || ctx.Err() != nil {
		return StealResult{}, "", ErrStickerNotInScope
	}
	observation, resolved := s.findObserved(sessionID, messageID, stickerIndex, scope)
	if observation == nil || observation.scope != scope {
		return StealResult{}, resolved, ErrStickerNotInScope
	}
	loadCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(gen.ctx, cancel)()
	data, err := loader(loadCtx, resolved, stickerIndex)
	if err != nil {
		return StealResult{}, resolved, fmt.Errorf("load observed sticker: %w", err)
	}
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	default:
		return StealResult{}, resolved, ErrStealerBusy
	}
	result, err := s.collect(ctx, data, gen, observation, decision, commit, rechecks...)
	return result, resolved, err
}

func (s *Stealer) stillObserved(observation *observedSticker) bool {
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	s.pruneObservedLocked(time.Now())
	return slices.Contains(s.observed, observation)
}

func (s *Stealer) findObserved(sessionID, messageID string, stickerIndex int, scope string) (*observedSticker, string) {
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	s.pruneObservedLocked(time.Now())

	resolvedMessageID := messageID
	if resolvedMessageID == "" {
		for i := len(s.observed) - 1; i >= 0; i-- {
			entry := s.observed[i]
			if entry.sessionID == sessionID && (scope == "" || entry.scope == "" || entry.scope == scope) {
				resolvedMessageID = entry.messageID
				break
			}
		}
	}
	for i := len(s.observed) - 1; i >= 0; i-- {
		entry := s.observed[i]
		if entry.sessionID == sessionID && entry.messageID == resolvedMessageID && entry.index == stickerIndex {
			if scope != "" && entry.scope != "" && entry.scope != scope {
				// Reject cross-connection/upstream message IDs to prevent stale or colliding handle lookups
				return nil, resolvedMessageID
			}
			return entry, resolvedMessageID
		}
	}
	return nil, resolvedMessageID
}

// ClearObservedScope removes all observed stickers matching scope (or all if scope is empty).
// Used when an upstream connection closes or identity changes to prevent stale message handles.
func (s *Stealer) ClearObservedScope(scope string) {
	if s == nil {
		return
	}
	s.gate.mu.Lock()
	defer s.gate.mu.Unlock()
	s.clearObservedScope(scope)
}

func (s *Stealer) clearObservedScope(scope string) {
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	if scope == "" {
		s.observed = nil
		return
	}
	kept := s.observed[:0]
	for _, entry := range s.observed {
		if entry.scope != scope {
			kept = append(kept, entry)
		}
	}
	s.observed = kept
}

func (s *Stealer) pruneObservedLocked(now time.Time) {
	cutoff := now.Add(-observedStickerRetention)
	kept := s.observed[:0]
	for _, entry := range s.observed {
		if entry.observedAt.Before(cutoff) {
			continue
		}
		kept = append(kept, entry)
	}
	s.observed = kept
	for len(s.observed) > maxObservedStickers {
		s.observed = s.observed[1:]
	}
}

// TrySteal applies the normal probability gate to already-loaded image bytes.
func (s *Stealer) TrySteal(data []byte) {
	gen := s.gate.snapshot()
	if gen.policy != nil || s.random() > stealProbability {
		return
	}
	select {
	case s.sem <- struct{}{}:
	default:
		return
	}

	data = append([]byte(nil), data...)
	if !s.Go(func() {
		defer func() { <-s.sem }()
		if _, err := s.collect(gen.ctx, data, gen, nil, goCollectionDecision(), nil); err != nil {
			s.Log().Error(logs.SYSTEM, fmt.Sprintf("sticker: steal failed: %v", err))
		}
	}) {
		<-s.sem
	}
}

// Steal deterministically collects trusted image bytes. It skips the
// probability gate but keeps the shared non-blocking concurrency limit,
// size cap, deduplication and summarization pipeline.
func (s *Stealer) Steal(ctx context.Context, data []byte) (StealResult, error) {
	return s.steal(ctx, data, s.gate.snapshot())
}

func (s *Stealer) steal(ctx context.Context, data []byte, gen *collectionGeneration) (StealResult, error) {
	if gen.policy != nil {
		return StealResult{}, ErrStickerNotInScope
	}
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	default:
		return StealResult{}, ErrStealerBusy
	}
	return s.collect(ctx, data, gen, nil, goCollectionDecision(), nil)
}

// MarkInappropriate manually quarantines the already-collected sticker whose
// bytes match data. It never adds a new entry: bytes that are not in the
// collection return ErrStickerNotStored. It returns the sticker ID on success.
func (s *Stealer) MarkInappropriate(data []byte) (string, error) {
	if err := validateImageData(data); err != nil {
		return "", err
	}
	if s.store == nil {
		return "", errors.New("sticker store is unavailable")
	}
	hash := HashBytes(data)
	if !s.store.Exists(hash) {
		return "", ErrStickerNotStored
	}
	if err := s.store.MarkSuspectedInappropriate(hash); err != nil {
		return "", fmt.Errorf("mark sticker inappropriate: %w", err)
	}
	s.Log().Info(logs.SYSTEM, fmt.Sprintf("sticker: manually marked inappropriate %s", hash[:12]))
	return hash, nil
}

func goCollectionDecision() CollectionDecision {
	return CollectionDecision{Collect: true, IncrementWeight: true, Summarize: true}
}

func (s *Stealer) collect(ctx context.Context, data []byte, gen *collectionGeneration, observation *observedSticker,
	decision CollectionDecision, commit func(func() error) error, rechecks ...func() error,
) (StealResult, error) {
	if err := validateImageData(data); err != nil {
		return StealResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return StealResult{}, err
	}
	if s.store == nil {
		return StealResult{}, errors.New("sticker store is unavailable")
	}

	hash := HashBytes(data)
	ext := guessExtension(data)
	var result StealResult
	// Preserve admission -> generation -> store lock order. The generation is
	// pinned, but cancellation and session authority may change during a wait.
	check := func() error {
		if err := gen.ctx.Err(); err != nil {
			return err
		}
		if gen.policy != nil && !s.stillObserved(observation) {
			return ErrStickerNotInScope
		}
		for _, recheck := range rechecks {
			if err := recheck(); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	err := s.gate.commit(gen, commit, func() error {
		var err error
		result, err = s.store.collect(ctx, hash, hash+ext, data, decision.IncrementWeight, check)
		if err == nil && !result.Duplicate && decision.Summarize && s.summarizer != nil {
			s.summarizer.enqueueLocked(hash)
		}
		return err
	})
	if err != nil {
		return StealResult{}, err
	}
	if !result.Duplicate {
		s.Log().Info(logs.SYSTEM, fmt.Sprintf("sticker: stolen %s%s", hash[:12], ext))
	} else if decision.IncrementWeight {
		s.Log().Debug(logs.SYSTEM, fmt.Sprintf("sticker: duplicate %s, weight incremented", hash[:12]))
	}
	return result, nil
}

func validateImageData(data []byte) error {
	if len(data) == 0 {
		return errors.New("sticker image is empty")
	}
	if len(data) > maxImageSize {
		return fmt.Errorf("image too large (>%d bytes)", maxImageSize)
	}
	return nil
}

func guessExtension(data []byte) string {
	if len(data) >= 3 && data[0] == 'G' && data[1] == 'I' && data[2] == 'F' {
		return ".gif"
	}
	if len(data) >= 4 && data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G' {
		return ".png"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return ".webp"
	}
	if len(data) >= 2 && data[0] == 0xFF && data[1] == 0xD8 {
		return ".jpg"
	}
	return ".jpg"
}
