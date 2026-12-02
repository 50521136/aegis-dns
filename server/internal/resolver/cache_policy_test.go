package resolver

import (
	"context"
	"strings"
	"testing"
)

func TestCachePolicyCannotUseClosedTransport(t *testing.T) {
	c := NewCache()
	p, err := c.GetWithMode([]string{"127.0.0.1:53001"}, nil, "hedge", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.ExchangeWithSource(context.Background(), testReq()); err == nil || !strings.Contains(err.Error(), "上游池已关闭") {
		t.Fatalf("policy must reject exchanges after its transport closes: %v", err)
	}
}

func TestCachePoliciesAreIsolatedAndReuseConnections(t *testing.T) {
	c := NewCache()
	t.Cleanup(func() { _ = c.Close() })
	main := []string{"127.0.0.1:53001"}
	backup := []string{"127.0.0.1:53002"}
	withFallback, err := c.GetWithMode(main, backup, "parallel", nil)
	if err != nil {
		t.Fatal(err)
	}
	withoutFallback, err := c.GetWithMode(main, nil, "hedge", nil)
	if err != nil {
		t.Fatal(err)
	}
	if withFallback == withoutFallback {
		t.Fatal("different policies must not share mutable Pool configuration")
	}
	if withFallback.Mode() != "parallel" || withoutFallback.Mode() != "hedge" {
		t.Fatal("one policy changed another policy's mode")
	}
	if withFallback.fallback == nil || withoutFallback.fallback != nil {
		t.Fatal("one policy changed another policy's fallback")
	}
	if withFallback.ups[0] != withoutFallback.ups[0] {
		t.Fatal("isolating policies must retain shared upstream connections")
	}
	withFallback.SetMode("fastest")
	withFallback.SetFallback(nil)
	if withoutFallback.Mode() != "hedge" {
		t.Fatal("updating an isolated policy changed another policy")
	}
	if err := withFallback.Close(); err != nil {
		t.Fatal(err)
	}
	withoutFallback.mu.RLock()
	closed := withoutFallback.closed
	withoutFallback.mu.RUnlock()
	if closed {
		t.Fatal("closing one policy closed another policy")
	}
	transport, err := c.Get(main, nil)
	if err != nil {
		t.Fatal(err)
	}
	if transport.closed {
		t.Fatal("closing a policy closed its shared transport")
	}
}

func TestCacheFallbackDoesNotInheritAnotherPolicy(t *testing.T) {
	c := NewCache()
	t.Cleanup(func() { _ = c.Close() })
	a := []string{"127.0.0.1:53001"}
	b := []string{"127.0.0.1:53002"}
	if _, err := c.GetWithMode(b, a, "fastest", nil); err != nil {
		t.Fatal(err)
	}
	p, err := c.GetWithMode(a, b, "parallel", nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.fallback == nil || p.fallback.fallback != nil {
		t.Fatal("fallback inherited another policy and formed a fallback cycle")
	}
}
