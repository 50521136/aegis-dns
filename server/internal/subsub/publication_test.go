package subsub

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"

	"github.com/50521136/aegis-dns/server/internal/coord"
	"github.com/50521136/aegis-dns/server/internal/store"
)

// Exercise the real SQLite commit and snapshot writer. The failed writer tries
// to create a directory where a regular file already exists, even under root.
func TestRefreshRecoversUnpublishedEntries(t *testing.T) {
	for _, recovery := range []string{"identical-200", "not-modified-304", "restart", "restart-before-notify"} {
		t.Run(recovery, func(t *testing.T) {
			ctx := t.Context()
			st := newSubTestStore(t)
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			sub := newFingerprintSub(t, st, newETagListServer(t).URL)
			path := filepath.Join(t.TempDir(), "config.json")
			pub := coord.New(st, path, log)
			if err := pub.EnsureInitial(ctx); err != nil {
				t.Fatal(err)
			}
			before, err := pub.Snapshot()
			if err != nil || len(before.Users) != 1 || len(before.Users[0].SubBlock) != 0 {
				t.Fatalf("initial snapshot: %v", err)
			}
			target := coord.New(st, filepath.Join(path, "bad.json"), log)
			var publishErr error
			m := NewManager(st, log, func(c context.Context, uid string, global bool) {
				_, publishErr = target.Changed(c, uid)
			})
			if recovery == "restart-before-notify" {
				m.onChanged = nil
			}
			_, refreshErr := m.Refresh(ctx, sub)
			if recovery != "restart-before-notify" && publishErr == nil {
				t.Fatalf("expected first publish to fail, refresh=%v", refreshErr)
			}
			if n, err := st.CountSubEntries(ctx, sub.ID); err != nil || n != 2 {
				t.Fatalf("committed entries=%d, err=%v", n, err)
			}
			rev := subRevision(t, st, sub)
			unchanged, err := pub.Snapshot()
			if err != nil || unchanged.Version != before.Version {
				t.Fatal("old file must survive failed publication")
			}
			target = pub
			switch recovery {
			case "restart", "restart-before-notify":
				db := st.Path()
				if err := st.Close(); err != nil {
					t.Fatal(err)
				}
				st, err = store.Open(db)
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				pub = coord.New(st, path, log)
				if err := pub.EnsureInitial(ctx); err != nil {
					t.Fatal(err)
				}
			default:
				current, err := st.GetSubByID(ctx, sub.ID)
				if err != nil || current.LastETag != `"v1"` {
					t.Fatalf("missing validator: %v", err)
				}
				refresh := m.RefreshForce
				if recovery == "not-modified-304" {
					refresh = m.Refresh
				}
				if _, err = refresh(ctx, current); err != nil {
					t.Fatal(err)
				}
			}
			got, err := pub.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Users) != 1 || got.Users[0].UserID != sub.UserID || !slices.Equal(got.Users[0].SubBlock, []string{"ads.example.com", "tracker.example.net"}) {
				t.Fatalf("database has two rules, snapshot v%d still has stale entries", got.Version)
			}
			if err := pub.EnsureInitial(ctx); err != nil {
				t.Fatal(err)
			}
			if v, err := pub.CurrentVersion(ctx); err != nil || v != got.Version {
				t.Fatalf("db version=%d, snapshot=%d, err=%v", v, got.Version, err)
			}
			if after, err := pub.Snapshot(); err != nil || after.Version != got.Version || subRevision(t, st, sub) != rev {
				t.Fatalf("successful recovery must not republish or rewrite entries: %v", err)
			}
		})
	}
}
