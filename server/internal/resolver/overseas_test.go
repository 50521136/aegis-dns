package resolver_test

import (
	"io"
	"log/slog"
	"net"
	"testing"

	dnsruntime "github.com/50521136/aegis-dns/server/internal/dns"
	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/resolver"
	"github.com/miekg/dns"
)

type routeWriter struct {
	dns.ResponseWriter
	response *dns.Msg
}

func (w *routeWriter) RemoteAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53001}
}
func (w *routeWriter) LocalAddr() net.Addr { return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53} }
func (w *routeWriter) WriteMsg(m *dns.Msg) error {
	w.response = m.Copy()
	return nil
}

func TestOverseasPoolIsolation(t *testing.T) {
	domestic := localResolver(t, dns.RcodeSuccess)
	overseas := localResolver(t, dns.RcodeServerFailure)
	for _, tc := range []struct {
		name string
		os   []string
		want int
	}{
		{"disabled", nil, dns.RcodeSuccess},
		{"invalid", []string{"invalid://bad.test"}, dns.RcodeServerFailure},
		{"unavailable", []string{overseas}, dns.RcodeServerFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := dnsruntime.NewRegistry(resolver.NewCache())
			t.Cleanup(func() { _ = reg.Close() })
			snap := &model.Snapshot{
				Version: 1, Schema: model.SnapshotSchema,
				Defaults: model.Defaults{
					Upstreams: []string{domestic}, FallbackUpstreams: []string{domestic},
					UpstreamsOS: tc.os, GfwDomains: []string{"overseas.test"},
				},
				Users: []model.UserSnap{
					{UserID: "standard", ClientID: "standard", Enabled: true},
					{UserID: "custom", ClientID: "custom", Enabled: true, Upstreams: []string{domestic}},
				},
			}
			if err := reg.Build(snap); err != nil {
				t.Fatal(err)
			}
			h := dnsruntime.NewHandler(reg, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			h.ApplyDefaults(snap.Defaults)
			check := func(id, name string, want int) {
				t.Helper()
				w := &routeWriter{}
				h.Handle(w, new(dns.Msg).SetQuestion(name, dns.TypeA), &dnsruntime.IdentifyHint{ClientID: id})
				if w.response == nil || w.response.Rcode != want {
					t.Errorf("client=%q name=%q expected %s, got %v", id, name, dns.RcodeToString[want], w.response)
				}
			}
			check("standard", "overseas.test.", tc.want)
			check("", "anonymous.overseas.test.", tc.want)
			check("standard", "domestic.test.", dns.RcodeSuccess)
			check("custom", "custom.overseas.test.", dns.RcodeSuccess)
			if tc.name == "invalid" {
				snap.Version++
				snap.Defaults.UpstreamsOS = []string{localResolver(t, dns.RcodeNameError)}
				if err := reg.Build(snap); err != nil {
					t.Fatal(err)
				}
				check("standard", "recovered.overseas.test.", dns.RcodeNameError)
			}
		})
	}
}
