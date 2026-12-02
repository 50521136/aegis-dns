package resolver_test

import (
	"context"
	"net"
	"testing"

	dnsruntime "github.com/50521136/aegis-dns/server/internal/dns"
	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/resolver"
	"github.com/miekg/dns"
)

func localResolver(t *testing.T, rcode int) string {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	srv := &dns.Server{
		PacketConn:        conn,
		NotifyStartedFunc: func() { close(started) },
		Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
			resp := new(dns.Msg)
			resp.SetReply(req)
			resp.Rcode = rcode
			_ = w.WriteMsg(resp)
		}),
	}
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

func TestRegistryIncrementalRetainsActualPolicyTransports(t *testing.T) {
	for _, change := range []string{"main", "fallback", "overseas"} {
		t.Run(change, func(t *testing.T) {
			main := localResolver(t, dns.RcodeServerFailure)
			fallback := localResolver(t, dns.RcodeSuccess)
			overseas := localResolver(t, dns.RcodeSuccess)
			replacement := localResolver(t, dns.RcodeSuccess)
			cache := resolver.NewCache()
			t.Cleanup(func() { _ = cache.Close() })
			reg := dnsruntime.NewRegistry(cache)
			snap := &model.Snapshot{
				Version: 1, Schema: model.SnapshotSchema,
				Defaults: model.Defaults{
					Upstreams: []string{main}, FallbackUpstreams: []string{fallback},
					UpstreamsOS: []string{overseas}, UpstreamMode: "hedge",
				},
				Users: []model.UserSnap{
					{UserID: "kept", ClientID: "kept", Enabled: true},
					{UserID: "changed", ClientID: "changed", Enabled: true},
				},
			}
			if err := reg.Build(snap); err != nil {
				t.Fatal(err)
			}
			old := reg.Load().LookupClientID("kept")
			snap.Version = 2
			snap.ChangedUsers = []string{"changed"}
			switch change {
			case "main":
				snap.Defaults.Upstreams = []string{replacement}
			case "fallback":
				snap.Defaults.FallbackUpstreams = []string{replacement}
			case "overseas":
				snap.Defaults.UpstreamsOS = []string{replacement}
			}
			if err := reg.Build(snap); err != nil {
				t.Fatal(err)
			}
			kept := reg.Load().LookupClientID("kept")
			if kept != old {
				t.Fatal("incremental reload unexpectedly replaced unchanged runtime")
			}
			for name, p := range map[string]*resolver.Pool{"main+fallback": kept.Pool, "overseas": kept.PoolOverseas} {
				req := new(dns.Msg)
				req.SetQuestion("example.test.", dns.TypeA)
				resp, _, err := p.ExchangeWithSource(context.Background(), req)
				if err != nil || resp == nil || resp.Rcode != dns.RcodeSuccess {
					t.Errorf("%s transport was reclaimed during incremental reload: resp=%v err=%v", name, resp, err)
				}
			}
		})
	}
}
