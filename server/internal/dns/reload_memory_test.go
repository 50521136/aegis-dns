package dns

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/resolver"
	"github.com/50521136/aegis-dns/server/internal/rules"
)

func TestLoaderSkippedVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	reg := NewRegistry(resolver.NewCache())
	defer reg.Close()
	l := NewLoader(path, reg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s := model.Snapshot{Version: 1, Schema: 2, Defaults: model.Defaults{Upstreams: []string{"127.0.0.1:9"}}, Users: []model.UserSnap{{UserID: "one", ClientID: "a", Enabled: true}, {UserID: "two", ClientID: "b", Enabled: true}}}
	load := func() {
		t.Helper()
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		if err = l.LoadOnce(); err != nil {
			t.Fatal(err)
		}
	}
	load()
	s.Version = 3
	s.ChangedUsers = []string{"two"}
	s.Users[0].SubBlock = []string{"skip.example"}
	load()
	if reg.Load().LookupClientID("a").Rules.Load().Match("skip.example", 1).Action != rules.ActionBlock {
		t.Fatal("missed tenant change after skipped generation")
	}
}

// A small change must not decode a different tenant's subscription again.
func TestLoaderSingleTenantBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	reg := NewRegistry(resolver.NewCache())
	defer reg.Close()
	s := model.Snapshot{Version: 1, Schema: model.SnapshotSchema, Defaults: model.Defaults{Upstreams: []string{"127.0.0.1:9"}}, Users: []model.UserSnap{
		{UserID: "large", ClientID: "a", Enabled: true, IPs: []string{"192.0.2.1/32"}, Fingerprint: "first", CacheFlushSeq: 5, UseGlobalRules: true},
		{UserID: "small", ClientID: "b", Enabled: true, UseGlobalRules: true}}}
	for i := 0; i < 40000; i++ {
		s.Users[0].SubBlock = append(s.Users[0].SubBlock, fmt.Sprintf("%06d.example.net", i))
	}
	write := func() {
		t.Helper()
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cache := NewCache(64, 60, 3600)
	l := NewLoader(path, reg, NewHandler(reg, cache, nil, log), log)
	if err := l.LoadOnce(); err != nil {
		t.Fatal(err)
	}
	old := reg.Load().LookupClientID("a")
	s.Version++
	s.ChangedUsers = []string{"small"}
	s.Users[1].SubBlock = []string{"new.test"}
	write()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := l.LoadOnce(); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	delta := after.TotalAlloc - before.TotalAlloc
	t.Logf("reload allocated %d bytes", delta)
	if delta > 4<<20 {
		t.Errorf("decoded unchanged payload, allocated %d", delta)
	}
	if reg.Load().LookupClientID("a") != old || l.prevUserFP["large"] != "first" || reg.Load().LookupClientID("b").Rules.Load().Match("new.test", 1).Action != rules.ActionBlock {
		t.Fatal("unexpected reload")
	}
	// An omitted change must not resurrect stale policy, even in consecutive versions.
	s.Version++
	blocked := putCache(t, cache, "large", "other.test")
	kept := putCache(t, cache, "small", "keep.test")
	s.Users[0].DailyQueries = 123
	write()
	if err := l.LoadOnce(); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.Get(blocked, nil); !ok || reg.Load().LookupClientID("a").DailyQueries != 123 {
		t.Fatal("quota update lost cache or failed to apply")
	}
	s.Version++
	// Keep the supplied fingerprint unchanged despite the new rule.
	s.Users[0].SubBlock = []string{"other.test"}
	write()
	if err := l.LoadOnce(); err != nil {
		t.Fatal(err)
	}
	if reg.Load().LookupClientID("a").Rules.Load().Match("other.test", 1).Action != rules.ActionBlock {
		t.Error("stale rule after content change")
	}
	if _, ok := cache.Get(blocked, nil); ok {
		t.Error("stale cached answer after omitted rule change")
	}
	if _, ok := cache.Get(kept, nil); !ok {
		t.Error("flushed unrelated tenant")
	}
	s.Version++
	s.Global.SubBlock = []string{"global.test"}
	write()
	if err := l.LoadOnce(); err != nil {
		t.Fatal(err)
	}
	if reg.Load().LookupClientID("a").Rules.Load().Match("global.test", 1).Action != rules.ActionBlock {
		t.Error("stale global layer")
	}
	if _, ok := cache.Get(kept, nil); ok {
		t.Error("stale global cache")
	}
}

func TestLoaderFramedSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	reg := NewRegistry(resolver.NewCache())
	defer reg.Close()
	l := NewLoader(path, reg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	apply := func(data string) error {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return l.LoadOnce()
	}
	const prefix = `{"version":%d,"schema":2,"defaults":{"upstreams":["127.0.0.1:9"],"fallback_policy":"blocklist_only"},"changed_users":["a"],"users":[` + "\n"
	const tenant = `{"user_id":"a","client_id":"x","enabled":true,"sub_block":["blocked.test"]}`
	good := fmt.Sprintf(prefix, 1) + tenant + "]}\n"
	if err := apply(good); err != nil {
		t.Fatal(err)
	}
	old := reg.Load()
	for _, tail := range []string{tenant, tenant + ",\n]}", tenant + "]}\n{}", tenant + "]}x", tenant + ",\n" + tenant + "]}", tenant + ",\nnull]}", `{"user_id":false}]}`} {
		if err := apply(fmt.Sprintf(prefix, 2) + tail); err == nil || reg.Load() != old {
			t.Fatalf("accepted invalid suffix %q", tail)
		}
	}
	if err := apply(fmt.Sprintf(prefix, 2) + tenant + "]}\n"); err != nil {
		t.Fatal(err)
	}
	if reg.Version() != 2 || reg.Load().Fallback().Rules.Load().Match("blocked.test", 1).Action != rules.ActionBlock {
		t.Fatal("fallback lost tenant blocklist")
	}
	if err := apply(`{"users":[` + tenant + `],"version":3,"defaults":{"upstreams":["127.0.0.1:9"]}}`); err != nil || reg.Version() != 3 {
		t.Fatalf("legacy field order %v", err)
	}
}

func TestColdTenantAllocation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	reg := NewRegistry(resolver.NewCache())
	defer reg.Close()
	l := NewLoader(path, reg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	u := model.UserSnap{UserID: "a", ClientID: "x", Enabled: true}
	for i := 0; i < 40000; i++ {
		u.SubBlock = append(u.SubBlock, fmt.Sprintf("%06d.example.net", i))
	}
	b, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	data := append([]byte(`{"version":1,"defaults":{"upstreams":["127.0.0.1:9"]},"users":[`+"\n"), b...)
	data = append(data, ']', '}', '\n')
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var a, z runtime.MemStats
	runtime.ReadMemStats(&a)
	if err := l.LoadOnce(); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&z)
	t.Logf("cold allocation %d", z.TotalAlloc-a.TotalAlloc)
	if z.TotalAlloc-a.TotalAlloc > 6<<20 {
		t.Error("excessive cold allocations")
	}
}

func TestLoaderMixedLayout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	reg := NewRegistry(resolver.NewCache())
	defer reg.Close()
	l := NewLoader(path, reg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	data := `{"version":1,"schema":2,"defaults":{"upstreams":["127.0.0.1:9"]},"users":[
{"user_id":"a","client_id":"x"},
{"user_id":"b","client_id":"y"},{"user_id":"c","client_id":"z","sub_block":["blocked.test"]}]}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := l.LoadOnce(); err != nil {
		t.Fatal(err)
	}
	if len(reg.Load().Users()) != 3 || reg.Load().LookupClientID("z").Rules.Load().Match("blocked.test", 1).Action != rules.ActionBlock {
		t.Fatal("missing users or rules after layout fallback")
	}
}
