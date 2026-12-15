package api

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/AdguardTeam/dnsproxy/upstream"
	"github.com/ameshkov/dnsstamps"
	"github.com/miekg/dns"
)

type stampProbeLookup func(context.Context, string, string) ([]netip.Addr, error)

func (f stampProbeLookup) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return f(ctx, network, host)
}

func TestDoHStampProbeUsesPinnedIPAndProvider(t *testing.T) {
	const host = "edge.localhost"
	paths := []string{"/edge/one/dns-query", "/edge/two/dns-query"}
	var requests [2]atomic.Int32
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{host},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, port, _ := net.SplitHostPort(r.Context().Value(http.LocalAddrContextKey).(net.Addr).String())
		pathIndex := -1
		for i, path := range paths {
			if r.URL.Path == path {
				pathIndex = i
				break
			}
		}
		if r.TLS.ServerName != host || r.Host != net.JoinHostPort(host, port) || pathIndex == -1 {
			t.Errorf("unexpected TLS name/HTTP request: %q %q %q", r.TLS.ServerName, r.Host, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		wire, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		var query dns.Msg
		if err != nil || query.Unpack(wire) != nil || len(query.Question) != 1 {
			t.Error("invalid DoH probe query")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		answer := new(dns.Msg).SetReply(&query)
		answer.Answer = []dns.RR{&dns.A{
			Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
			A:   net.IPv4(1, 1, 1, 1),
		}}
		body, err := answer.Pack()
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		requests[pathIndex].Add(1)
		_, _ = w.Write(body)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	server.StartTLS()
	defer server.Close()
	ip, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Certificate().VerifyHostname(host); err != nil {
		t.Fatal(err)
	}
	monitor := upstreamMonitor{clients: make(map[string]*probeClient)}
	defer monitor.close()
	settings := &model.GlobalSettings{UpstreamsOS: []string{"sdns://broken"}}
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	bootstrapCalls := atomic.Int32{}
	for i, path := range paths {
		stamp := dnsstamps.ServerStamp{Proto: dnsstamps.StampProtoTypeDoH, ProviderName: net.JoinHostPort(host, port), Path: path}
		if i == 0 {
			// dnsproxy uses the provider port with the stamp's IP, not the IP field's port.
			stamp.ServerAddrStr = net.JoinHostPort(ip, "1")
		}
		address := stamp.String()
		if i == 1 {
			address = "SDNS://" + strings.TrimPrefix(address, "sdns://")
		}
		settings.UpstreamsOS = append(settings.UpstreamsOS, address)
		client := newProbeClient(address, nil, upstreamSelf{})
		if client == nil {
			continue // collect will classify it as a skipped sample, failing the test.
		}
		client.lookup = stampProbeLookup(func(_ context.Context, network, name string) ([]netip.Addr, error) {
			if i == 0 || name != host || network != "ip" {
				t.Errorf("unexpected bootstrap lookup on line %d: %s %s", i, network, name)
				return nil, context.Canceled
			}
			bootstrapCalls.Add(1)
			return []netip.Addr{netip.MustParseAddr(ip)}, nil
		})
		client.http.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: roots}
		monitor.clients[address] = client
	}
	now := time.Now()
	rows := monitor.collect(t.Context(), settings, now)
	if len(rows) != 3 || rows[0].MS != probeSkipped || rows[1].MS < 0 || rows[2].MS < 0 {
		t.Fatalf("got %+v; want one skipped sample and two measured latencies", rows)
	}
	summary := summarizeUpstreams(rows, 1, now.Unix()-60, now.Unix(), 60).Summary
	if summary.Samples != 2 || summary.Skipped != 1 || summary.Mean == nil ||
		requests[0].Load() != 1 || requests[1].Load() != 1 || bootstrapCalls.Load() != 1 {
		t.Fatalf("unexpected samples, path counts or bootstrap calls: %+v, %d/%d, %d", summary,
			requests[0].Load(), requests[1].Load(), bootstrapCalls.Load())
	}
}

func TestDoHStampProbeDefaultAuthority(t *testing.T) {
	stamp := (&dnsstamps.ServerStamp{
		Proto:         dnsstamps.StampProtoTypeDoH,
		ServerAddrStr: "192.0.2.10:8443",
		ProviderName:  "example.com",
		Path:          "/edge/dns-query",
	}).String()
	production, err := upstream.AddressToUpstream(stamp, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer production.Close()
	client := newProbeClient(stamp, nil, upstreamSelf{})
	if client == nil {
		t.Fatal("valid stamp skipped")
	}
	defer client.close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := "https://" + r.Host + r.URL.Path; got != production.Address() || r.TLS.ServerName != "example.com" {
			t.Errorf("got %q with SNI %q, want %q with SNI example.com", got, r.TLS.ServerName, production.Address())
		}
		var query dns.Msg
		wire, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if err != nil || query.Unpack(wire) != nil {
			t.Error("invalid probe query")
			return
		}
		answer, err := new(dns.Msg).SetReply(&query).Pack()
		if err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(answer)
	}))
	defer server.Close()
	// Route only the TCP connection to the local fixture, keeping the real
	// request authority and normal certificate verification.
	transport := client.http.Transport.(*http.Transport)
	transport.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "example.com:443" {
			t.Errorf("dial target = %q, want example.com:443", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	query := new(dns.Msg).SetQuestion("www.example.com.", dns.TypeA)
	if reply, received := client.exchangeHTTPS(t.Context(), query); !received || reply == nil || !reply.Response {
		t.Fatal("no DNS reply from local TLS server")
	}
}

func TestDoHStampProbeSkipsUnusableTargets(t *testing.T) {
	self := upstreamSelf{
		domains: []string{"own.example"},
		ports:   map[string]bool{"443": true},
		local:   map[netip.Addr]bool{netip.MustParseAddr("192.0.2.20"): true},
	}
	valid := dnsstamps.ServerStamp{Proto: dnsstamps.StampProtoTypeDoH, ProviderName: "remote.example", Path: "/dns-query"}
	for _, tc := range []struct {
		name   string
		change func(*dnsstamps.ServerStamp)
	}{
		{"unsupported protocol", func(s *dnsstamps.ServerStamp) { s.Proto = dnsstamps.StampProtoTypeDoQ }},
		{"certificate hashes", func(s *dnsstamps.ServerStamp) { s.Hashes = [][]byte{make([]byte, 32)} }},
		{"empty provider", func(s *dnsstamps.ServerStamp) { s.ProviderName = "" }},
		{"provider with userinfo", func(s *dnsstamps.ServerStamp) { s.ProviderName = "name@remote.example" }},
		{"own host", func(s *dnsstamps.ServerStamp) { s.ProviderName = "client.own.example" }},
		{"own pinned listener", func(s *dnsstamps.ServerStamp) { s.ServerAddrStr = "192.0.2.20" }},
		{"public provider on loopback", func(s *dnsstamps.ServerStamp) { s.ServerAddrStr = "127.0.0.1:8443" }},
		{"unspecified pin", func(s *dnsstamps.ServerStamp) { s.ServerAddrStr = "0.0.0.0" }},
		{"non-numeric pin port", func(s *dnsstamps.ServerStamp) { s.ServerAddrStr = "192.0.2.10:bad" }},
		{"out-of-range pin port", func(s *dnsstamps.ServerStamp) { s.ServerAddrStr = "192.0.2.10:65536" }},
		{"empty pin port", func(s *dnsstamps.ServerStamp) { s.ServerAddrStr = "[2001:db8::10]:" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stamp := valid
			tc.change(&stamp)
			if client := newProbeClient(stamp.String(), nil, self); client != nil {
				client.close()
				t.Fatal("unusable stamp accepted")
			}
		})
	}
}
