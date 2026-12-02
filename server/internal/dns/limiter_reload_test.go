package dns

import (
	"net"
	"sync"
	"testing"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/miekg/dns"
)

type pausedLimiterWriter struct {
	benchWriter
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
	rcode   int
}

func (w *pausedLimiterWriter) RemoteAddr() net.Addr {
	w.once.Do(func() {
		close(w.entered)
		<-w.resume
	})
	return w.benchWriter.RemoteAddr()
}

func (w *pausedLimiterWriter) WriteMsg(m *dns.Msg) error {
	w.rcode = m.Rcode
	return nil
}

func TestTenantLimiterOldRequestCannotRestoreOldQPS(t *testing.T) {
	h := newReloadTestHandler(nil)
	d := model.Defaults{RateLimitQPS: 100, EnablePlainDNS: true, Upstreams: []string{"127.0.0.1:53001"}}
	if err := h.registry.Build(&model.Snapshot{
		Schema: model.SnapshotSchema, Version: 1, Defaults: d,
		Users: []model.UserSnap{{UserID: "stale", ClientID: "stale", Enabled: true, IPs: []string{"127.0.0.2/32"}}},
	}); err != nil {
		t.Fatal(err)
	}
	h.ApplyDefaults(d)
	w := &pausedLimiterWriter{entered: make(chan struct{}), resume: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := new(dns.Msg)
		req.SetQuestion("localhost.", dns.TypeA)
		h.Handle(w, req, &IdentifyHint{Proto: "udp"})
	}()
	<-w.entered // old defaults have been captured, but rate limiting has not run.
	d.RateLimitQPS = 1
	h.ApplyDefaults(d)
	for range 10 {
		if !h.allow("stale") {
			t.Fatal("new generation's initial burst unavailable")
		}
	}
	close(w.resume)
	<-done
	if w.rcode != dns.RcodeRefused {
		t.Errorf("old request bypassed the current exhausted limit: rcode=%d", w.rcode)
	}
	if h.allow("stale") {
		t.Error("old request restored old QPS and refilled the new generation")
	}
}

func TestTenantLimiterPicksUpIncreasedQPS(t *testing.T) {
	h := newReloadTestHandler(nil)
	h.ApplyDefaults(model.Defaults{RateLimitQPS: 1})
	for range 10 {
		if !h.allow("increased") {
			t.Fatal("initial burst should be available")
		}
	}
	if h.allow("increased") {
		t.Fatal("initial limiter should be exhausted")
	}
	h.ApplyDefaults(model.Defaults{RateLimitQPS: 100})
	for range 20 {
		if !h.allow("increased") {
			t.Fatal("existing tenant retained the exhausted old QPS/burst")
		}
	}
}

func TestTenantLimiterPicksUpDecreasedQPS(t *testing.T) {
	h := newReloadTestHandler(nil)
	h.ApplyDefaults(model.Defaults{RateLimitQPS: 100})
	if !h.allow("decreased") {
		t.Fatal("initial request should be allowed")
	}
	h.ApplyDefaults(model.Defaults{RateLimitQPS: 1})
	for range 10 {
		if !h.allow("decreased") {
			t.Fatal("new limiter should allow its configured burst")
		}
	}
	if h.allow("decreased") {
		t.Fatal("old high-QPS burst survived a lower rate setting")
	}
}

func TestTenantLimiterUnchangedDefaultsKeepBalance(t *testing.T) {
	h := newReloadTestHandler(nil)
	d := model.Defaults{RateLimitQPS: 1}
	h.ApplyDefaults(d)
	for range 10 {
		if !h.allow("unchanged") {
			t.Fatal("initial burst should be available")
		}
	}
	d.QueryTimeout = 1234
	h.ApplyDefaults(d)
	if h.allow("unchanged") {
		t.Fatal("unrelated settings refilled the exhausted bucket")
	}
	d.RateLimitQPS = 0
	h.ApplyDefaults(d)
	if !h.allow("unchanged") {
		t.Fatal("disabling rate limiting did not take effect")
	}
}

func TestTenantLimiterConcurrentConfigChanges(t *testing.T) {
	h := newReloadTestHandler(nil)
	h.ApplyDefaults(model.Defaults{RateLimitQPS: 1})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				h.allow("concurrent")
			}
		}()
	}
	for i := range 200 {
		h.ApplyDefaults(model.Defaults{RateLimitQPS: i%5 + 1})
	}
	wg.Wait()
}
