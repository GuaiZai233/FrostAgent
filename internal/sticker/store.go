package sticker

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Store struct {
	mu          sync.RWMutex
	dir         string
	index       map[string]*Entry
	ordered     []string
	db          *storage.DB
	instanceID  string
	fileSources map[string]string
	md5Sources  map[string]string
	md5ByID     map[string]string
}

func NewSQLStore(db *storage.DB, instanceID, dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	s := &Store{
		db:          db,
		instanceID:  instanceID,
		dir:         dir,
		index:       make(map[string]*Entry),
		fileSources: make(map[string]string),
		md5Sources:  make(map[string]string),
		md5ByID:     make(map[string]string),
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	if err := s.buildSourceIndexes(); err != nil {
		return nil, err
	}
	return s, nil
}

// ListSQLMetadata returns persisted entries without opening or creating sticker files.
func ListSQLMetadata(db *storage.DB, instanceID string) ([]Entry, error) {
	s := &Store{db: db, instanceID: instanceID}
	if err := s.loadSQL(); err != nil {
		return nil, err
	}
	return s.List(), nil
}

func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("create sticker dir: %w", err)
	}
	s := &Store{
		dir:         dir,
		index:       make(map[string]*Entry),
		fileSources: make(map[string]string),
		md5Sources:  make(map[string]string),
		md5ByID:     make(map[string]string),
	}
	if err := s.load(); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("load index: %w", err)
	}
	if err := s.buildSourceIndexes(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) indexPath() string { return filepath.Join(s.dir, "index.json") }

func (s *Store) load() error {
	if s.db != nil {
		return s.loadSQL()
	}
	data, err := os.ReadFile(s.indexPath())
	if err != nil {
		return err
	}
	var entries []Entry
	if err := json.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("unmarshal index: %w", err)
	}
	s.index = make(map[string]*Entry, len(entries))
	s.ordered = make([]string, 0, len(entries))
	for i := range entries {
		e := &entries[i]
		if e.SuspectedInappropriate && !e.ModelSuspected && !e.ManualBlocked {
			// Existing indexes cannot distinguish model and manual flags. Preserve
			// them as sticky manual quarantine rather than risking an automatic clear.
			e.ManualBlocked = true
		}
		refreshInappropriateState(e)
		s.index[e.ID] = e
		s.ordered = append(s.ordered, e.ID)
	}
	return nil
}

func refreshInappropriateState(e *Entry) {
	e.SuspectedInappropriate = e.ModelSuspected || e.ManualBlocked
	if e.SuspectedInappropriate {
		e.Weight = 0
	} else if e.Weight < 1 {
		e.Weight = 1
	}
}

func (s *Store) saveSnapshot(index map[string]*Entry, ordered []string) error {
	return s.saveChecked(context.Background(), index, ordered, nil)
}

// Collection checks run with the write lock held, including immediately before
// the persistent commit. Other store mutations have no request-scoped guard.
func (s *Store) saveChecked(ctx context.Context, index map[string]*Entry, ordered []string, check func() error) error {
	if check == nil {
		check = ctx.Err
	}
	if s.db != nil {
		return s.saveSQL(ctx, index, ordered, check)
	}
	entries := make([]Entry, 0, len(ordered))
	for _, id := range ordered {
		if e, ok := index[id]; ok {
			entries = append(entries, *e)
		}
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal index: %w", err)
	}
	tmp := s.indexPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return fmt.Errorf("write temp: %w", err)
	}
	if err := check(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.indexPath()); err != nil {
		defer os.Remove(tmp)
		if err := check(); err != nil {
			return err
		}
		if wErr := os.WriteFile(s.indexPath(), data, 0644); wErr != nil {
			return fmt.Errorf("persist index: %w", wErr)
		}
	}
	return nil
}

func (s *Store) loadSQL() error {
	ctx := context.Background()
	rows, err := s.db.SQL.QueryContext(ctx, s.db.Bind(`SELECT id, file_name, description, weight, status,
		model_suspected, manual_blocked, created_at, updated_at FROM sticker_entries
		WHERE instance_id = ? ORDER BY position, id`), s.instanceID)
	if err != nil {
		return err
	}
	s.index = make(map[string]*Entry)
	s.ordered = nil
	for rows.Next() {
		e := &Entry{}
		var status string
		var modelSuspected, manualBlocked int
		if err := rows.Scan(&e.ID, &e.FileName, &e.Description, &e.Weight, &status,
			&modelSuspected, &manualBlocked, &e.CreatedAt, &e.UpdatedAt); err != nil {
			rows.Close()
			return err
		}
		e.Status = Status(status)
		e.ModelSuspected, e.ManualBlocked = modelSuspected != 0, manualBlocked != 0
		refreshInappropriateState(e)
		s.index[e.ID] = e
		s.ordered = append(s.ordered, e.ID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	keywords, err := s.db.SQL.QueryContext(ctx, s.db.Bind(`SELECT sticker_id, keyword FROM sticker_keywords
		WHERE instance_id = ? ORDER BY sticker_id, position`), s.instanceID)
	if err != nil {
		return err
	}
	defer keywords.Close()
	for keywords.Next() {
		var id, keyword string
		if err := keywords.Scan(&id, &keyword); err != nil {
			return err
		}
		if e := s.index[id]; e != nil {
			e.Keywords = append(e.Keywords, keyword)
		}
	}
	return keywords.Err()
}

func (s *Store) saveSQL(ctx context.Context, index map[string]*Entry, ordered []string, check func() error) error {
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Delete keywords explicitly instead of relying on ON DELETE CASCADE: if a
	// SQLite connection ever runs without foreign_keys enabled, stale keyword rows
	// would survive and collide with the re-inserted positions below.
	if _, err := tx.ExecContext(ctx, s.db.Bind(`DELETE FROM sticker_keywords WHERE instance_id = ?`), s.instanceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.db.Bind(`DELETE FROM sticker_entries WHERE instance_id = ?`), s.instanceID); err != nil {
		return err
	}
	for position, id := range ordered {
		e := index[id]
		if e == nil {
			continue
		}
		modelSuspected, manualBlocked := 0, 0
		if e.ModelSuspected {
			modelSuspected = 1
		}
		if e.ManualBlocked {
			manualBlocked = 1
		}
		if _, err := tx.ExecContext(ctx, s.db.Bind(`INSERT INTO sticker_entries
			(instance_id, id, file_name, description, weight, status, model_suspected,
			manual_blocked, created_at, updated_at, position)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`), s.instanceID, e.ID, e.FileName,
			e.Description, e.Weight, e.Status, modelSuspected, manualBlocked, e.CreatedAt,
			e.UpdatedAt, position); err != nil {
			return err
		}
		for keywordPosition, keyword := range e.Keywords {
			if _, err := tx.ExecContext(ctx, s.db.Bind(`INSERT INTO sticker_keywords
				(instance_id, sticker_id, position, keyword) VALUES (?, ?, ?, ?)`),
				s.instanceID, e.ID, keywordPosition, keyword); err != nil {
				return err
			}
		}
	}
	if err := check(); err != nil {
		return err
	}
	return tx.Commit()
}

func cloneIndex(index map[string]*Entry) map[string]*Entry {
	cloned := make(map[string]*Entry, len(index))
	for id, entry := range index {
		copyEntry := *entry
		copyEntry.Keywords = append([]string(nil), entry.Keywords...)
		cloned[id] = &copyEntry
	}
	return cloned
}

func HashBytes(data []byte) string {
	h := sha256.Sum256(data)
	return fmt.Sprintf("%x", h)
}

func (s *Store) buildSourceIndexes() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fileSources = make(map[string]string, len(s.index)*2)
	s.md5Sources = make(map[string]string, len(s.index))
	s.md5ByID = make(map[string]string, len(s.index))
	for id, entry := range s.index {
		if entry == nil {
			continue
		}
		s.fileSources[entry.FileName] = id
		s.fileSources[id] = id
		data, err := os.ReadFile(filepath.Join(s.dir, entry.FileName))
		if err != nil {
			continue
		}
		s.indexSourceDigestLocked(id, data)
	}
	return nil
}

func (s *Store) indexSourceDigestLocked(id string, data []byte) {
	digest := fmt.Sprintf("%x", md5.Sum(data))
	s.md5ByID[id] = digest
	if _, exists := s.md5Sources[digest]; !exists {
		s.md5Sources[digest] = id
	}
}

func (s *Store) removeSourceIndexLocked(id string, fileName string) {
	if s.fileSources[fileName] == id {
		delete(s.fileSources, fileName)
	}
	if s.fileSources[id] == id {
		delete(s.fileSources, id)
	}
	if digest := s.md5ByID[id]; digest != "" {
		if s.md5Sources[digest] == id {
			delete(s.md5Sources, digest)
			for otherID, otherDigest := range s.md5ByID {
				if otherDigest == digest && otherID != id {
					s.md5Sources[digest] = otherID
					break
				}
			}
		}
		delete(s.md5ByID, id)
	}
}

func (s *Store) Exists(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.index[id]
	return ok
}

// collect serializes automatic, explicit and management writes. Duplicate
// weighting is a caller decision; quarantine remains enforced inside the store.
func (s *Store) collect(ctx context.Context, id, fileName string, data []byte, increment bool, check func() error) (StealResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := check(); err != nil {
		return StealResult{}, err
	}
	if _, exists := s.index[id]; exists {
		if increment {
			if err := s.incrementWeightLocked(ctx, id, check); err != nil {
				return StealResult{}, fmt.Errorf("increment sticker weight: %w", err)
			}
		}
		return StealResult{ID: id, Duplicate: true}, nil
	}
	if err := s.addLocked(ctx, id, fileName, data, check); err != nil {
		return StealResult{}, fmt.Errorf("add sticker: %w", err)
	}
	return StealResult{ID: id}, nil
}

func (s *Store) Add(id, fileName string, fileData []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addLocked(context.Background(), id, fileName, fileData, nil)
}

// Reuse an identical orphan left by a previous collection, but never overwrite
// or remove an existing file on rollback (including a legacy entry's image).
func writeCollectedImage(path string, data []byte) (bool, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if os.IsExist(err) {
		if info, statErr := os.Lstat(path); statErr == nil && info.Mode().IsRegular() && info.Size() == int64(len(data)) {
			if existing, readErr := os.ReadFile(path); readErr == nil && bytes.Equal(existing, data) {
				return false, nil
			}
		}
	}
	if err != nil {
		return false, err
	}
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(path)
		return false, err
	}
	return true, nil
}

func (s *Store) addLocked(ctx context.Context, id, fileName string, fileData []byte, check func() error) error {
	if _, ok := s.index[id]; ok {
		return fmt.Errorf("sticker %s already exists", id)
	}

	filePath := filepath.Join(s.dir, fileName)
	created := true
	var err error
	if check == nil {
		err = os.WriteFile(filePath, fileData, 0644)
	} else {
		created, err = writeCollectedImage(filePath, fileData)
	}
	if err != nil {
		return fmt.Errorf("write file: %w", err)
	}

	e := newEntry(id, fileName)
	nextIndex := cloneIndex(s.index)
	nextIndex[id] = &e
	nextOrdered := append(append([]string(nil), s.ordered...), id)
	if err := s.saveChecked(ctx, nextIndex, nextOrdered, check); err != nil {
		if !created {
			return err
		}
		if removeErr := os.Remove(filePath); removeErr != nil && !os.IsNotExist(removeErr) {
			return fmt.Errorf("persist index: %v; remove uncommitted file: %w", err, removeErr)
		}
		return err
	}
	s.index = nextIndex
	s.ordered = nextOrdered
	s.fileSources[fileName] = id
	s.fileSources[id] = id
	s.indexSourceDigestLocked(id, fileData)
	return nil
}

func (s *Store) IncrementWeight(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.incrementWeightLocked(context.Background(), id, nil)
}

func (s *Store) incrementWeightLocked(ctx context.Context, id string, check func() error) error {
	_, ok := s.index[id]
	if !ok {
		return fmt.Errorf("sticker %s not found", id)
	}
	nextIndex := cloneIndex(s.index)
	e := nextIndex[id]
	if e.SuspectedInappropriate {
		return nil
	}
	e.Weight++
	e.UpdatedAt = time.Now().Unix()
	if err := s.saveChecked(ctx, nextIndex, s.ordered, check); err != nil {
		return err
	}
	s.index = nextIndex
	return nil
}

func (s *Store) Get(id string) (Entry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.index[id]
	if !ok {
		return Entry{}, false
	}
	return *e, true
}

func (s *Store) List() []Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]Entry, 0, len(s.ordered))
	for _, id := range s.ordered {
		if e, ok := s.index[id]; ok {
			result = append(result, *e)
		}
	}
	return result
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	e, ok := s.index[id]
	if !ok {
		return fmt.Errorf("sticker %s not found", id)
	}

	nextIndex := cloneIndex(s.index)
	delete(nextIndex, id)
	nextOrdered := make([]string, 0, len(s.ordered)-1)
	for _, oid := range s.ordered {
		if oid != id {
			nextOrdered = append(nextOrdered, oid)
		}
	}
	if err := s.saveSnapshot(nextIndex, nextOrdered); err != nil {
		return err
	}

	filePath := filepath.Join(s.dir, e.FileName)
	if err := os.Remove(filePath); err != nil {
		if rollbackErr := s.saveSnapshot(s.index, s.ordered); rollbackErr != nil {
			return fmt.Errorf("remove file: %v; rollback index: %w", err, rollbackErr)
		}
		return fmt.Errorf("remove file: %w", err)
	}

	s.index = nextIndex
	s.ordered = nextOrdered
	s.removeSourceIndexLocked(id, e.FileName)
	return nil
}

func (s *Store) Update(id string, description string, keywords []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, ok := s.index[id]
	if !ok {
		return fmt.Errorf("sticker %s not found", id)
	}
	nextIndex := cloneIndex(s.index)
	e := nextIndex[id]
	e.Description = description
	e.Keywords = append([]string(nil), keywords...)
	e.Status = StatusReady
	e.UpdatedAt = time.Now().Unix()
	if err := s.saveSnapshot(nextIndex, s.ordered); err != nil {
		return err
	}
	s.index = nextIndex
	return nil
}

func (s *Store) UpdateSummary(id string, description string, keywords []string, suspectedInappropriate bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, ok := s.index[id]
	if !ok {
		return fmt.Errorf("sticker %s not found", id)
	}
	nextIndex := cloneIndex(s.index)
	e := nextIndex[id]
	e.Description = description
	e.Keywords = append([]string(nil), keywords...)
	e.Status = StatusReady
	e.ModelSuspected = suspectedInappropriate
	refreshInappropriateState(e)
	e.UpdatedAt = time.Now().Unix()
	if err := s.saveSnapshot(nextIndex, s.ordered); err != nil {
		return err
	}
	s.index = nextIndex
	return nil
}

func (s *Store) MarkSuspectedInappropriate(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, ok := s.index[id]
	if !ok {
		return fmt.Errorf("sticker %s not found", id)
	}
	nextIndex := cloneIndex(s.index)
	e := nextIndex[id]
	e.ManualBlocked = true
	refreshInappropriateState(e)
	e.UpdatedAt = time.Now().Unix()
	if err := s.saveSnapshot(nextIndex, s.ordered); err != nil {
		return err
	}
	s.index = nextIndex
	return nil
}

func (s *Store) ClearSuspectedInappropriate(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, ok := s.index[id]
	if !ok {
		return fmt.Errorf("sticker %s not found", id)
	}
	nextIndex := cloneIndex(s.index)
	e := nextIndex[id]
	e.ModelSuspected = false
	e.ManualBlocked = false
	refreshInappropriateState(e)
	e.UpdatedAt = time.Now().Unix()
	if err := s.saveSnapshot(nextIndex, s.ordered); err != nil {
		return err
	}
	s.index = nextIndex
	return nil
}

func (s *Store) SetStatus(id string, status Status) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, ok := s.index[id]
	if !ok {
		return fmt.Errorf("sticker %s not found", id)
	}
	nextIndex := cloneIndex(s.index)
	e := nextIndex[id]
	e.Status = status
	e.UpdatedAt = time.Now().Unix()
	if err := s.saveSnapshot(nextIndex, s.ordered); err != nil {
		return err
	}
	s.index = nextIndex
	return nil
}

func (s *Store) Stats() Stats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var st Stats
	for _, e := range s.index {
		st.Total++
		switch e.Status {
		case StatusReady:
			st.Ready++
		case StatusUnsummarized:
			st.Unsummarized++
		}
	}
	return st
}

func (s *Store) FilePath(id string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.index[id]
	if !ok {
		return "", false
	}
	return filepath.Join(s.dir, e.FileName), true
}

// ResolveFileName loads a locally stored sticker referenced by a platform file
// name. The source indexes are built once at startup and updated with the
// collection, so a miss does not scan or read the sticker directory.
func (s *Store) ResolveFileName(fileName string) ([]byte, bool) {
	if s == nil {
		return nil, false
	}
	fileName = strings.TrimSpace(fileName)
	if fileName == "" || fileName != filepath.Base(fileName) || strings.ContainsAny(fileName, `/\\`) {
		return nil, false
	}
	s.mu.RLock()
	id, ok := s.fileSources[fileName]
	if !ok {
		baseName := strings.TrimSuffix(fileName, filepath.Ext(fileName))
		id, ok = s.md5Sources[strings.ToLower(baseName)]
	}
	entry := s.index[id]
	dir := s.dir
	s.mu.RUnlock()
	if !ok || entry == nil {
		return nil, false
	}
	data, err := os.ReadFile(filepath.Join(dir, entry.FileName))
	if err != nil {
		return nil, false
	}
	return data, true
}

func (s *Store) Unsummarized() []Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var result []Entry
	for _, id := range s.ordered {
		if e, ok := s.index[id]; ok && e.Status == StatusUnsummarized {
			result = append(result, *e)
		}
	}
	return result
}

func (s *Store) Dir() string { return s.dir }
