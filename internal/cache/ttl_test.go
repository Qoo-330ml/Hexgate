package cache

import (
	"testing"
	"time"
)

func TestTTLCacheExpires(t *testing.T) {
	cache := NewTTLCache[string, string](20 * time.Millisecond)
	cache.Set("key", "value")
	if got, ok := cache.Get("key"); !ok || got != "value" {
		t.Fatalf("cache hit = %q, %v; want value, true", got, ok)
	}
	time.Sleep(30 * time.Millisecond)
	if _, ok := cache.Get("key"); ok {
		t.Fatal("cache hit after ttl expired")
	}
}

func TestTTLCacheWithoutTTL(t *testing.T) {
	cache := NewTTLCache[string, int](0)
	cache.Set("key", 1)
	time.Sleep(10 * time.Millisecond)
	if got, ok := cache.Get("key"); !ok || got != 1 {
		t.Fatalf("cache hit = %d, %v; want 1, true", got, ok)
	}
}
