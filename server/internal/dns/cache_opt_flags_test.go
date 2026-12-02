package dns

import (
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestCacheHitPreservesOPTFlags(t *testing.T) {
	for _, flags := range []uint32{0, 0x8000, 0x01008000} {
		t.Run(itoa(int(flags)), func(t *testing.T) {
			c := NewCache(64, 0, 3600)
			req := new(dns.Msg)
			req.SetQuestion("flags.example.", dns.TypeA)
			req.SetEdns0(1232, flags&0x8000 != 0)
			resp := answerFor(t, "flags.example", "192.0.2.1")
			resp.Extra = []dns.RR{&dns.OPT{Hdr: dns.RR_Header{
				Name: ".", Rrtype: dns.TypeOPT, Class: 4096, Ttl: flags,
			}}}
			key, _ := CacheKeyFrom("flags-user", req)
			if !c.Put(key, resp, req) {
				t.Fatal("cache write failed")
			}
			// Advance the cached age without sleeping or changing expiration.
			shard := c.shardFor(key)
			shard.mu.Lock()
			shard.items[key].Value.(*cacheItem).entry.storedAt = time.Now().Add(-2 * time.Second)
			shard.mu.Unlock()
			got, hit := c.Get(key, req)
			if !hit || got.IsEdns0() == nil {
				t.Fatal("expected cached EDNS response")
			}
			if actual := got.IsEdns0().Hdr.Ttl; actual != flags {
				t.Fatalf("OPT flags were aged as a TTL: got %#x, want %#x", actual, flags)
			}
			if got.IsEdns0().UDPSize() != 1232 {
				t.Fatal("OPT payload size was not aligned to current request")
			}
			if got.Answer[0].Header().Ttl >= 60 {
				t.Fatal("ordinary answer TTL was not aged")
			}
		})
	}
}
