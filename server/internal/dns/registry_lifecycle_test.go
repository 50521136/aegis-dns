package dns

import (
	"context"
	"net"
	"testing"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/resolver"
	"github.com/miekg/dns"
)

func lifecycleResolver(t *testing.T) string {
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
			_ = w.WriteMsg(resp)
		}),
	}
	done := make(chan error, 1)
	go func() { done <- srv.ActivateAndServe() }()
	<-started
	t.Cleanup(func() {
		if err := srv.Shutdown(); err != nil {
			t.Errorf("shutdown test resolver: %v", err)
		}
		if err := <-done; err != nil {
			t.Errorf("serve test resolver: %v", err)
		}
	})
	return conn.LocalAddr().String()
}

func lifecycleSnapshot(version int64, upstream string) *model.Snapshot {
	return &model.Snapshot{
		Version: version,
		Schema:  model.SnapshotSchema,
		Defaults: model.Defaults{
			Upstreams: []string{upstream},
		},
	}
}

func TestRegistryOldSnapshotLeaseSurvivesUpstreamReload(t *testing.T) {
	oldUpstream := lifecycleResolver(t)
	newUpstream := lifecycleResolver(t)
	cache := resolver.NewCache()
	t.Cleanup(func() { _ = cache.Close() })
	reg := NewRegistry(cache)
	if err := reg.Build(lifecycleSnapshot(1, oldUpstream)); err != nil {
		t.Fatal(err)
	}

	old, release := reg.Acquire()
	oldPool := old.Fallback().Pool
	if err := reg.Build(lifecycleSnapshot(2, newUpstream)); err != nil {
		release()
		t.Fatal(err)
	}

	// This is the query already holding the old immutable snapshot when the
	// reload publishes a replacement. It must keep using its old transport.
	q := new(dns.Msg)
	q.SetQuestion("old-snapshot.test.", dns.TypeA)
	resp, err := oldPool.Exchange(context.Background(), q)
	if err != nil || resp == nil || resp.Rcode != dns.RcodeSuccess {
		release()
		t.Fatalf("old request lost its upstream during reload: resp=%v err=%v", resp, err)
	}

	release()
	_, err = oldPool.Exchange(context.Background(), q)
	if err == nil {
		t.Fatal("old transport remained live after its final snapshot lease was released")
	}
}

func TestRegistryFailedBuildKeepsCurrentTransport(t *testing.T) {
	oldUpstream := lifecycleResolver(t)
	cache := resolver.NewCache()
	t.Cleanup(func() { _ = cache.Close() })
	reg := NewRegistry(cache)
	if err := reg.Build(lifecycleSnapshot(1, oldUpstream)); err != nil {
		t.Fatal(err)
	}
	oldPool := reg.Load().Fallback().Pool

	if err := reg.Build(lifecycleSnapshot(2, "invalid://upstream")); err == nil {
		t.Fatal("expected the invalid upstream build to fail")
	}
	if reg.Version() != 1 || reg.Load().Fallback().Pool != oldPool {
		t.Fatal("failed build changed the published registry")
	}
	q := new(dns.Msg)
	q.SetQuestion("failed-build.test.", dns.TypeA)
	if resp, err := oldPool.Exchange(context.Background(), q); err != nil || resp == nil || resp.Rcode != dns.RcodeSuccess {
		t.Fatalf("failed build damaged the current transport: resp=%v err=%v", resp, err)
	}
}

func TestRegistryOldLeaseSurvivesMultipleReloads(t *testing.T) {
	oldUpstream := lifecycleResolver(t)
	cache := resolver.NewCache()
	t.Cleanup(func() { _ = cache.Close() })
	reg := NewRegistry(cache)
	if err := reg.Build(lifecycleSnapshot(1, oldUpstream)); err != nil {
		t.Fatal(err)
	}
	old, release := reg.Acquire()
	oldPool := old.Fallback().Pool
	for version := int64(2); version <= 3; version++ {
		if err := reg.Build(lifecycleSnapshot(version, lifecycleResolver(t))); err != nil {
			release()
			t.Fatal(err)
		}
	}
	q := new(dns.Msg)
	q.SetQuestion("multi-reload.test.", dns.TypeA)
	if resp, err := oldPool.Exchange(context.Background(), q); err != nil || resp == nil || resp.Rcode != dns.RcodeSuccess {
		release()
		t.Fatalf("old lease was lost across reloads: resp=%v err=%v", resp, err)
	}
	release()
	if _, err := oldPool.Exchange(context.Background(), q); err == nil {
		t.Fatal("old transport remained live after its final lease was released")
	}
}

func TestCacheCloseDefersClosingLeasedSnapshotTransport(t *testing.T) {
	oldUpstream := lifecycleResolver(t)
	cache := resolver.NewCache()
	reg := NewRegistry(cache)
	if err := reg.Build(lifecycleSnapshot(1, oldUpstream)); err != nil {
		t.Fatal(err)
	}
	old, release := reg.Acquire()
	oldPool := old.Fallback().Pool
	if err := reg.Build(lifecycleSnapshot(2, lifecycleResolver(t))); err != nil {
		release()
		t.Fatal(err)
	}
	if err := cache.Close(); err != nil {
		release()
		t.Fatal(err)
	}
	q := new(dns.Msg)
	q.SetQuestion("close-with-lease.test.", dns.TypeA)
	if resp, err := oldPool.Exchange(context.Background(), q); err != nil || resp == nil || resp.Rcode != dns.RcodeSuccess {
		release()
		t.Fatalf("Close interrupted an active snapshot lease: resp=%v err=%v", resp, err)
	}
	release()
	if _, err := oldPool.Exchange(context.Background(), q); err == nil {
		t.Fatal("leased transport was not closed after Close and final release")
	}
}

func TestRegistryMultipleReadersKeepRetiredTransportUntilFinalRelease(t *testing.T) {
	cache := resolver.NewCache()
	t.Cleanup(func() { _ = cache.Close() })
	reg := NewRegistry(cache)
	if err := reg.Build(lifecycleSnapshot(1, lifecycleResolver(t))); err != nil {
		t.Fatal(err)
	}
	old, first := reg.Acquire()
	_, last := reg.Acquire()
	if err := reg.Build(lifecycleSnapshot(2, lifecycleResolver(t))); err != nil {
		first()
		last()
		t.Fatal(err)
	}
	first()
	first() // release is idempotent; it must not consume the second reader.
	q := new(dns.Msg)
	q.SetQuestion("multiple-readers.test.", dns.TypeA)
	if resp, err := old.Fallback().Pool.Exchange(context.Background(), q); err != nil || resp == nil {
		last()
		t.Fatalf("first release interrupted another reader: resp=%v err=%v", resp, err)
	}
	last()
	if _, err := old.Fallback().Pool.Exchange(context.Background(), q); err == nil {
		t.Fatal("final reader did not reclaim retired transport")
	}
}

func TestRegistryCloseDefersCurrentTransportUntilFinalRelease(t *testing.T) {
	cache := resolver.NewCache()
	reg := NewRegistry(cache)
	if err := reg.Build(lifecycleSnapshot(1, lifecycleResolver(t))); err != nil {
		t.Fatal(err)
	}
	old, release := reg.Acquire()
	if err := reg.Close(); err != nil {
		release()
		t.Fatal(err)
	}
	q := new(dns.Msg)
	q.SetQuestion("current-close.test.", dns.TypeA)
	if resp, err := old.Fallback().Pool.Exchange(context.Background(), q); err != nil || resp == nil {
		release()
		t.Fatalf("Close interrupted current reader: resp=%v err=%v", resp, err)
	}
	release()
	if _, err := old.Fallback().Pool.Exchange(context.Background(), q); err == nil {
		t.Fatal("final reader did not close transport after registry shutdown")
	}
	if err := reg.Build(lifecycleSnapshot(2, lifecycleResolver(t))); err == nil {
		t.Fatal("Build succeeded after registry shutdown")
	}
}
