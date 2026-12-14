package resolver

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AdguardTeam/dnsproxy/upstream"
	"github.com/miekg/dns"
)

// Run the bootstrap servers on distinct loopback ports. Replies are test data,
// never dial targets outside the local fixtures.
func serveBootstrap(t *testing.T, handler dns.HandlerFunc) string {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	srv := &dns.Server{PacketConn: conn, Handler: handler, NotifyStartedFunc: func() { close(started) }}
	done := make(chan error, 1)
	go func() { done <- srv.ActivateAndServe() }()
	<-started
	t.Cleanup(func() {
		if err := srv.Shutdown(); err != nil {
			t.Error(err)
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return conn.LocalAddr().String()
}

func replyIPs(w dns.ResponseWriter, req *dns.Msg, ips ...string) {
	resp := new(dns.Msg).SetReply(req)
	q := req.Question[0]
	h := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: dns.ClassINET, Ttl: 30}
	for _, raw := range ips {
		ip := netip.MustParseAddr(raw)
		switch {
		case q.Qtype == dns.TypeA && ip.Is4():
			resp.Answer = append(resp.Answer, &dns.A{Hdr: h, A: ip.AsSlice()})
		case q.Qtype == dns.TypeAAAA && ip.Is6():
			resp.Answer = append(resp.Answer, &dns.AAAA{Hdr: h, AAAA: ip.AsSlice()})
		}
	}
	_ = w.WriteMsg(resp)
}

func TestBootstrapFailover(t *testing.T) {
	for _, failure := range []string{"loopback", "nodata", "servfail", "timeout"} {
		t.Run(failure, func(t *testing.T) {
			var first, second atomic.Int32
			primary := serveBootstrap(t, func(w dns.ResponseWriter, req *dns.Msg) {
				first.Add(1)
				switch failure {
				case "loopback":
					replyIPs(w, req, "127.0.0.1", "::1")
				case "nodata":
					replyIPs(w, req)
				case "servfail":
					_ = w.WriteMsg(new(dns.Msg).SetRcode(req, dns.RcodeServerFailure))
				case "timeout":
					// Drop the request. The next server needs a share of the deadline.
				}
			})
			backup := serveBootstrap(t, func(w dns.ResponseWriter, req *dns.Msg) {
				second.Add(1)
				replyIPs(w, req, "192.0.2.17")
			})
			r := bootstrapResolver([]string{"invalid.test", "0.0.0.0", primary, backup})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			ips, err := r.LookupNetIP(ctx, "ip", "resolver.example.test.")
			if err != nil || len(ips) != 1 || ips[0].Unmap().String() != "192.0.2.17" || first.Load() == 0 || second.Load() == 0 {
				t.Fatalf("bootstrap failover: ips=%v err=%v primary=%d backup=%d", ips, err, first.Load(), second.Load())
			}
		})
	}
}

func TestBootstrapExcludesOnlyUnsafeAnswers(t *testing.T) {
	// Replace the system resolver with an offline fixture after selecting the default path.
	r := bootstrapResolver(nil)
	if len(r.servers) != 1 || r.servers[0] != net.DefaultResolver {
		t.Fatal("expected the system resolver when bootstrap is unset")
	}
	r.servers[0] = upstream.StaticResolver{
		netip.MustParseAddr("127.0.0.2"), netip.MustParseAddr("::1%lo"),
		netip.MustParseAddr("::ffff:127.0.0.3"), netip.MustParseAddr("0.0.0.0"), netip.MustParseAddr("::"),
		netip.MustParseAddr("10.1.2.3"), netip.MustParseAddr("fd00::1"), netip.MustParseAddr("192.0.2.1"),
	}
	want := []netip.Addr{netip.MustParseAddr("10.1.2.3"), netip.MustParseAddr("fd00::1"), netip.MustParseAddr("192.0.2.1")}
	got, err := r.LookupNetIP(t.Context(), "ip", "notlocalhost.example.test.")
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("mixed answer: %v, %v", got, err)
	}
	r.servers[0] = upstream.StaticResolver{netip.MustParseAddr("127.0.0.1")}
	for _, host := range []string{"LocalHost.", "proxy.localhost", "dns.local", "dns.home.arpa", "resolver", "127.0.0.1"} {
		got, err := r.LookupNetIP(t.Context(), "ip", host)
		if err != nil || len(got) != 1 || !got[0].IsLoopback() {
			t.Errorf("explicit local name %q: %v, %v", host, got, err)
		}
	}
	for _, host := range []string{"localhost.example.test", "notlocalhost.test", "dns-local.test"} {
		if got, err := r.LookupNetIP(t.Context(), "ip", host); !errors.Is(err, errBootstrapLoopback) || len(got) != 0 {
			t.Errorf("public name %q: %v, %v", host, got, err)
		}
	}
}

func TestBootstrapAllLoopbackThenRecover(t *testing.T) {
	var recovered atomic.Bool
	var first, second atomic.Int32
	primary := serveBootstrap(t, func(w dns.ResponseWriter, req *dns.Msg) {
		first.Add(1)
		if recovered.Load() {
			replyIPs(w, req, "192.0.2.22")
			return
		}
		replyIPs(w, req, "127.0.0.1")
	})
	backup := serveBootstrap(t, func(w dns.ResponseWriter, req *dns.Msg) {
		second.Add(1)
		replyIPs(w, req, "::1")
	})
	r := bootstrapResolver([]string{primary, backup})
	const host = "resolver.example.test."
	if got, err := r.LookupNetIP(t.Context(), "ip", host); !errors.Is(err, errBootstrapLoopback) || len(got) != 0 || first.Load() == 0 || second.Load() == 0 {
		t.Fatalf("expected both replies to be rejected: ips=%v err=%v primary=%d backup=%d", got, err, first.Load(), second.Load())
	}
	before := second.Load()
	recovered.Store(true)
	got, err := r.LookupNetIP(t.Context(), "ip", host)
	if err != nil || len(got) != 1 || got[0].Unmap().String() != "192.0.2.22" || second.Load() != before {
		t.Fatalf("expected recovery on first bootstrap: ips=%v err=%v backup=%d", got, err, second.Load())
	}
}
