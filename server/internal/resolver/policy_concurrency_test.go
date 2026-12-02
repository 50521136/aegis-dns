package resolver

import (
	"context"
	"sync"
	"testing"

	"github.com/miekg/dns"
)

type gatedUpstream struct {
	started chan struct{}
	release chan struct{}
}

func (u *gatedUpstream) Address() string { return "gated" }
func (u *gatedUpstream) Close() error    { return nil }
func (u *gatedUpstream) Exchange(ctx context.Context, req *dns.Msg) (*dns.Msg, error) {
	close(u.started)
	select {
	case <-u.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	resp := new(dns.Msg)
	resp.SetReply(req)
	resp.Rcode = dns.RcodeServerFailure
	return resp, nil
}

func TestExchangeUsesFallbackSnapshot(t *testing.T) {
	u := &gatedUpstream{started: make(chan struct{}), release: make(chan struct{})}
	p := newTestPool("hedge", u)
	old := newTestPool("hedge", &rcodeUpstream{addr: "old"})
	p.SetFallback(old)
	type result struct {
		src string
		err error
	}
	done := make(chan result, 1)
	go func() {
		_, src, err := p.ExchangeWithSource(context.Background(), testReq())
		done <- result{src: src, err: err}
	}()
	<-u.started
	p.SetFallback(newTestPool("hedge", &rcodeUpstream{addr: "new"}))
	close(u.release)
	got := <-done
	if got.err != nil || got.src != "old" {
		t.Fatalf("in-flight exchange must retain configuration snapshot: src=%q err=%v", got.src, got.err)
	}
}

func TestPoolConcurrentPolicyUpdates(t *testing.T) {
	p := newTestPool("parallel", &fakeUpstream{addr: "a", fail: true}, &fakeUpstream{addr: "b", fail: true})
	fb := newTestPool("hedge", &rcodeUpstream{addr: "fallback"})
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 1000; i++ {
			p.SetMode([]string{"hedge", "parallel", "fastest", "load_balance"}[i%4])
			p.SetFallback(fb)
			p.SetFallback(nil)
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 1000; i++ {
			_, _, _ = p.ExchangeWithSource(context.Background(), testReq())
			_ = p.Mode()
		}
	}()
	close(start)
	wg.Wait()
}
