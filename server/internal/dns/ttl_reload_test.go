package dns

import (
	"io"
	"log/slog"
	"sync"
	"testing"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/resolver"
	"github.com/miekg/dns"
)

func newReloadTestHandler(c *Cache) *Handler {
	return NewHandler(NewRegistry(resolver.NewCache()), c, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestTTLReloadReplacesCacheWithoutMutatingOldGeneration(t *testing.T) {
	old := NewCache(64, 60, 3600)
	h := newReloadTestHandler(old)
	d := model.Defaults{CacheSize: 64, CacheMinTTL: 120, CacheMaxTTL: 600}
	// Match the production loader callback order.
	h.ApplyDefaults(d)
	h.ResizeCache(d.CacheSize, d.CacheMinTTL, d.CacheMaxTTL)
	if h.Cache() == old {
		t.Fatal("TTL-only reload must replace the old cache generation")
	}
	if old.minTTL != 60 || old.maxTTL != 3600 {
		t.Fatal("reload modified the cache still owned by in-flight queries")
	}
	if got := h.Cache().ttlFor(answerFor(t, "reload.example", "192.0.2.2")); got != 120 {
		t.Fatalf("new TTL not applied: got %d, want 120", got)
	}
}

func TestTTLReloadConcurrentCacheWrites(t *testing.T) {
	old := NewCache(64, 60, 3600)
	h := newReloadTestHandler(old)
	req := new(dns.Msg)
	req.SetQuestion("reload.example.", dns.TypeA)
	key, _ := CacheKeyFrom("reload-user", req)
	resp := answerFor(t, "reload.example", "192.0.2.2")
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 1000 {
			old.Put(key, resp, req)
		}
	}()
	for i := range 1000 {
		d := model.Defaults{CacheSize: 64, CacheMinTTL: 60 + i%2, CacheMaxTTL: 3600}
		h.ApplyDefaults(d)
		h.ResizeCache(d.CacheSize, d.CacheMinTTL, d.CacheMaxTTL)
	}
	wg.Wait()
}
