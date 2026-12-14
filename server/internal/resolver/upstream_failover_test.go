package resolver

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ameshkov/dnsstamps"
	"github.com/miekg/dns"
)

func TestEncryptedBootstrapIsolation(t *testing.T) {
	var handshakes atomic.Int32
	var sentName atomic.Value
	local := httptest.NewUnstartedServer(nil)
	local.Config.ErrorLog = log.New(io.Discard, "", 0)
	local.TLS = &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		handshakes.Add(1)
		sentName.Store(hello.ServerName)
		return nil, nil
	}}
	local.StartTLS()
	t.Cleanup(local.Close)
	_, port, err := net.SplitHostPort(local.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	bootstrap := serveBootstrap(t, func(w dns.ResponseWriter, req *dns.Msg) { replyIPs(w, req, "127.0.0.1") })
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	for _, tc := range []struct {
		scheme, host string
		local        bool
	}{
		{"https", "public.example.test", false},
		{"tls", "public.example.test", false},
		{"quic", "public.example.test", false},
		{"h3", "public.example.test", false},
		{"https", "127.0.0.1", true},
		{"https", "resolver.localhost", true},
	} {
		addr := tc.scheme + "://test-user:test-pass@" + net.JoinHostPort(tc.host, port) + "/private-path?token=secret-query#private-fragment"
		p, err := NewPool([]string{addr}, []string{bootstrap})
		if err != nil {
			t.Fatal(err)
		}
		before := handshakes.Load()
		_, src, err := p.ExchangeWithSource(t.Context(), testReq())
		_ = p.Close()
		if tc.local {
			var certError *tls.CertificateVerificationError
			if !errors.As(err, &certError) || handshakes.Load() <= before {
				t.Fatalf("explicit local %s must connect and verify TLS, got %v", tc.host, err)
			}
			if tc.host == "resolver.localhost" && sentName.Load() != tc.host {
				t.Fatalf("SNI changed to %v", sentName.Load())
			}
		} else if !errors.Is(err, errBootstrapLoopback) || handshakes.Load() != before {
			t.Fatalf("%s must stop before connecting to loopback, got %v", tc.scheme, err)
		}
		out := src + err.Error() + buf.String()
		for _, sensitive := range []string{"private-", "test-user", "test-pass", "secret-query", "?dns="} {
			if strings.Contains(out, sensitive) {
				t.Errorf("%s exposed URL data in source, error or logs", tc.scheme)
			}
		}
		buf.Reset()
	}
	if _, err := NewPool([]string{"invalid://test-user:test-pass@bad.test"}, nil); err == nil || strings.Contains(err.Error(), "test-pass") {
		t.Error("invalid upstream must fail without disclosing the URL")
	}
}

func TestFailoverCooldownRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		defer slog.SetDefault(old)
		primary := &fakeUpstream{addr: "https://test-user:test-pass@primary.test/private-path", fail: true}
		backup := &fakeUpstream{addr: "backup"}
		p := newTestPool("hedge", primary, backup)
		check := func(want string) {
			t.Helper()
			resp, src, err := p.ExchangeWithSource(t.Context(), testReq())
			if err != nil || resp == nil || resp.Rcode != dns.RcodeSuccess || src != want {
				t.Fatalf("expected %s, got src=%q err=%v", want, src, err)
			}
		}
		for range failureThreshold {
			check(backup.addr)
		}
		primary.fail = false
		check(backup.addr)
		if !p.inCooldown(0) || primary.calls.Load() != failureThreshold {
			t.Fatal("cooldown did not skip the failed upstream")
		}
		time.Sleep(upstreamCooldown)
		check(primary.addr)
		if p.scores[0].failures.Load() != 0 || p.scores[0].cooldownUntil.Load() != 0 {
			t.Fatal("healthy response must clear the failure streak and cooldown")
		}
		if out := buf.String(); strings.Count(out, "进入冷却") != 1 || strings.Count(out, "已恢复") != 1 || strings.Contains(out, "test-pass") || strings.Contains(out, "private-path") {
			t.Fatal("need one credential-free cooldown and recovery log per transition")
		}
	})
}

func TestEncryptedBootstrapFailsOverWithinPool(t *testing.T) {
	loopback := func(w dns.ResponseWriter, req *dns.Msg) { replyIPs(w, req, "127.0.0.1") }
	servers := []string{serveBootstrap(t, loopback), serveBootstrap(t, loopback)}
	// A loopback DNS answer to the user's question must pass through unchanged.
	local := serveBootstrap(t, loopback)
	_, port, err := net.SplitHostPort(local)
	if err != nil {
		t.Fatal(err)
	}
	backup := net.JoinHostPort("backup.example.test", port)
	for _, mode := range []string{"hedge", "fastest", "load_balance", "parallel"} {
		t.Run(mode, func(t *testing.T) {
			p, err := NewPool([]string{"https://public.example.test:" + port + "/dns-query", "udp://" + backup}, servers)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Close() })
			p.SetMode(mode)
			resp, source, err := p.ExchangeWithSource(t.Context(), testReq())
			if err != nil || source != backup || resp == nil || len(resp.Answer) != 1 || !resp.Answer[0].(*dns.A).A.IsLoopback() {
				t.Fatalf("expected an unmodified answer from the second upstream: resp=%v src=%q err=%v", resp, source, err)
			}
		})
	}
}

func TestHedgeRefillsSlotAfterFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := &fakeUpstream{addr: "slow", delay: time.Second}
		failed := &fakeUpstream{addr: "failed", fail: true}
		healthy := &fakeUpstream{addr: "healthy"}
		p := newTestPool("hedge", slow, failed, healthy)
		ctx, cancel := context.WithTimeout(t.Context(), HedgeDelay+100*time.Millisecond)
		defer cancel()
		_, src, err := p.ExchangeWithSource(ctx, testReq())
		if err != nil || src != healthy.addr || failed.calls.Load() != 1 {
			t.Fatalf("third upstream must use the free slot while the first is pending: src=%q err=%v", src, err)
		}
	})
}

func TestUpstreamLogAtInfoLevel(t *testing.T) {
	var buf bytes.Buffer
	l := upstreamLogger(slog.New(slog.NewTextHandler(&buf, nil))).With("addr", "https://resolver.test/private-path")
	l.Error("response received", "status", "context canceled")
	l.Error("response received", "status", "context deadline exceeded")
	if out := buf.String(); strings.Count(out, "level=ERROR") != 1 || !strings.Contains(out, "deadline exceeded") || strings.Contains(out, "context canceled") || strings.Contains(out, "private-path") {
		t.Fatal("expected one sanitized timeout and no canceled request at info level")
	}
}

func TestPublicEncryptedStampCannotPinLoopback(t *testing.T) {
	var handshakes atomic.Int32
	server := httptest.NewUnstartedServer(nil)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		handshakes.Add(1)
		return nil, nil
	}}
	server.StartTLS()
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	for name, proto := range map[string]dnsstamps.StampProtoType{
		"doh": dnsstamps.StampProtoTypeDoH,
		"dot": dnsstamps.StampProtoTypeTLS,
		"doq": dnsstamps.StampProtoTypeDoQ,
	} {
		t.Run(name, func(t *testing.T) {
			stamp := (&dnsstamps.ServerStamp{
				ServerAddrStr: net.JoinHostPort("127.0.0.1", port),
				ProviderName:  net.JoinHostPort("public.example.test", port),
				Path:          "/dns-query",
				Proto:         proto,
			}).String()
			p, err := NewPool([]string{stamp}, nil)
			if p != nil {
				_ = p.Close()
			}
			if err == nil || handshakes.Load() != 0 {
				t.Fatalf("public %s stamp with a loopback pin must be rejected before dialing: err=%v handshakes=%d", name, err, handshakes.Load())
			}
		})
	}
}

func TestMixedStampPoolRetainsHealthyUpstream(t *testing.T) {
	bad := (&dnsstamps.ServerStamp{Proto: dnsstamps.StampProtoTypeTLS, ServerAddrStr: "127.0.0.1:853", ProviderName: "resolver.example.test"}).String()
	good := serveBootstrap(t, func(w dns.ResponseWriter, req *dns.Msg) { replyIPs(w, req, "192.0.2.17") })
	for _, addr := range []string{bad, "SDNS://" + strings.TrimPrefix(bad, "sdns://")} {
		p, err := NewPool([]string{addr, good}, nil)
		if err != nil {
			t.Errorf("healthy endpoint unavailable: %v", err)
			continue
		}
		defer p.Close()
		if len(p.ups) != 1 || p.ups[0].Address() != good {
			t.Error("expected only healthy endpoint")
			continue
		}
		resp, src, err := p.ExchangeWithSource(t.Context(), testReq())
		if err != nil || src != good || resp == nil || len(resp.Answer) != 1 {
			t.Fatalf("healthy upstream failed: %v", err)
		}
	}
}

func TestLocalEncryptedStampMayPinLoopback(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	stamp := (&dnsstamps.ServerStamp{
		ServerAddrStr: net.JoinHostPort("127.0.0.1", port),
		ProviderName:  net.JoinHostPort("localhost", port),
		Path:          "/dns-query",
		Proto:         dnsstamps.StampProtoTypeDoH,
	}).String()
	p, err := NewPool([]string{stamp}, nil)
	if err != nil {
		t.Fatalf("explicit local resolver should remain configurable: %v", err)
	}
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestWithAttrsDoesNotMutateCaller(t *testing.T) {
	var buf bytes.Buffer
	attrs := []slog.Attr{slog.String("addr", "https://resolver.test/private-path")}
	handler := (&cancelFilterHandler{next: slog.NewTextHandler(&buf, nil)}).WithAttrs(attrs)
	if attrs[0].Value.String() != "https://resolver.test/private-path" {
		t.Fatalf("WithAttrs changed the caller's attribute: %q", attrs[0].Value.String())
	}
	if err := handler.Handle(t.Context(), slog.NewRecord(time.Now(), slog.LevelInfo, "probe", 0)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "private-path") {
		t.Fatalf("WithAttrs failed to sanitize its copy: %s", buf.String())
	}
}
