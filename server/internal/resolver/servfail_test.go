package resolver

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/miekg/dns"
)

type rcodeUpstream struct {
	addr  string
	rcode int
	calls atomic.Int64
}

func (u *rcodeUpstream) Address() string { return u.addr }
func (u *rcodeUpstream) Close() error    { return nil }
func (u *rcodeUpstream) Exchange(_ context.Context, req *dns.Msg) (*dns.Msg, error) {
	u.calls.Add(1)
	resp := new(dns.Msg)
	resp.SetReply(req)
	resp.Rcode = u.rcode
	return resp, nil
}

type cycleUpstream struct {
	calls atomic.Int64
}

func (u *cycleUpstream) Address() string { return "cycle" }
func (u *cycleUpstream) Close() error    { return nil }
func (u *cycleUpstream) Exchange(_ context.Context, req *dns.Msg) (*dns.Msg, error) {
	resp := new(dns.Msg)
	resp.SetReply(req)
	// Bound a broken recursive implementation so the regression fails safely.
	if u.calls.Add(1) == 1 {
		resp.Rcode = dns.RcodeServerFailure
	}
	return resp, nil
}

func TestFallbackCyclesDoNotRepeatPools(t *testing.T) {
	for _, self := range []bool{true, false} {
		t.Run(map[bool]string{true: "self", false: "indirect"}[self], func(t *testing.T) {
			u := &cycleUpstream{}
			p := newTestPool("hedge", u)
			if self {
				p.SetFallback(p)
			} else {
				other := newTestPool("hedge", &rcodeUpstream{addr: "other", rcode: dns.RcodeServerFailure})
				p.SetFallback(other)
				other.SetFallback(p)
			}
			resp, _, err := p.ExchangeWithSource(context.Background(), testReq())
			if err != nil || resp == nil || resp.Rcode != dns.RcodeServerFailure || u.calls.Load() != 1 {
				t.Fatalf("cycle must retain SERVFAIL without revisiting pools: resp=%v err=%v calls=%d", resp, err, u.calls.Load())
			}
		})
	}
}

func TestServfailRetriesOtherMainUpstreams(t *testing.T) {
	for _, mode := range []string{"hedge", "load_balance", "parallel", "fastest"} {
		t.Run(mode, func(t *testing.T) {
			bad := &rcodeUpstream{addr: "servfail", rcode: dns.RcodeServerFailure}
			good := &rcodeUpstream{addr: "good"}
			p := newTestPool(mode, bad, good)
			resp, src, err := p.ExchangeWithSource(context.Background(), testReq())
			if err != nil || resp == nil || resp.Rcode != dns.RcodeSuccess || src != "good" {
				t.Fatalf("SERVFAIL must try another main upstream: resp=%v src=%q err=%v", resp, src, err)
			}
		})
	}
}

func TestServfailActivatesFallback(t *testing.T) {
	for _, mode := range []string{"hedge", "load_balance", "parallel", "fastest"} {
		for _, count := range []int{1, 3} {
			t.Run(mode+"/"+string(rune('0'+count)), func(t *testing.T) {
				p := newTestPool(mode)
				for i := 0; i < count; i++ {
					u := &rcodeUpstream{addr: "servfail", rcode: dns.RcodeServerFailure}
					p.ups = append(p.ups, u)
					p.scores = append(p.scores, &upstreamScore{})
				}
				backup := &rcodeUpstream{addr: "fallback"}
				p.SetFallback(newTestPool(mode, backup))
				resp, src, err := p.ExchangeWithSource(context.Background(), testReq())
				if err != nil || resp == nil || resp.Rcode != dns.RcodeSuccess || src != "fallback" {
					t.Fatalf("all SERVFAIL must activate fallback: resp=%v src=%q err=%v", resp, src, err)
				}
			})
		}
	}
}

func TestServfailPreservedWithoutUsableFallback(t *testing.T) {
	for _, mode := range []string{"hedge", "load_balance", "parallel", "fastest"} {
		for _, fallback := range []string{"none", "error", "servfail"} {
			t.Run(mode+"/"+fallback, func(t *testing.T) {
				a := &rcodeUpstream{addr: "a", rcode: dns.RcodeServerFailure}
				b := &rcodeUpstream{addr: "b", rcode: dns.RcodeServerFailure}
				p := newTestPool(mode, a, b)
				switch fallback {
				case "error":
					p.SetFallback(newTestPool(mode, &fakeUpstream{addr: "dead", fail: true}))
				case "servfail":
					p.SetFallback(newTestPool(mode, &rcodeUpstream{addr: "backup", rcode: dns.RcodeServerFailure}))
				}
				resp, src, err := p.ExchangeWithSource(context.Background(), testReq())
				if err != nil || resp == nil || resp.Rcode != dns.RcodeServerFailure || src == "" {
					t.Fatalf("must retain SERVFAIL when no useful fallback: resp=%v src=%q err=%v", resp, src, err)
				}
			})
		}
	}
}

func TestNonServfailRepliesDoNotRetry(t *testing.T) {
	for _, mode := range []string{"hedge", "load_balance", "parallel", "fastest"} {
		for _, code := range []int{dns.RcodeNameError, dns.RcodeRefused, dns.RcodeFormatError} {
			t.Run(mode+"/"+dns.RcodeToString[code], func(t *testing.T) {
				answer := &rcodeUpstream{addr: "answer", rcode: code}
				backup := &rcodeUpstream{addr: "fallback"}
				p := newTestPool(mode, answer)
				p.SetFallback(newTestPool(mode, backup))
				resp, src, err := p.ExchangeWithSource(context.Background(), testReq())
				if err != nil || resp == nil || resp.Rcode != code || src != "answer" {
					t.Fatalf("non-SERVFAIL reply must be preserved: resp=%v src=%q err=%v", resp, src, err)
				}
				if backup.calls.Load() != 0 || p.scores[0].failures.Load() != 0 {
					t.Fatal("non-SERVFAIL reply triggered fallback or failure tracking")
				}
			})
		}
	}
}
