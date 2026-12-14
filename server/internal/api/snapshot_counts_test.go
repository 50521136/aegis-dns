package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/50521136/aegis-dns/server/internal/coord"
	"github.com/50521136/aegis-dns/server/internal/model"
)

func TestAdminSystemSnapshotCounts(t *testing.T) {
	s, st := newGlobalLayerTestServer(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "config.json")
	s.coord = coord.New(st, path, slog.Default())
	u, err := st.CreateUser(ctx, "tester", "tester@example.org", "hash", "user")
	if err != nil {
		t.Fatal(err)
	}
	sub := &model.Subscription{UserID: u.ID, Name: "list", URL: "https://example.org/list", ListType: "blocklist", Format: "auto", Enabled: true}
	if err := st.CreateSub(ctx, sub); err != nil {
		t.Fatal(err)
	}
	domains := make([]string, 12000)
	for i := range domains {
		domains[i] = fmt.Sprintf("%06d.test", i)
	}
	if err := st.ReplaceSubEntries(ctx, sub.ID, "block", domains); err != nil {
		t.Fatal(err)
	}
	if _, err := s.coord.Changed(ctx); err != nil {
		t.Fatal(err)
	}
	check := func(budget bool) {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/v1/admin/system", nil)
		rec := httptest.NewRecorder()
		var a, b runtime.MemStats
		runtime.ReadMemStats(&a)
		s.handleAdminSystem(rec, req)
		runtime.ReadMemStats(&b)
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if rec.Code != 200 || num(out["snapshot_users"]) != 1 || num(out["snapshot_rules"]) != len(domains) {
			t.Fatal("incorrect snapshot counts", rec.Code, out["snapshot_users"], out["snapshot_rules"])
		}
		if budget {
			t.Logf("allocated %d bytes", b.TotalAlloc-a.TotalAlloc)
			if b.TotalAlloc-a.TotalAlloc > 1<<20 {
				t.Error("decoded all subscriptions on status request")
			}
		}
	}
	check(true)
	s.coord = coord.New(st, path, slog.Default())
	check(false)
	check(true)
}
