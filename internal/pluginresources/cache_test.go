package pluginresources

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

func newCacheTestHarness(t *testing.T) (*CacheService, CacheClient, *pluginlife.Manager) {
	t.Helper()
	ctx := t.Context()
	cache := NewCacheService()
	manager := pluginlife.New(ctx, nil)
	if err := manager.Register(ctx, cacheDefinition(cache, "test"), true); err != nil {
		t.Fatal(err)
	}
	client := addCacheTestConsumer(t, manager, "cache-owner")
	return cache, client, manager
}

func addCacheTestConsumer(t *testing.T, manager *pluginlife.Manager, id string) CacheClient {
	t.Helper()
	ready := make(chan CacheClient, 1)
	def := pluginlife.Definition{
		ID: id, Version: "1", Source: pluginlife.Local, RequiresServices: []string{CacheServiceName},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			select {
			case ready <- CacheForRun(run):
			default:
			}
			return nil
		},
	}
	if err := manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	select {
	case client := <-ready:
		return client
	case <-time.After(5 * time.Second):
		t.Fatalf("cache consumer %s did not activate", id)
		return CacheClient{}
	}
}

func TestCacheClearDoesNotCountExpired(t *testing.T) {
	ctx := t.Context()
	cache, client, manager := newCacheTestHarness(t)
	defer manager.Close()
	if err := client.Set(ctx, "live", 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "expired-1", 1, 5); err != nil {
		t.Fatal(err)
	}
	if err := client.Set(ctx, "expired-2", 2, 5); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	count, err := client.Clear(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("clear counted expired entries: got %d, want 1", count)
	}
	if value, err := client.Get(ctx, "live"); err != nil || value != nil {
		t.Fatalf("clear left value: %#v err=%v", value, err)
	}
	cache.mu.Lock()
	_, exists := cache.entries["cache-owner"]
	cache.mu.Unlock()
	if exists {
		t.Fatal("clear left owner bucket allocated")
	}
}

func TestCacheSweepReclaimsWithoutReadsAndStopsOnClose(t *testing.T) {
	ctx := t.Context()
	cache, owner1, manager := newCacheTestHarness(t)
	defer manager.Close()
	owner2 := addCacheTestConsumer(t, manager, "cache-other")
	churn := addCacheTestConsumer(t, manager, "cache-churn")

	start := time.Now()
	const many = 400
	for i := 0; i < many; i++ {
		if err := owner1.Set(ctx, fmt.Sprintf("message-%d", i), i, 15); err != nil {
			t.Fatal(err)
		}
	}
	if err := owner2.Set(ctx, "live", map[string]any{"keep": true}, 0); err != nil {
		t.Fatal(err)
	}
	if err := owner2.Set(ctx, "expired", "bye", 15); err != nil {
		t.Fatal(err)
	}
	if err := owner2.Set(ctx, "refresh", "old", 30); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := owner2.Set(ctx, "refresh", "new", 5000); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			deadline := time.Now().Add(1100 * time.Millisecond)
			for i := 0; time.Now().Before(deadline); i++ {
				key := fmt.Sprintf("churn-%d-%d", g, i)
				_ = churn.Set(ctx, key, i, 1)
				_, _ = churn.Get(ctx, key)
				_, _ = churn.Delete(ctx, key)
				time.Sleep(time.Millisecond)
			}
		}(g)
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed < 1400*time.Millisecond {
		time.Sleep(1400*time.Millisecond - elapsed)
	}

	cache.mu.Lock()
	_, owner1Exists := cache.entries["cache-owner"]
	owner1Count := len(cache.entries["cache-owner"])
	owner2Bucket := cache.entries["cache-other"]
	_, liveOK := owner2Bucket["live"]
	_, expiredOK := owner2Bucket["expired"]
	refreshed, refreshOK := owner2Bucket["refresh"]
	cache.mu.Unlock()
	if owner1Exists || owner1Count != 0 {
		t.Fatalf("expired entries retained without reads: owner exists=%t count=%d", owner1Exists, owner1Count)
	}
	if expiredOK {
		t.Fatal("expired owner2 entry retained")
	}
	if !liveOK || !refreshOK || string(refreshed.value) != `"new"` {
		t.Fatalf("non-expiring/refreshed entries lost: live=%t refresh=%t value=%s", liveOK, refreshOK, refreshed.value)
	}
	if value, err := owner2.Get(ctx, "expired"); err != nil || value != nil {
		t.Fatalf("expired get = %#v err=%v", value, err)
	}
	if value, err := owner2.Get(ctx, "refresh"); err != nil || value != "new" {
		t.Fatalf("refreshed get = %#v err=%v", value, err)
	}
	if _, err := owner2.Get(ctx, "live"); err != nil {
		t.Fatalf("live get err=%v", err)
	}

	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	cache.mu.Lock()
	cache.entries["after-close"] = map[string]cacheEntry{
		"k": {value: json.RawMessage(`"v"`), expiresAt: time.Now().Add(-time.Second)},
	}
	cache.mu.Unlock()
	time.Sleep(1200 * time.Millisecond)
	cache.mu.Lock()
	_, stillThere := cache.entries["after-close"]["k"]
	cache.mu.Unlock()
	if !stillThere {
		t.Fatal("cache sweeper continued after lifecycle close")
	}
}
