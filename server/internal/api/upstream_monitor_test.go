package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/miekg/dns"
)

func TestUpstreamMonitor(t *testing.T) {
	s := newAutoTestServer(t)
	s.cfg.DataDir = t.TempDir()
	h := s.Handler()
	admin := bulkMemberToken(t, s, "monitor-admin", model.RoleAdmin)
	user := bulkMemberToken(t, s, "monitor-user", model.RoleUser)
	get := func(token, path string, code int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/v1/admin/"+path, nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("%s got %d: %s", path, w.Code, w.Body)
		}
		return w
	}
	get("", "upstream-monitor", 401)
	get(user, "upstream-monitor", 403)
	get(admin, "doh-monitor", 404)
	old := httptest.NewRecorder()
	h.ServeHTTP(old, httptest.NewRequest("PUT", "/api/v1/monitor/doh", nil))
	if old.Code != 404 {
		t.Fatalf("old upload returned %d", old.Code)
	}
	get(admin, "upstream-monitor?hours=10", 400)
	settings, err := s.store.GetSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	settings.UpstreamsCN = []string{"udp://127.0.0.1:53"}
	settings.UpstreamsOS = []string{"udp://127.0.0.1:54"}
	if err := s.store.SaveSettingsAndInvalidate(context.Background(), settings); err != nil {
		t.Fatal(err)
	}
	w := get(admin, "upstream-monitor?hours=1", 200)
	var result struct {
		Domestic struct {
			Configured int `json:"configured"`
			Summary    struct {
				Samples int `json:"samples"`
			} `json:"summary"`
		} `json:"domestic"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Domestic.Configured != 1 || result.Domestic.Summary.Samples != 0 {
		t.Fatalf("unexpected empty state: %+v (%v)", result, err)
	}
}

func TestUserUpstreamMonitor(t *testing.T) {
	s := newAutoTestServer(t)
	user := bulkMemberToken(t, s, "tenant-monitor", model.RoleUser)
	now := time.Now().Unix()
	s.upstreamMonitor.history = []upstreamSample{
		{now, 0, 10}, {now, 0, transportFailure}, {now, 0, probeSkipped},
		{now, 1, 80}, {now, 1, dnsFailure}, {now - 7200, 1, 40},
	}
	h := s.Handler()
	get := func(token, path string, code int) []byte {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/v1/"+path, nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("%s got %d: %s", path, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	get("", "stats/upstream-monitor", 401)
	get(user, "admin/upstream-monitor", 403)
	get(user, "stats/upstream-monitor?hours=10", 400)
	for _, tc := range []struct {
		query string
		count int
		mean  float64
	}{{"?hours=1", 2, 80}, {"?hours=6", 3, 60}, {"", 3, 60}} {
		data := get(user, "stats/upstream-monitor"+tc.query, 200)
		var result struct {
			Now      int64         `json:"now"`
			Domestic upstreamStats `json:"domestic"`
			Overseas upstreamStats `json:"overseas"`
		}
		dec := json.NewDecoder(strings.NewReader(string(data)))
		// The expected wire schema excludes configuration and skipped-probe diagnostics at every level.
		if strings.Contains(string(data), `"configured"`) || strings.Contains(string(data), `"monitored"`) || strings.Contains(string(data), `"skipped"`) {
			t.Fatalf("unexpected internal fields in user response: %s", data)
		}
		dec.DisallowUnknownFields()
		if err := dec.Decode(&result); err != nil {
			t.Fatal(err)
		}
		d, f := result.Domestic, result.Overseas
		if result.Now < now || d.Latest != now || len(d.Points) == 0 || len(f.Points) == 0 || d.Summary.Samples != 2 || d.Summary.Transport != 1 ||
			d.Summary.Mean == nil || *d.Summary.Mean != 10 || f.Summary.Samples != tc.count || f.Summary.DNS != 1 ||
			f.Summary.Mean == nil || *f.Summary.Mean != tc.mean {
			t.Fatalf("unexpected user summary: domestic=%+v overseas=%+v", d.Summary, f.Summary)
		}
	}
}

func TestSummarizeUpstreams(t *testing.T) {
	now := time.Now().Unix()
	rows := []upstreamSample{{now, 0, 1}, {now, 0, 2}, {now, 0, 3}, {now, 0, 4}, {now, 0, 90}, {now, 0, -1}, {now, 0, -2}, {now, 1, 500}, {now - 90000, 0, 900}}
	domestic := summarizeUpstreams(rows, 0, now-3600, now, 60)
	if domestic.Summary.Samples != 7 || domestic.Summary.Transport != 1 || domestic.Summary.DNS != 1 || *domestic.Summary.Mean != 20 || *domestic.Summary.P50 != 3 || *domestic.Summary.P95 != 90 || *domestic.Summary.P99 != 90 {
		t.Fatalf("wrong domestic summary: %+v", domestic.Summary)
	}
	foreign := summarizeUpstreams(rows, 1, now-3600, now, 60)
	if foreign.Summary.Samples != 1 || *foreign.Summary.P50 != 500 || len(foreign.Points) < 60 || foreign.Points[0].Mean != nil {
		t.Fatalf("wrong overseas summary or gap: %+v", foreign.Summary)
	}
}

func TestCollectUpstreamsFromRealDNSReplies(t *testing.T) {
	serve := func(rcode int) string {
		t.Helper()
		conn, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		server := &dns.Server{PacketConn: conn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
			resp := new(dns.Msg).SetRcode(req, rcode)
			if rcode == dns.RcodeSuccess {
				resp.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: req.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.ParseIP("1.1.1.1")}}
			}
			_ = w.WriteMsg(resp)
		})}
		ready := make(chan struct{})
		server.NotifyStartedFunc = func() { close(ready) }
		go server.ActivateAndServe()
		<-ready
		t.Cleanup(func() { _ = server.Shutdown() })
		return "udp://" + conn.LocalAddr().String()
	}
	var s upstreamMonitor
	loads := &model.GlobalSettings{UpstreamsCN: []string{serve(dns.RcodeSuccess)}, UpstreamsOS: []string{serve(dns.RcodeRefused), "unsupported://example.invalid"}}
	rows := s.collect(context.Background(), loads, time.Now())
	s.close()
	if len(rows) != 3 || rows[0].Group != 0 || rows[0].MS < 0 || rows[1].Group != 1 || rows[1].MS != dnsFailure || rows[2].MS != probeSkipped {
		t.Fatalf("unexpected wire results: %+v", rows)
	}
	path := t.TempDir() + "/history.json"
	if err := saveUpstreamHistory(path, rows); err != nil {
		t.Fatal(err)
	}
	got, err := loadUpstreamHistory(path, time.Now().Unix())
	if err != nil || len(got) != len(rows) || got[1] != rows[1] {
		t.Fatalf("cannot restore %+v: %v", got, err)
	}
}

func TestUpstreamProbeRejectsMismatchedReply(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wire, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		if err != nil {
			t.Error(err)
			return
		}
		q := new(dns.Msg)
		if err := q.Unpack(wire); err != nil {
			t.Error(err)
			return
		}
		resp := new(dns.Msg).SetReply(q)
		resp.Question[0].Name = "unrelated.example."
		data, _ := resp.Pack()
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(data)
	}))
	defer server.Close()
	client := newProbeClient(server.URL, nil, upstreamSelf{})
	client.http = server.Client()
	defer client.close()
	q := new(dns.Msg).SetQuestion("www.baidu.com.", dns.TypeA)
	if got := measureUpstream(context.Background(), client, q); got != dnsFailure {
		t.Fatalf("sample = %v; want DNS error", got)
	}
}

func TestUpstreamProbeDeadlineAndSelfGuard(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, e := listener.Accept()
		if e == nil {
			accepted <- conn
		}
		close(accepted)
	}()
	q := new(dns.Msg).SetQuestion("www.baidu.com.", dns.TypeA)
	client := newProbeClient("tcp://"+listener.Addr().String(), nil, upstreamSelf{})
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Millisecond)
	defer cancel()
	start := time.Now()
	if got := measureUpstream(ctx, client, q); got != transportFailure || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("sample %v returned in %s", got, time.Since(start))
	}
	if conn := <-accepted; conn != nil {
		_ = conn.Close()
	}
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	self := upstreamSelf{domains: []string{"dns.example"}, ports: map[string]bool{port: true}}
	if client := newProbeClient("https://client.dns.example/dns-query", nil, self); client != nil {
		t.Fatal("own host accepted")
	}
	if client := newProbeClient("tcp://"+listener.Addr().String(), nil, self); client != nil {
		t.Fatal("local listener accepted")
	}
}

func TestUpstreamHistoryDropsIncompleteRows(t *testing.T) {
	now := time.Now().Unix()
	path := t.TempDir() + "/history.json"
	data := fmt.Sprintf(`[{"t":%d,"g":0,"ms":0},{"t":%d,"ms":12},{"t":%d,"g":0},{"t":%d,"g":null,"ms":10}]`, now, now, now, now)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	rows, err := loadUpstreamHistory(path, now)
	if err != nil || len(rows) != 1 || rows[0].MS != 0 {
		t.Fatalf("history %+v, %v", rows, err)
	}
}

func TestUpstreamProbeShortWireIsDNSError(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write([]byte{1, 2, 3})
	}))
	defer server.Close()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	go func() {
		buf := make([]byte, 512)
		if _, addr, err := conn.ReadFrom(buf); err == nil {
			_, _ = conn.WriteTo([]byte{1, 2, 3}, addr)
		}
	}()
	client := newProbeClient("udp://"+conn.LocalAddr().String(), nil, upstreamSelf{})
	q := new(dns.Msg).SetQuestion("www.baidu.com.", dns.TypeA)
	if got := measureUpstream(context.Background(), client, q); got != dnsFailure {
		t.Fatalf("short UDP answer = %v", got)
	}
	client = newProbeClient(server.URL, nil, upstreamSelf{})
	client.http = server.Client()
	if got := measureUpstream(context.Background(), client, q); got != dnsFailure {
		t.Fatalf("short HTTPS answer = %v", got)
	}
}

func TestProbeBootstrapDoesNotDialOwnListener(t *testing.T) {
	for _, local := range []netip.Addr{netip.MustParseAddr("192.0.2.12"), netip.MustParseAddr("fe80::12%probe-test")} {
		t.Run(local.String(), func(t *testing.T) {
			self := upstreamSelf{ports: map[string]bool{"53": true}, local: map[netip.Addr]bool{local.WithZone(""): true}}
			for _, bootstrap := range [][]string{nil, {local.String()}} {
				r, ok := newProbeClient("https://example.com/dns-query", bootstrap, self).lookup.(*net.Resolver)
				if !ok || r.Dial == nil {
					t.Fatal("unguarded bootstrap resolver")
				}
				conn, err := r.Dial(context.Background(), "udp", net.JoinHostPort(local.String(), "53"))
				if conn != nil {
					_ = conn.Close()
					t.Fatal("dialed own bootstrap listener")
				}
				if err == nil || !strings.Contains(err.Error(), "own DNS listener") {
					t.Fatalf("bootstrap error = %v", err)
				}
			}
		})
	}
}
