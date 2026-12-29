package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// CanonicalGroupID strips common IM platform prefixes from a group ID.
func CanonicalGroupID(raw string) string {
	s := strings.TrimSpace(raw)
	for _, prefix := range []string{
		"onebot:group:",
		"qq:group:",
		"group:",
	} {
		if cut, ok := strings.CutPrefix(s, prefix); ok {
			s = cut
			break
		}
	}
	return strings.TrimSpace(s)
}

func isWindowsReservedDeviceName(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	switch upper {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	default:
		return false
	}
}

// SafeGroupKey converts any group identifier into an injective, Windows-safe, traversal-proof directory name.
// It uses a deterministic SHA-256 hash combined with an alphanumeric prefix to guarantee 1:1 mapping (injective)
// without collisions between distinct IDs (e.g. "abc:def" vs "abc/def" vs "abc_def").
// It also guarantees no Windows reserved device names, no path traversal (".."), and no trailing dots/spaces.
func SafeGroupKey(groupID string) string {
	canon := CanonicalGroupID(groupID)
	if canon == "" {
		return "unknown_group"
	}

	h := sha256.Sum256([]byte(canon))
	hashHex := hex.EncodeToString(h[:])[:16]

	// Build a readable alphanumeric prefix (ASCII only, up to 24 chars)
	var sb strings.Builder
	for _, r := range canon {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			sb.WriteRune(r)
		} else {
			sb.WriteRune('_')
		}
		if sb.Len() >= 24 {
			break
		}
	}
	rawPrefix := strings.Trim(sb.String(), "_.")
	if rawPrefix == "" || isWindowsReservedDeviceName(rawPrefix) {
		rawPrefix = "grp"
	}

	return fmt.Sprintf("g_%s_%s", rawPrefix, hashHex)
}

// jsonGroupKey preserves legacy QQ paths and prefixes other platforms with a
// reversible, Windows-safe encoding. Platform bytes are separate from group IDs.
func jsonGroupKey(platform, groupID string) string {
	platform = CanonicalPlatform(platform)
	key := SafeGroupKey(groupID)
	if platform == "qq" {
		return key
	}
	return "p_" + hex.EncodeToString([]byte(platform)) + "_" + key
}

func jsonGroupPlatform(key string) (string, bool) {
	if strings.HasPrefix(key, "g_") {
		return "qq", true
	}
	encoded, ok := strings.CutPrefix(key, "p_")
	if !ok {
		return "", false
	}
	encoded, _, ok = strings.Cut(encoded, "_")
	if !ok {
		return "", false
	}
	raw, err := hex.DecodeString(encoded)
	platform := string(raw)
	if err != nil || platform == "" || platform == "qq" || CanonicalPlatform(platform) != platform {
		return "", false
	}
	return platform, true
}

func jsonGroupDir(baseDir, platform, groupID string) (string, error) {
	groupsBase := filepath.Clean(filepath.Join(baseDir, "groups"))
	groupDir := filepath.Clean(filepath.Join(groupsBase, jsonGroupKey(platform, groupID)))
	rel, err := filepath.Rel(groupsBase, groupDir)
	if err != nil || strings.HasPrefix(rel, "..") || rel == "." {
		return "", fmt.Errorf("group directory escapes groups boundary: %s", groupDir)
	}
	return groupDir, nil
}

func canonicalPlatformGroupID(platform, groupID string) string {
	canon := strings.TrimPrefix(strings.TrimSpace(groupID), platform+":group:")
	// Reach a stable ID before SafeGroupKey and profile identity checks use it.
	for {
		next := CanonicalGroupID(canon)
		if next == canon {
			return canon
		}
		canon = next
	}
}

// GroupStore manages independent persistent storage for a single platform group.
// It stores group profile, group memory entries, and group topic catalog
// in a platform-scoped directory under groups/.
type GroupStore struct {
	refreshEditedSummaries bool
	groupID                string
	platform               string
	sql                    *sqlBrainStore
	dir                    string
	profilePath            string
	memoryPath             string
	catalogPath            string
	mu                     sync.RWMutex
	routeMu                sync.RWMutex
	routes                 map[string]core.RouteContext
	catalog                *CatalogStore
	beforeCommitHook       func()
}

// NewGroupStore creates a QQ GroupStore using its legacy directory under baseDir.
func NewGroupStore(baseDir, groupID string) (*GroupStore, error) {
	return newJSONGroupStore(baseDir, "qq", canonicalPlatformGroupID("qq", groupID))
}

// newJSONGroupStore receives the same canonical ID used by the manager cache.
func newJSONGroupStore(baseDir, platform, canon string) (*GroupStore, error) {
	platform = CanonicalPlatform(platform)
	if canon == "" {
		return nil, errors.New("group_id cannot be empty")
	}
	groupDir, err := jsonGroupDir(baseDir, platform, canon)
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(groupDir, 0755); err != nil {
		return nil, fmt.Errorf("create group storage dir: %w", err)
	}

	catalogPath := filepath.Join(groupDir, "catalog.json")
	store := &GroupStore{
		groupID:     canon,
		platform:    platform,
		dir:         groupDir,
		profilePath: filepath.Join(groupDir, "profile.json"),
		memoryPath:  filepath.Join(groupDir, "memory.json"),
		catalogPath: catalogPath,
		routes:      make(map[string]core.RouteContext),
		catalog:     NewCatalogStore(catalogPath),
	}

	// Verify immutable identity on disk if profile exists
	profile, err := store.loadProfileLocked()
	if err == nil {
		if profile.GroupID != "" {
			if CanonicalGroupID(profile.GroupID) != canon {
				return nil, fmt.Errorf("group profile identity mismatch: expected %s, found %s", canon, profile.GroupID)
			}
		} else {
			profile.GroupID = canon
		}
		if _, statErr := os.Stat(store.profilePath); os.IsNotExist(statErr) {
			_ = store.saveProfileLocked(profile)
		}
	}

	return store, nil
}

func newSQLGroupStore(db *storage.DB, instanceID, platform, groupID string) (*GroupStore, error) {
	canon := CanonicalGroupID(groupID)
	if canon == "" || platform == "" {
		return nil, errors.New("group platform and ID are required")
	}
	store := &GroupStore{
		groupID: canon, platform: platform,
		sql:    &sqlBrainStore{db: db, instanceID: instanceID, scope: ScopeGroup, platform: platform, groupID: canon},
		routes: make(map[string]core.RouteContext),
	}
	store.catalog = NewSQLCatalogStore(db, instanceID, ScopeGroup, platform, canon)
	return store, nil
}

// GroupID returns the logical group ID.
func (s *GroupStore) GroupID() string {
	return s.groupID
}

// CatalogStore returns the isolated topic catalog store for this group.
func (s *GroupStore) CatalogStore() *CatalogStore {
	return s.catalog
}

// atomicWriteFile writes data to a temporary file in the same directory and renames it.
func (s *GroupStore) atomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmpFile, err := os.CreateTemp(dir, "atomic-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file for atomic write: %w", err)
	}
	tmpName := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpName)
	}()

	if _, err := tmpFile.Write(data); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename to %s: %w", path, err)
	}
	return nil
}

// loadProfile reads the group profile from disk.
func (s *GroupStore) loadProfileLocked() (*GroupProfile, error) {
	if s.sql != nil {
		return s.loadSQLProfile()
	}
	data, err := os.ReadFile(s.profilePath)
	if err != nil {
		if os.IsNotExist(err) {
			return &GroupProfile{
				GroupID:   s.groupID,
				Members:   make(map[string]*MemberProfile),
				UpdatedAt: time.Now(),
			}, nil
		}
		return nil, fmt.Errorf("read group profile: %w", err)
	}
	var profile GroupProfile
	if err := json.Unmarshal(data, &profile); err != nil {
		return nil, fmt.Errorf("parse group profile: %w", err)
	}
	if profile.Members == nil {
		profile.Members = make(map[string]*MemberProfile)
	}
	return &profile, nil
}

// saveProfileLocked writes the group profile to disk.
func (s *GroupStore) saveProfileLocked(profile *GroupProfile) error {
	if s.sql != nil {
		return s.saveSQLProfile(profile)
	}
	profile.UpdatedAt = time.Now()
	data, err := json.MarshalIndent(profile, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal group profile: %w", err)
	}
	return s.atomicWriteFile(s.profilePath, data)
}

// GetProfile returns a copy of the current group profile.
func (s *GroupStore) GetProfile() (*GroupProfile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loadProfileLocked()
}

// ObserveMember records or refreshes an observed speaking member in the group.
// It never overwrites existing PreferredName or Aliases when nickname changes.
func (s *GroupStore) ObserveMember(userID, nickname, card, role, source string) (*MemberProfile, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, errors.New("empty user_id")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sql != nil {
		return s.observeSQLMember(userID, nickname, card, role, source)
	}

	profile, err := s.loadProfileLocked()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	cleanNick := SanitizeProfileText(nickname)
	cleanCard := SanitizeProfileText(card)
	member, exists := profile.Members[userID]
	if !exists {
		member = &MemberProfile{
			UserID:      userID,
			Nickname:    cleanNick,
			Card:        cleanCard,
			Role:        NormalizeGroupRole(role),
			Source:      source,
			CreatedAt:   now,
			UpdatedAt:   now,
			LastSpokeAt: now,
		}
		profile.Members[userID] = member
	} else {
		member.LastSpokeAt = now
		member.UpdatedAt = now
		if cleanNick != "" {
			member.Nickname = cleanNick
		}
		if cleanCard != "" {
			member.Card = cleanCard
		}
		if r := NormalizeGroupRole(role); r != GroupRoleUnknown {
			member.Role = r
		}
		if source != "" && member.Source == "" {
			member.Source = source
		}
	}

	if err := s.saveProfileLocked(profile); err != nil {
		return nil, err
	}
	return member, nil
}

// UpdateGroupName updates the persistent group name if non-empty.
func (s *GroupStore) UpdateGroupName(name string) error {
	name = SanitizeProfileText(name)
	if name == "" {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sql != nil {
		return s.updateSQLGroupName(name)
	}

	profile, err := s.loadProfileLocked()
	if err != nil {
		return err
	}

	if profile.GroupName == name {
		return nil
	}
	profile.GroupName = name
	return s.saveProfileLocked(profile)
}

// UpdateMemberRole updates the role of a group member.
func (s *GroupStore) UpdateMemberRole(userID string, role GroupRole) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return errors.New("empty user_id")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sql != nil {
		return s.updateSQLMemberFields(userID, role, "", nil, true)
	}

	profile, err := s.loadProfileLocked()
	if err != nil {
		return err
	}

	member, exists := profile.Members[userID]
	if !exists {
		member = &MemberProfile{
			UserID:    userID,
			Role:      role,
			CreatedAt: time.Now(),
		}
		profile.Members[userID] = member
	}
	member.Role = role
	member.UpdatedAt = time.Now()
	return s.saveProfileLocked(profile)
}

// UpdateMemberPreferredName updates the preferred name and aliases of a group member.
func (s *GroupStore) UpdateMemberPreferredName(userID, preferredName string, aliases []string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return errors.New("empty user_id")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sql != nil {
		return s.updateSQLMemberFields(userID, "", preferredName, aliases, false)
	}

	profile, err := s.loadProfileLocked()
	if err != nil {
		return err
	}

	member, exists := profile.Members[userID]
	if !exists {
		member = &MemberProfile{
			UserID:    userID,
			CreatedAt: time.Now(),
		}
		profile.Members[userID] = member
	}

	member.PreferredName = strings.TrimSpace(preferredName)
	cleanAliases := make([]string, 0, len(aliases))
	seen := make(map[string]bool)
	for _, a := range aliases {
		trimmed := strings.TrimSpace(a)
		if trimmed != "" && !seen[trimmed] {
			seen[trimmed] = true
			cleanAliases = append(cleanAliases, trimmed)
		}
	}
	member.Aliases = cleanAliases
	member.UpdatedAt = time.Now()
	return s.saveProfileLocked(profile)
}

// SetObservedMemberPreferredName changes only the calling name of an existing
// member. When expected is non-nil, it applies only if the calling name has not
// changed since the caller took its snapshot. Reflection may also require its
// cited memories to remain unchanged at the time of the name update.
func (s *GroupStore) SetObservedMemberPreferredName(userID, preferredName string, expected *string, sourceSnapshots ...MemoryEntry) (bool, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return false, errors.New("empty user_id")
	}
	preferredName = SanitizeProfileText(preferredName)

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(sourceSnapshots) > 0 {
		brain, err := s.loadMemoryLocked()
		if err != nil {
			return false, err
		}
		currentByID := make(map[string]MemoryEntry, len(brain.Entries))
		for _, entry := range brain.Entries {
			currentByID[entry.ID] = entry
		}
		for _, snapshot := range sourceSnapshots {
			current, found := currentByID[snapshot.ID]
			if !found || !sameMergeSource(current, snapshot) {
				return false, nil
			}
		}
	}
	if s.sql != nil {
		return s.setSQLObservedMemberPreferredName(userID, preferredName, expected, sourceSnapshots)
	}

	profile, err := s.loadProfileLocked()
	if err != nil {
		return false, err
	}
	member := profile.Members[userID]
	if member == nil || (expected != nil && member.PreferredName != *expected) {
		return false, nil
	}
	if member.PreferredName == preferredName {
		return true, nil
	}
	member.PreferredName = preferredName
	member.UpdatedAt = time.Now()
	return true, s.saveProfileLocked(profile)
}

// loadMemoryLocked reads the group memory entries from disk.
func (s *GroupStore) loadMemoryLocked() (*BrainData, error) {
	return s.loadMemoryLockedContext(context.Background())
}

func (s *GroupStore) loadMemoryLockedContext(ctx context.Context) (*BrainData, error) {
	if s.sql != nil {
		brain, err := s.sql.loadContext(ctx)
		if err == nil {
			s.normalizeGroupBrain(brain)
		}
		return brain, err
	}
	data, err := os.ReadFile(s.memoryPath)
	if err != nil {
		if os.IsNotExist(err) {
			return &BrainData{Entries: []MemoryEntry{}}, nil
		}
		return nil, fmt.Errorf("read group memory: %w", err)
	}
	var brain BrainData
	if err := json.Unmarshal(data, &brain); err != nil {
		return nil, fmt.Errorf("parse group memory: %w", err)
	}
	s.normalizeGroupBrain(&brain)
	return &brain, nil
}

// normalizeGroupBrain retires member ownership without moving any record to a
// user scope. Sender and message IDs remain provenance, not access authority.
func (s *GroupStore) normalizeGroupBrain(brain *BrainData) {
	normalize := func(entry *MemoryEntry) {
		entry.ScopeType, entry.GroupID = ScopeGroup, s.groupID
		entry.Owner, entry.OwnerType = GroupOwnerExplicit, OwnerGroup
	}
	for i := range brain.Entries {
		normalize(&brain.Entries[i])
	}
	for i := range brain.MergeArchives {
		brain.MergeArchives[i].Owner = GroupOwnerExplicit
		for j := range brain.MergeArchives[i].Sources {
			normalize(&brain.MergeArchives[i].Sources[j])
		}
	}
}

// saveMemoryLocked writes the group memory data to disk atomically.
func (s *GroupStore) saveMemoryLocked(brain *BrainData) error {
	if s.sql != nil {
		return s.sql.save(brain)
	}
	data, err := json.MarshalIndent(brain, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal group memory: %w", err)
	}
	return s.atomicWriteFile(s.memoryPath, data)
}

// SaveGroupEntriesConditionallyContext atomically persists new entries with barriers and validator checks.
func (s *GroupStore) SaveGroupEntriesConditionallyContext(
	ctx context.Context,
	entries []MemoryEntry,
	validator func() bool,
) error {
	if len(entries) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if ctx != nil && ctx.Err() != nil {
		return ErrConditionFailed
	}
	if validator != nil && !validator() {
		return ErrConditionFailed
	}

	barrier := core.ExtractionBarrierFromContext(ctx)
	if barrier != nil {
		if !barrier.TryBeginCommit() {
			return ErrConditionFailed
		}
		defer barrier.EndCommit()
	}

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return err
	}

	now := time.Now()
	changedIDs := make(map[string]struct{}, len(entries))
	for i := range entries {
		incoming := &entries[i]
		incoming.ScopeType = ScopeGroup
		incoming.GroupID = s.groupID
		incoming.UpdatedAt = now
		if incoming.CreatedAt.IsZero() {
			incoming.CreatedAt = now
		}
		incoming.Owner, incoming.OwnerType = GroupOwnerExplicit, OwnerGroup

		matchedIdx := -1
		for idx, existing := range brain.Entries {
			if isSameGroupMemory(existing, *incoming) {
				matchedIdx = idx
				break
			}
		}

		if matchedIdx >= 0 {
			existing := &brain.Entries[matchedIdx]
			if existing.SourceMessageID == "" && incoming.SourceMessageID != "" {
				existing.SourceMessageID = incoming.SourceMessageID
			}
			if existing.SourceSenderID == "" && incoming.SourceSenderID != "" {
				existing.SourceSenderID = incoming.SourceSenderID
			}
			if existing.Evidence == "" && incoming.Evidence != "" {
				existing.Evidence = incoming.Evidence
			}
			if existing.Summary == "" && incoming.Summary != "" {
				existing.Summary = incoming.Summary
			}
			if len(incoming.Tags) > 0 {
				existing.Tags = mergeMemoryTags(existing.Tags, incoming.Tags)
			}
			existing.UpdatedAt = now
			incoming.ID = existing.ID
		} else {
			if incoming.ID == "" {
				incoming.ID = generateID()
			}
			brain.Entries = append(brain.Entries, *incoming)
		}
		changedIDs[incoming.ID] = struct{}{}
	}

	// Initial pre-commit verification before hook
	if ctx != nil && ctx.Err() != nil {
		return ErrConditionFailed
	}
	if barrier != nil && !barrier.IsValid() {
		return ErrConditionFailed
	}
	if validator != nil && !validator() {
		return ErrConditionFailed
	}

	// Test hook executes AFTER initial successful checks pass (deterministic regression test b)
	if s.beforeCommitHook != nil {
		s.beforeCommitHook()
	}

	// Final verification immediately before durable disk persistence
	if ctx != nil && ctx.Err() != nil {
		return ErrConditionFailed
	}
	if barrier != nil && !barrier.IsValid() {
		return ErrConditionFailed
	}
	if validator != nil && !validator() {
		return ErrConditionFailed
	}

	if s.sql != nil {
		changed := make([]MemoryEntry, 0, len(changedIDs))
		seenIDs := make(map[string]struct{}, len(brain.Entries))
		for _, entry := range brain.Entries {
			if _, duplicate := seenIDs[entry.ID]; duplicate {
				return fmt.Errorf("duplicate memory ID %s", entry.ID)
			}
			seenIDs[entry.ID] = struct{}{}
			if _, ok := changedIDs[entry.ID]; ok {
				changed = append(changed, entry)
			}
		}
		return s.sql.upsertEntries(changed)
	}
	return s.saveMemoryLocked(brain)
}

// PurgeDistilledEntries removes any distilled group memories matching messageID.
// It never purges entries by senderID alone, preserving historical memories and manual edits.
func (s *GroupStore) PurgeDistilledEntries(messageID string) error {
	if s == nil {
		return nil
	}
	msgID := strings.TrimSpace(messageID)
	if msgID == "" {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return err
	}

	var remaining []MemoryEntry
	removed := false
	for _, entry := range brain.Entries {
		if entry.Source == SourceDistill && entry.SourceMessageID == msgID {
			removed = true
			continue
		}
		remaining = append(remaining, entry)
	}

	if removed {
		brain.Entries = remaining
		return s.saveMemoryLocked(brain)
	}
	return nil
}

// SetBeforeCommitHook sets a test hook invoked right before disk persistence inside SaveGroupEntriesConditionallyContext.
func (s *GroupStore) SetBeforeCommitHook(hook func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beforeCommitHook = hook
}

// SaveEntry writes a single memory entry to the group store, updating entry.ID if matched with an existing entry.
func (s *GroupStore) SaveEntry(entry *MemoryEntry) error {
	if entry == nil {
		return errors.New("nil entry")
	}
	slice := []MemoryEntry{*entry}
	if err := s.SaveGroupEntriesConditionallyContext(context.Background(), slice, nil); err != nil {
		return err
	}
	*entry = slice[0]
	return nil
}

// Save writes a single memory entry to the group store.
func (s *GroupStore) Save(entry MemoryEntry) error {
	return s.SaveEntry(&entry)
}

// Search performs a keyword search across group memories.
func (s *GroupStore) Search(query string, limit int) ([]MemoryEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return nil, err
	}

	queryLower := strings.ToLower(query)
	var results []MemoryEntry
	for _, entry := range brain.Entries {
		if matchEntry(entry, queryLower) {
			results = append(results, entry)
			if limit > 0 && len(results) >= limit {
				break
			}
		}
	}
	return results, nil
}

// SearchByTags searches group memories by tags with scoring.
func (s *GroupStore) SearchByTags(tags []string, limit int) ([]MemoryEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return nil, err
	}

	type scored struct {
		entry MemoryEntry
		score float64
	}

	var scoredEntries []scored
	for _, entry := range brain.Entries {
		sc := tagMatchScore(entry, tags)
		if sc > 0 {
			scoredEntries = append(scoredEntries, scored{entry: entry, score: sc})
		}
	}

	sort.SliceStable(scoredEntries, func(i, j int) bool {
		return scoredEntries[i].score > scoredEntries[j].score
	})

	results := make([]MemoryEntry, 0, len(scoredEntries))
	for _, se := range scoredEntries {
		results = append(results, se.entry)
		if limit > 0 && len(results) >= limit {
			break
		}
	}
	return results, nil
}

// ListByOwner returns group memories matching the specified owner.
func (s *GroupStore) ListByOwner(owner string) ([]MemoryEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return nil, err
	}

	var results []MemoryEntry
	for _, entry := range brain.Entries {
		if OwnersMatch(entry.Owner, owner) {
			results = append(results, entry)
		}
	}
	return results, nil
}

// ListAll returns all memories in the group store.
func (s *GroupStore) ListAll() ([]MemoryEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return nil, err
	}
	return brain.Entries, nil
}

// GetByID returns a memory entry by ID.
func (s *GroupStore) GetByID(memoryID string) (MemoryEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return MemoryEntry{}, err
	}
	for _, entry := range brain.Entries {
		if entry.ID == memoryID {
			return entry, nil
		}
	}
	return MemoryEntry{}, fmt.Errorf("memory %s not found in group %s", memoryID, s.groupID)
}

// Delete removes a memory entry by ID.
func (s *GroupStore) Delete(memoryID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return err
	}

	for i, entry := range brain.Entries {
		if entry.ID == memoryID {
			brain.Entries = append(brain.Entries[:i], brain.Entries[i+1:]...)
			return s.saveMemoryLocked(brain)
		}
	}
	return fmt.Errorf("memory %s not found in group %s", memoryID, s.groupID)
}

// UpdateEntry updates an existing memory entry's content and tags.
// If an extracted or distilled entry's content is modified, it is explicitly reclassified
// as SourceManual so that edited content is not misrepresented as an automated source quote,
// while preserving Evidence, SourceMessageID, and SourceSenderID as historical attribution.
func (s *GroupStore) UpdateEntry(entry MemoryEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return err
	}

	for i, e := range brain.Entries {
		if e.ID == entry.ID {
			if brain.Entries[i].Content != entry.Content {
				if s.refreshEditedSummaries {
					brain.Entries[i].Summary = ""
				}
				brain.Entries[i].SummaryNeedsRefresh = true
				brain.Entries[i].Content = entry.Content
				if brain.Entries[i].Source == SourceExtract || brain.Entries[i].Source == SourceDistill {
					brain.Entries[i].Source = SourceManual
				}
			}
			brain.Entries[i].Tags = entry.Tags
			brain.Entries[i].UpdatedAt = time.Now()
			return s.saveMemoryLocked(brain)
		}
	}
	return fmt.Errorf("memory %s not found in group %s", entry.ID, s.groupID)
}

// IncrementAccessCount bumps the access count and updates the timestamp for the specified memory IDs.
func (s *GroupStore) IncrementAccessCount(memoryIDs ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sql != nil {
		return s.sql.incrementAccessCounts(memoryIDs)
	}

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return err
	}

	targetMap := make(map[string]bool, len(memoryIDs))
	for _, id := range memoryIDs {
		if id != "" {
			targetMap[id] = true
		}
	}
	if len(targetMap) == 0 {
		return nil
	}

	now := time.Now()
	changed := false
	for i, entry := range brain.Entries {
		if targetMap[entry.ID] {
			brain.Entries[i].AccessCount++
			brain.Entries[i].UpdatedAt = now
			changed = true
		}
	}

	if !changed {
		return nil
	}
	return s.saveMemoryLocked(brain)
}

// RecordRecall increments the access count and updates the timestamp for recalled memories.
func (s *GroupStore) RecordRecall(entries []MemoryEntry) error {
	if len(entries) == 0 {
		return nil
	}
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.ID != "" {
			ids = append(ids, e.ID)
		}
	}
	return s.IncrementAccessCount(ids...)
}

// SaveMergeArchive saves a merge archive to the group store.
func (s *GroupStore) SaveMergeArchive(archive MemoryMergeArchive) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return err
	}
	brain.MergeArchives = append(brain.MergeArchives, archive)
	return s.saveMemoryLocked(brain)
}

// ListMergeArchives returns all merge archives in the group store.
func (s *GroupStore) ListMergeArchives() ([]MemoryMergeArchive, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return nil, err
	}
	return brain.MergeArchives, nil
}

// ApplyReflection applies reflection results (outdated deletion) with optional snapshots.
func (s *GroupStore) ApplyReflection(
	outdatedIDs []string,
	snapshots ...map[string]MemoryEntry,
) ([]MemoryEntry, []string, error) {
	applied, err := s.applyReflectionWithMerges(nil, outdatedIDs, snapshots...)
	if err != nil {
		return nil, nil, err
	}
	return applied.Remaining, applied.RemovedIDs, nil
}

// applyReflectionWithMerges applies validated merge proposals and deletes outdated entries for this group.
func (s *GroupStore) applyReflectionWithMerges(
	merges []validatedMerge,
	outdatedIDs []string,
	snapshots ...map[string]MemoryEntry,
) (reflectionApplyResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var snapshotByID map[string]MemoryEntry
	if len(snapshots) > 0 {
		snapshotByID = snapshots[0]
	}

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return reflectionApplyResult{}, err
	}

	outdated := make(map[string]bool, len(outdatedIDs))
	for _, id := range outdatedIDs {
		outdated[id] = true
	}

	// A source mentioned by a merge must never be deleted as outdated in the same cycle
	for _, merge := range merges {
		for _, source := range merge.Sources {
			delete(outdated, source.ID)
		}
	}

	currentByID := make(map[string]MemoryEntry, len(brain.Entries))
	existingIDs := make(map[string]bool, len(brain.Entries))
	for _, entry := range brain.Entries {
		currentByID[entry.ID] = entry
		existingIDs[entry.ID] = true
	}

	now := time.Now()
	consumed := make(map[string]bool)
	mergedEntries := make([]MemoryEntry, 0, len(merges))
	archives := make([]MemoryMergeArchive, 0, len(merges))
	for _, merge := range merges {
		if len(merge.Sources) < 2 || len(merge.Sources) > maxMergeSources ||
			strings.TrimSpace(merge.Content) == "" || len([]rune(merge.Content)) > maxMergedContent ||
			len(merge.Tags) == 0 || len(merge.Tags) > maxMergedTags {
			continue
		}

		currentSources := make([]MemoryEntry, 0, len(merge.Sources))
		seenSources := make(map[string]bool, len(merge.Sources))
		valid := true
		for _, snapshot := range merge.Sources {
			current, ok := currentByID[snapshot.ID]
			if !ok || seenSources[current.ID] || consumed[current.ID] ||
				!sameMergeSource(current, snapshot) {
				valid = false
				break
			}
			seenSources[current.ID] = true
			currentSources = append(currentSources, current)
		}
		if !valid {
			continue
		}

		mergedID := generateID()
		for existingIDs[mergedID] {
			mergedID = generateID()
		}
		existingIDs[mergedID] = true

		mergedOwner := GroupOwnerExplicit

		merged := buildMergedEntry(mergedID, mergedOwner, merge, currentSources, now)
		merged.OwnerType = OwnerGroup
		merged.ScopeType = ScopeGroup
		merged.GroupID = s.groupID
		mergedEntries = append(mergedEntries, merged)
		archives = append(archives, MemoryMergeArchive{
			MergedID: mergedID,
			Owner:    mergedOwner,
			Sources:  currentSources,
			MergedAt: now,
		})
		for _, source := range currentSources {
			consumed[source.ID] = true
		}
	}

	remaining := make([]MemoryEntry, 0, len(brain.Entries))
	removedIDs := make([]string, 0, len(consumed)+len(outdated))
	actualOutdated := make([]string, 0, len(outdated))
	for _, entry := range brain.Entries {
		if consumed[entry.ID] {
			removedIDs = append(removedIDs, entry.ID)
			continue
		}
		if outdated[entry.ID] {
			if snapshotByID != nil {
				snap, ok := snapshotByID[entry.ID]
				if !ok || !sameMergeSource(entry, snap) {
					// The entry was concurrently modified (e.g. in UI) while reflection was running.
					// Preserve it instead of deleting it.
					remaining = append(remaining, entry)
					continue
				}
			}
			removedIDs = append(removedIDs, entry.ID)
			actualOutdated = append(actualOutdated, entry.ID)
			continue
		}
		remaining = append(remaining, entry)
	}

	remaining = append(remaining, mergedEntries...)
	brain.Entries = remaining
	brain.MergeArchives = append(brain.MergeArchives, archives...)

	if err := s.saveMemoryLocked(brain); err != nil {
		return reflectionApplyResult{}, err
	}

	mergedSourceCount := 0
	for _, archive := range archives {
		mergedSourceCount += len(archive.Sources)
	}

	return reflectionApplyResult{
		Remaining:         remaining,
		RemovedIDs:        removedIDs,
		OutdatedIDs:       actualOutdated,
		MergedEntries:     mergedEntries,
		MergedSourceCount: mergedSourceCount,
	}, nil
}

// ExportData exports the group memory data.
func (s *GroupStore) ExportData() (ExportData, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return ExportData{}, err
	}
	return ExportData{
		Version:    1,
		Entries:    brain.Entries,
		ExportedAt: time.Now(),
	}, nil
}

// ImportData imports memory data into the group store.
func (s *GroupStore) ImportData(data ExportData, overwrite bool) (int, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	brain, err := s.loadMemoryLocked()
	if err != nil {
		return 0, 0, err
	}

	existingByID := make(map[string]int, len(brain.Entries))
	for i, e := range brain.Entries {
		existingByID[e.ID] = i
	}

	imported, skipped := 0, 0
	now := time.Now()
	for _, entry := range data.Entries {
		entry.ScopeType = ScopeGroup
		entry.GroupID = s.groupID
		entry.Owner, entry.OwnerType = GroupOwnerExplicit, OwnerGroup
		if entry.CreatedAt.IsZero() {
			entry.CreatedAt = now
		}
		entry.UpdatedAt = now

		if idx, exists := existingByID[entry.ID]; exists {
			if overwrite {
				brain.Entries[idx] = entry
				imported++
			} else {
				skipped++
			}
		} else {
			brain.Entries = append(brain.Entries, entry)
			existingByID[entry.ID] = len(brain.Entries) - 1
			imported++
		}
	}

	if err := s.saveMemoryLocked(brain); err != nil {
		return 0, 0, err
	}
	return imported, skipped, nil
}

// RouteForOwner returns the remembered routing context for an owner.
func (s *GroupStore) RouteForOwner(owner string) core.RouteContext {
	s.routeMu.RLock()
	defer s.routeMu.RUnlock()
	if r, ok := s.routes[CanonicalOwner(owner)]; ok && (r.Platform != "" || r.GroupID != "") {
		return r
	}
	if r, ok := s.routes[GroupOwnerExplicit]; ok && (r.Platform != "" || r.GroupID != "") {
		return r
	}
	if r, ok := s.routes[s.groupID]; ok && (r.Platform != "" || r.GroupID != "") {
		return r
	}
	for _, r := range s.routes {
		if r.Platform != "" || r.GroupID != "" {
			return r
		}
	}
	return core.RouteContext{GroupID: s.groupID}
}

// RememberRoute records the routing context for an owner.
func (s *GroupStore) RememberRoute(owner string, route core.RouteContext) {
	s.routeMu.Lock()
	defer s.routeMu.Unlock()
	s.routes[CanonicalOwner(owner)] = route
	s.routes[GroupOwnerExplicit] = route
	if s.groupID != "" {
		s.routes[s.groupID] = route
	}
}

// isSameGroupMemory determines whether incoming is an idempotent duplicate of an existing memory.
// It is strictly limited to automatic duplicates of the SAME trusted source identity.
// Explicit/manual writes and distinct platform messages are never conflated or merged.
func isSameGroupMemory(existing, incoming MemoryEntry) bool {
	// Text and vision output are distinct sources even when their wording matches.
	if existing.SourceMedia != incoming.SourceMedia {
		return false
	}
	// 1. Explicit / manual incoming additions must never be deduplicated or merged.
	if incoming.Source == SourceManual {
		return false
	}

	// 2. Pure manual existing entry (no source message ID) must never match automatic incoming.
	if existing.Source == SourceManual && existing.SourceMessageID == "" {
		return false
	}

	// 3. Match by trusted SourceMessageID and Evidence/Content regardless of Owner.
	if existing.SourceMessageID != "" && incoming.SourceMessageID != "" {
		if existing.SourceMessageID != incoming.SourceMessageID {
			return false
		}
		if (existing.Evidence != "" && incoming.Evidence != "" && existing.Evidence == incoming.Evidence) ||
			(existing.Evidence != "" && incoming.Content != "" && existing.Evidence == incoming.Content) ||
			(existing.Content != "" && incoming.Evidence != "" && existing.Content == incoming.Evidence) ||
			(existing.Content != "" && incoming.Content != "" && existing.Content == incoming.Content) {
			return true
		}
		return false
	}

	// 4. When neither has SourceMessageID (e.g. legacy records or synthetic test entries without message IDs),
	// match only if both are automatic sources, have matching sender, and have matching content or evidence.
	if existing.SourceMessageID == "" && incoming.SourceMessageID == "" {
		if existing.Source == SourceManual || existing.SourceSenderID != incoming.SourceSenderID {
			return false
		}
		if existing.Evidence != "" && incoming.Evidence != "" && existing.Evidence == incoming.Evidence {
			return true
		}
		if existing.Content != "" && incoming.Content != "" && existing.Content == incoming.Content {
			return true
		}
	}

	return false
}

// mergeMemoryTags combines tags from existing and incoming records without duplicates.
func mergeMemoryTags(existing, incoming []string) []string {
	seen := make(map[string]bool)
	var res []string
	for _, t := range existing {
		t = strings.TrimSpace(t)
		if t != "" && !seen[t] {
			seen[t] = true
			res = append(res, t)
		}
	}
	for _, t := range incoming {
		t = strings.TrimSpace(t)
		if t != "" && !seen[t] {
			seen[t] = true
			res = append(res, t)
		}
	}
	return SanitizeTags(res)
}
