package pluginresources

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
)

const cacheSweepInterval = time.Second

// CacheService is an in-memory, caller-scoped JSON cache with optional TTL.
// It is independent from persistent GORM KV storage and is never backed up.
type CacheService struct {
	mu      sync.Mutex
	entries map[string]map[string]cacheEntry
	now     func() time.Time
}

type cacheEntry struct {
	value     json.RawMessage
	expiresAt time.Time
}

func NewCacheService() *CacheService {
	return &CacheService{entries: make(map[string]map[string]cacheEntry), now: time.Now}
}

type CacheSetRequest struct {
	Key             string `json:"key"`
	Value           any    `json:"value"`
	TTLMilliseconds int64  `json:"ttlMilliseconds"`
}

type CacheKeyRequest struct {
	Key string `json:"key"`
}

func validateCacheKey(key string) error {
	if key == "" || len(key) > 256 || strings.IndexFunc(key, func(r rune) bool { return r == 0 }) >= 0 {
		return fmt.Errorf("%w: invalid cache key", pluginquota.ErrInvalid)
	}
	return nil
}

func (c *CacheService) handleSet(ctx context.Context, input any) (any, error) {
	var req CacheSetRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	owner, err := ownerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateCacheKey(req.Key); err != nil {
		return nil, err
	}
	if req.TTLMilliseconds < 0 {
		return nil, fmt.Errorf("%w: invalid ttl", pluginquota.ErrInvalid)
	}
	raw, err := json.Marshal(req.Value)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", pluginquota.ErrInvalid, err)
	}
	entry := cacheEntry{value: raw}
	if req.TTLMilliseconds > 0 {
		entry.expiresAt = c.now().Add(time.Duration(req.TTLMilliseconds) * time.Millisecond)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	bucket := c.entries[owner]
	if bucket == nil {
		bucket = make(map[string]cacheEntry)
		c.entries[owner] = bucket
	}
	bucket[req.Key] = entry
	return true, nil
}

func (c *CacheService) handleGet(ctx context.Context, input any) (any, error) {
	var req CacheKeyRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	owner, err := ownerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateCacheKey(req.Key); err != nil {
		return nil, err
	}
	c.mu.Lock()
	bucket := c.entries[owner]
	entry, ok := bucket[req.Key]
	if ok && !entry.expiresAt.IsZero() && !c.now().Before(entry.expiresAt) {
		delete(bucket, req.Key)
		ok = false
	}
	if !ok {
		c.mu.Unlock()
		return nil, nil
	}
	raw := append(json.RawMessage(nil), entry.value...)
	c.mu.Unlock()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	return value, nil
}

func (c *CacheService) handleDelete(ctx context.Context, input any) (any, error) {
	var req CacheKeyRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	owner, err := ownerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateCacheKey(req.Key); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	bucket := c.entries[owner]
	entry, ok := bucket[req.Key]
	if ok && !entry.expiresAt.IsZero() && !c.now().Before(entry.expiresAt) {
		delete(bucket, req.Key)
		return false, nil
	}
	if !ok {
		return false, nil
	}
	delete(bucket, req.Key)
	return true, nil
}

func (c *CacheService) handleClear(ctx context.Context, input any) (any, error) {
	var ignored struct{}
	if err := decodeInput(input, &ignored); err != nil {
		return nil, err
	}
	owner, err := ownerFromContext(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	bucket := c.entries[owner]
	now := c.now()
	count := int64(0)
	for _, entry := range bucket {
		if entry.expiresAt.IsZero() || now.Before(entry.expiresAt) {
			count++
		}
	}
	delete(c.entries, owner)
	return count, nil
}

// reclaimExpired removes all expired entries across owners and drops empty
// owner buckets so short-lived keys do not accumulate without reads.
func (c *CacheService) reclaimExpired() {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for owner, bucket := range c.entries {
		for key, entry := range bucket {
			if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
				delete(bucket, key)
			}
		}
		if len(bucket) == 0 {
			delete(c.entries, owner)
		}
	}
}

func cacheOperations(c *CacheService) map[string]pluginlife.Handler {
	return map[string]pluginlife.Handler{
		"set":    c.handleSet,
		"get":    c.handleGet,
		"delete": c.handleDelete,
		"clear":  c.handleClear,
	}
}

func cacheDefinition(cache *CacheService, version string) pluginlife.Definition {
	return pluginlife.Definition{
		ID: CachePluginID, Version: version, Source: pluginlife.Native,
		ProvidesServices: []string{CacheServiceName},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			if err := run.Every(cacheSweepInterval, func(context.Context) error {
				cache.reclaimExpired()
				return nil
			}); err != nil {
				return err
			}
			return run.ProvideService(CacheServiceName, cacheOperations(cache))
		},
	}
}
