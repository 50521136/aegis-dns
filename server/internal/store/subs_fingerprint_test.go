package store

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/50521136/aegis-dns/server/internal/model"
)

func newFingerprintStore(t *testing.T) (*Store, *model.Subscription) {
	t.Helper()
	ctx := t.Context()
	st, err := Open(filepath.Join(t.TempDir(), "sub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	u, err := st.CreateUser(ctx, "fp", "fp@test.local", "x", model.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	sub := &model.Subscription{UserID: u.ID, Name: "test", URL: "https://example.test/sub", ListType: model.ListBlock, Format: "auto", Enabled: true}
	if err := st.CreateSub(ctx, sub); err != nil {
		t.Fatal(err)
	}
	return st, sub
}

func TestSubFingerprintOnlyWritesEffectiveChanges(t *testing.T) {
	ctx := t.Context()
	st, sub := newFingerprintStore(t)
	apply := func(entries []SubEntry, wantChanged bool, wantRev string) {
		t.Helper()
		changed, err := st.ReplaceSubEntriesMixedIfChanged(ctx, sub.ID, entries)
		if err != nil || changed != wantChanged {
			t.Fatalf("changed=%v, want %v, err=%v", changed, wantChanged, err)
		}
		rev, err := st.GetMeta(ctx, "sub_revision:"+sub.UserID)
		if err != nil || rev != wantRev {
			t.Fatalf("revision=%s, want %s, err=%v", rev, wantRev, err)
		}
	}
	entries := []SubEntry{{"keep.test", "block"}, {"flip.test", "allow"}}
	apply(entries, true, "1")
	// 重启后，未变更的刷新既不能进入临时表，也不能改写规则。
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	st, err = Open(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.write.ExecContext(ctx, `
		CREATE TRIGGER no_insert BEFORE INSERT ON sub_entries BEGIN SELECT RAISE(ABORT, 'insert'); END;
		CREATE TRIGGER no_update BEFORE UPDATE ON sub_entries BEGIN SELECT RAISE(ABORT, 'update'); END;
		CREATE TRIGGER no_delete BEFORE DELETE ON sub_entries BEGIN SELECT RAISE(ABORT, 'delete'); END;`); err != nil {
		t.Fatal(err)
	}
	apply([]SubEntry{{"flip.test", "block"}, {"keep.test", ""}, {"", "allow"}, {"flip.test", "allow"}}, false, "1")
	var temp int
	if err := st.write.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_temp_schema WHERE name='new_entries2'`).Scan(&temp); err != nil || temp != 0 {
		t.Fatalf("指纹命中仍建了临时表: %d, err=%v", temp, err)
	}
	if _, err := st.write.ExecContext(ctx, `
		DROP TRIGGER no_insert; DROP TRIGGER no_update; DROP TRIGGER no_delete;
		CREATE TRIGGER keep_untouched BEFORE UPDATE ON sub_entries WHEN OLD.domain='keep.test'
		BEGIN SELECT RAISE(ABORT, 'unchanged entry rewritten'); END;`); err != nil {
		t.Fatal(err)
	}
	entries[1].Kind = "block"
	apply(entries, true, "2")
	entries[1].Domain = "new.test"
	apply(entries, true, "3")
	apply(entries, false, "3")
	block, allow, err := st.SubEntriesByUser(ctx, sub.UserID)
	slices.Sort(block)
	if err != nil || len(allow) != 0 || !slices.Equal(block, []string{"keep.test", "new.test"}) {
		t.Fatalf("block=%v allow=%v, err=%v", block, allow, err)
	}
}

func TestSubFingerprintBackfillDoesNotBumpRevision(t *testing.T) {
	ctx := t.Context()
	st, sub := newFingerprintStore(t)
	// 旧库已有规则，首次 200 时还没有指纹。
	if _, err := st.write.ExecContext(ctx, `INSERT INTO sub_entries VALUES(?, 'same.test', 'allow')`, sub.ID); err != nil {
		t.Fatal(err)
	}
	changed, err := st.ReplaceSubEntriesMixedIfChanged(ctx, sub.ID, []SubEntry{{"same.test", "allow"}})
	if err != nil || changed {
		t.Fatalf("补指纹不应重建: changed=%v, err=%v", changed, err)
	}
	if rev, err := st.GetMeta(ctx, "sub_revision:"+sub.UserID); err != nil || rev != "" {
		t.Fatalf("补指纹不应改动版本: %q, err=%v", rev, err)
	}
	if digest, err := st.GetMeta(ctx, "sub_fingerprint:"+sub.ID); err != nil || digest == "" {
		t.Fatalf("未补指纹: %q, err=%v", digest, err)
	}
}

func TestSubFingerprintInvalidatedByOtherWriters(t *testing.T) {
	ctx := t.Context()
	st, sub := newFingerprintStore(t)
	entries := []SubEntry{{"same.test", "allow"}}
	if err := st.ReplaceSubEntriesMixed(ctx, sub.ID, entries); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		write func() error
	}{
		{"single", func() error { return st.ReplaceSubEntries(ctx, sub.ID, "block", []string{"same.test"}) }},
		{"mixed", func() error { return st.ReplaceSubEntriesMixed(ctx, sub.ID, []SubEntry{{"other.test", "allow"}}) }},
		{"delete", func() error {
			_, err := st.write.ExecContext(ctx, `DELETE FROM sub_entries WHERE sub_id=?`, sub.ID)
			return err
		}},
		{"insert", func() error {
			_, err := st.write.ExecContext(ctx, `INSERT INTO sub_entries VALUES(?, 'added.test', 'block')`, sub.ID)
			return err
		}},
		{"update", func() error {
			_, err := st.write.ExecContext(ctx, `UPDATE sub_entries SET kind='block' WHERE sub_id=?`, sub.ID)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.write(); err != nil {
				t.Fatal(err)
			}
			changed, err := st.ReplaceSubEntriesMixedIfChanged(ctx, sub.ID, entries)
			if err != nil || !changed {
				t.Fatalf("其他路径已改变条目，不能跳过: changed=%v, err=%v", changed, err)
			}
			block, allow, err := st.SubEntriesByUser(ctx, sub.UserID)
			if err != nil || len(block) != 0 || !slices.Equal(allow, []string{"same.test"}) {
				t.Fatalf("block=%v allow=%v, err=%v", block, allow, err)
			}
		})
	}
}

func TestSubFingerprintRemovedWithSubscription(t *testing.T) {
	for _, path := range []string{"owner", "admin", "cascade"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			st, sub := newFingerprintStore(t)
			// 空集合也要能清理指纹，避免只靠条目删除触发清理。
			if err := st.ReplaceSubEntriesMixed(ctx, sub.ID, nil); err != nil {
				t.Fatal(err)
			}
			var err error
			switch path {
			case "owner":
				err = st.DeleteSub(ctx, sub.UserID, sub.ID)
			case "admin":
				err = st.DeleteSubByID(ctx, sub.ID)
			case "cascade":
				err = st.DeleteUser(ctx, sub.UserID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if digest, err := st.GetMeta(ctx, "sub_fingerprint:"+sub.ID); err != nil || digest != "" {
				t.Errorf("删除后仍留有指纹 %q, err=%v", digest, err)
			}
			if changed, err := st.ReplaceSubEntriesMixedIfChanged(ctx, sub.ID, nil); changed || !errors.Is(err, ErrNotFound) {
				t.Errorf("已删除订阅仍可刷新: changed=%v, err=%v", changed, err)
			}
		})
	}
}
