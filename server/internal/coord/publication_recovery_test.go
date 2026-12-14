package coord

import (
	"slices"
	"testing"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/store"
)

func TestEnsureInitialRepairsOlderSnapshot(t *testing.T) {
	c, st, _ := newTestCoord(t)
	ctx := t.Context()
	seedUsers(t, st, 1)
	if err := c.EnsureInitial(ctx); err != nil {
		t.Fatal(err)
	}
	// A version was allocated but the writer never replaced the old file.
	missed, err := st.BumpConfigVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.EnsureInitial(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if got.Version <= missed {
		t.Fatalf("existing snapshot v%d survived an interrupted publish v%d", got.Version, missed)
	}
}

func TestEnsureInitialRecoversPendingGlobalSubscription(t *testing.T) {
	c, st, _ := newTestCoord(t)
	ctx := t.Context()
	ids := seedUsers(t, st, 2)
	sub := &model.Subscription{UserID: ids[0], URL: "https://global.example.test/list", Name: "global", Format: "auto", ListType: model.ListBlock, Enabled: true, IsGlobal: true}
	if err := st.CreateSub(ctx, sub); err != nil {
		t.Fatal(err)
	}
	if err := c.EnsureInitial(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceSubEntriesMixed(ctx, sub.ID, []store.SubEntry{{Domain: "global.test", Kind: "block"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.EnsureInitial(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Global.SubBlock, []string{"global.test"}) || len(got.ChangedUsers) != 0 {
		t.Fatalf("pending global rules missing from full rebuild: %v", got.Global.SubBlock)
	}
	if err := c.EnsureInitial(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err := c.CurrentVersion(ctx); err != nil || v != got.Version {
		t.Fatalf("unexpected repeat publish v%d: %v", v, err)
	}
}
func TestEnsureInitialAdvancesBeyondLoadedSnapshot(t *testing.T) {
	c, st, _ := newTestCoord(t)
	ctx := t.Context()
	seedUsers(t, st, 1)
	if err := st.SetMeta(ctx, "config_version", "12"); err != nil {
		t.Fatal(err)
	}
	loaded, err := c.Changed(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate restoring an older database while dnsd keeps the published version.
	for _, restored := range []string{"2", "0"} {
		if err := st.SetMeta(ctx, "config_version", restored); err != nil {
			t.Fatal(err)
		}
		if err := c.EnsureInitial(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := c.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		current, err := c.CurrentVersion(ctx)
		if err != nil || got.Version <= loaded || got.Version != current {
			t.Fatalf("dnsd loaded %d, file %d db %d err %v", loaded, got.Version, current, err)
		}
		loaded = got.Version
	}
}
