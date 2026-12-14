package coord

import (
	"slices"
	"testing"

	"github.com/50521136/aegis-dns/server/internal/store"
)

// A maintenance process can update settings through a separate Store. A
// subsequent publish must not restore the original management process's cache.
func TestPublishRefreshesPersistedUpstreams(t *testing.T) {
	for _, mode := range []string{"full", "one-user"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			c, st, _ := newTestCoord(t)
			ids := seedUsers(t, st, 2)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			old, err := st.GetSettings(ctx)
			must(err)
			old.UpstreamsOS = []string{"https://old.example.test/dns-query"}
			must(st.SaveSettingsAndInvalidate(ctx, old))
			_, err = c.Changed(ctx)
			must(err)
			warm, err := st.GetSettings(ctx)
			must(err)
			if !slices.Equal(warm.UpstreamsOS, old.UpstreamsOS) {
				t.Fatal("missing original setting")
			}

			writer, err := store.Open(st.Path())
			must(err)
			defer writer.Close()
			updated, err := writer.GetSettings(ctx)
			must(err)
			updated.UpstreamsOS = []string{"https://a.example.test/dns-query", "https://b.example.test/dns-query"}
			must(writer.SaveSettingsAndInvalidate(ctx, updated))
			var users []string
			if mode == "one-user" {
				users = ids[:1]
			}
			ver, err := c.Changed(ctx, users...)
			must(err)
			snap, err := c.Snapshot()
			must(err)
			if snap.Version != ver || len(snap.Users) != len(ids) || !slices.Equal(snap.Defaults.UpstreamsOS, updated.UpstreamsOS) {
				t.Fatalf("published stale settings: version=%d upstreams=%v", snap.Version, snap.Defaults.UpstreamsOS)
			}
			if len(snap.ChangedUsers) != 0 {
				t.Fatal("global setting change must rebuild all users")
			}
			cached, err := st.GetSettings(ctx)
			must(err)
			if !slices.Equal(cached.UpstreamsOS, updated.UpstreamsOS) {
				t.Fatal("stale management cache after publish")
			}
			_, err = c.Changed(ctx, ids[1])
			must(err)
			snap, err = c.Snapshot()
			must(err)
			if !slices.Equal(snap.Defaults.UpstreamsOS, updated.UpstreamsOS) || !slices.Equal(snap.ChangedUsers, ids[1:]) {
				t.Fatal("subsequent incremental update lost upstreams or change list")
			}
		})
	}
}
