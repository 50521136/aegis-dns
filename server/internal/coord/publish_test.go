package coord

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/store"
)

func TestSmallUpdateAllocation(t *testing.T) {
	c, st, path := newTestCoord(t)
	ctx := context.Background()
	ids := seedUsers(t, st, 3)
	n := 12000
	groups := 1
	if os.Getenv("AEGIS_SCALE_TEST") == "1" {
		n = 200000
		groups = 28
		ids = append(ids, seedExtra(t, st, groups)...)
	}
	for j := 0; j < groups; j++ {
		sub := &model.Subscription{UserID: ids[j+1], Name: "fixture", URL: "https://example.org/list", ListType: "blocklist", Format: "auto", Enabled: true}
		if err := st.CreateSub(ctx, sub); err != nil {
			t.Fatal(err)
		}
		entries := make([]string, n)
		for i := range entries {
			entries[i] = fmt.Sprintf("%02d-%06d.example.net", j, i)
		}
		if err := st.ReplaceSubEntries(ctx, sub.ID, "block", entries); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	if _, err := c.Changed(ctx); err != nil {
		t.Fatal(err)
	}
	t.Log("full", time.Since(start))
	if err := st.SetMeta(ctx, "cache_flush_user_seq:"+ids[0], "9"); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	start = time.Now()
	if _, err := c.Changed(ctx, ids[0]); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	runtime.ReadMemStats(&b)
	delta := b.TotalAlloc - a.TotalAlloc
	t.Logf("single update %v allocated=%d", elapsed, delta)
	if delta > 2<<20 {
		t.Errorf("unrelated rules allocated %d bytes", delta)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var snap model.Snapshot
	if err = json.Unmarshal(raw, &snap); err != nil {
		t.Fatal(err)
	}
	count := 0
	flushed := false
	for _, u := range snap.Users {
		count += len(u.SubBlock)
		if u.UserID == ids[0] && u.CacheFlushSeq == 9 {
			flushed = true
		}
	}
	if !flushed || count != n*groups {
		t.Fatal("incomplete legacy snapshot", count, flushed)
	}
}
func seedExtra(t *testing.T, s *store.Store, n int) []string {
	var ids []string
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("large%03d", i)
		u, err := s.CreateUser(context.Background(), name, name+"@example.org", "hash", "user")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, u.ID)
	}
	return ids
}

func TestUnreportedSubscriptionChange(t *testing.T) {
	c, st, path := newTestCoord(t)
	ctx := context.Background()
	ids := seedUsers(t, st, 2)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sub := &model.Subscription{UserID: ids[1], Name: "list", URL: "https://example.org/sub", Enabled: true, Format: "auto", ListType: "blocklist"}
	must(st.CreateSub(ctx, sub))
	must(st.ReplaceSubEntries(ctx, sub.ID, "block", []string{"old.test"}))
	_, err := c.Changed(ctx)
	must(err)
	check := func(allow, block string) {
		t.Helper()
		_, err := c.Changed(ctx, ids[0])
		must(err)
		s, err := c.Snapshot()
		must(err)
		for _, u := range s.Users {
			if u.UserID == ids[1] {
				if strings.Join(u.SubAllow, ",") != allow || strings.Join(u.SubBlock, ",") != block {
					t.Errorf("stale subscription: allow %v block %v", u.SubAllow, u.SubBlock)
				}
				return
			}
		}
		t.Fatal("missing user")
	}
	must(st.ReplaceSubEntriesMixed(ctx, sub.ID, []store.SubEntry{{Domain: "new.test", Kind: "allow"}}))
	check("new.test", "")
	must(st.ReplaceSubEntries(ctx, sub.ID, "block", []string{"next.test"}))
	check("", "next.test")
	sub.Enabled = false
	must(st.UpdateSub(ctx, sub))
	check("", "")
	sub.Enabled = true
	must(st.UpdateSub(ctx, sub))
	check("", "next.test")
	must(os.Truncate(path, 7))
	check("", "next.test")
	must(st.DeleteSub(ctx, ids[1], sub.ID))
	check("", "")
}

func TestCountsMixedLayout(t *testing.T) {
	c, _, path := newTestCoord(t)
	data := `{"version":1,"schema":2,"users":[
{"user_id":"a","sub_allow":["one.test"]},
{"user_id":"b"},{"user_id":"c","sub_block":["two.test"]}]}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if users, rules, err := c.SnapshotCounts(); err != nil || users != 3 || rules != 2 {
		t.Fatalf("users=%d rules=%d err=%v", users, rules, err)
	}
}
