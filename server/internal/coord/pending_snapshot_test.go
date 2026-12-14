package coord

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/store"
)

// An independent SQLite writer fires the publication trigger without calling
// the in-process revision helper. An unrelated incremental publish must include it.
func TestPendingOwnerSurvivesUnrelatedIncrementalPublish(t *testing.T) {
	c, st, _ := newTestCoord(t)
	ctx := t.Context()
	ids := seedUsers(t, st, 2)
	sub := &model.Subscription{UserID: ids[1], Name: "list", URL: "https://example.test/list", ListType: model.ListBlock, Enabled: true}
	if err := st.CreateSub(ctx, sub); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceSubEntriesMixed(ctx, sub.ID, []store.SubEntry{{Domain: "old.test", Kind: "block"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Changed(ctx); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", st.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `UPDATE sub_entries SET domain='new.test',kind='allow' WHERE sub_id=?`, sub.ID); err != nil {
		t.Fatal(err)
	}
	if pending, err := st.SubscriptionPublishPending(ctx, sub.UserID, false); err != nil || !pending {
		t.Fatalf("missing publication flag: %v", err)
	}
	if _, err := c.Changed(ctx, ids[0]); err != nil {
		t.Fatal(err)
	}
	snap, err := c.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	pending, err := st.SubscriptionPublishPending(ctx, sub.UserID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range snap.Users {
		if u.UserID != sub.UserID {
			continue
		}
		if pending || len(u.SubBlock) != 0 || !slices.Equal(u.SubAllow, []string{"new.test"}) || !slices.Contains(snap.ChangedUsers, sub.UserID) {
			t.Fatalf("block=%v allow=%v pending=%v hints=%v", u.SubBlock, u.SubAllow, pending, snap.ChangedUsers)
		}
		return
	}
	t.Fatal("missing subscription owner")
}
