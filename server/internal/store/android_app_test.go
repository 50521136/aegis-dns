package store

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/50521136/aegis-dns/server/internal/model"
)

func newAndroidAppStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "android-app.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func androidAppUser(t *testing.T, st *Store, name string) *model.User {
	t.Helper()
	u, err := st.CreateUser(context.Background(), name, name+"@test.local", "not-a-login-hash", model.RoleUser)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestAppVersionPersistsOneTimeRewardDays(t *testing.T) {
	st := newAndroidAppStore(t)
	want := &model.AppVersion{Channel: "android", Version: "1.2.1", URL: "https://downloads.example/DNSForge.apk", Notes: "更新说明", BonusDays: 14, ReleasedAt: time.Now().Unix()}
	if err := st.SaveAppVersion(context.Background(), want); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetAppVersion(context.Background(), "android")
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != want.Version || got.URL != want.URL || got.Notes != want.Notes || got.BonusDays != 14 || got.ReleasedAt != want.ReleasedAt {
		t.Fatalf("saved Android release = %+v, want %+v", got, want)
	}
}

func TestAndroidAppActivationGrantsBonusOnceAndUpdatesUsage(t *testing.T) {
	st := newAndroidAppStore(t)
	ctx := context.Background()
	u := androidAppUser(t, st, "android_repeat")
	before := time.Now().Unix()
	first, err := st.RecordAndroidAppUse(ctx, u.ID, "1.2.1", "", 14, true)
	if err != nil {
		t.Fatal(err)
	}
	if !first.FirstUse || first.BonusDays != 14 || first.MemberUntil < before+14*86400 {
		t.Fatalf("first activation = %+v", first)
	}
	firstEnd := first.MemberUntil
	repeat, err := st.RecordAndroidAppUse(ctx, u.ID, "1.2.2", "", 14, true)
	if err != nil {
		t.Fatal(err)
	}
	if repeat.FirstUse || repeat.BonusDays != 0 || repeat.MemberUntil != firstEnd {
		t.Fatalf("repeat activation duplicated the one-time reward: first=%+v repeat=%+v", first, repeat)
	}
	var seen, updated int64
	var version string
	if err := st.read.QueryRowContext(ctx, "SELECT android_app_first_seen,android_app_last_seen,android_app_version FROM users WHERE id=?", u.ID).Scan(&seen, &updated, &version); err != nil {
		t.Fatal(err)
	}
	if seen == 0 || updated < seen || version != "1.2.2" {
		t.Fatalf("usage record first=%d last=%d version=%q", seen, updated, version)
	}
}

func TestAndroidAppActivationDoesNotRewardExistingInstallation(t *testing.T) {
	st := newAndroidAppStore(t)
	ctx := context.Background()
	u := androidAppUser(t, st, "android_old_install")
	first, err := st.RecordAndroidAppUse(ctx, u.ID, "1.2.0", "", 30, false)
	if err != nil {
		t.Fatal(err)
	}
	if !first.FirstUse || first.BonusDays != 0 || first.MemberUntil != 0 {
		t.Fatalf("existing install activation = %+v", first)
	}
	upgraded, err := st.RecordAndroidAppUse(ctx, u.ID, "1.2.1", "", 30, true)
	if err != nil {
		t.Fatal(err)
	}
	if upgraded.FirstUse || upgraded.BonusDays != 0 || upgraded.MemberUntil != 0 {
		t.Fatalf("upgraded existing install incorrectly received first-download reward: %+v", upgraded)
	}
}

func TestAndroidAppKeepsPermanentMembership(t *testing.T) {
	st := newAndroidAppStore(t)
	ctx := context.Background()
	u := androidAppUser(t, st, "android_permanent")
	if err := st.SetMembership(ctx, u.ID, "", model.MemberForever); err != nil {
		t.Fatal(err)
	}
	got, err := st.RecordAndroidAppUse(ctx, u.ID, "1.2.1", "", 7, true)
	if err != nil || got.MemberUntil != model.MemberForever || got.BonusDays != 0 || !got.FirstUse {
		t.Fatalf("permanent: %+v, %v", got, err)
	}
}

func TestAndroidAppConcurrentActivationClaimsBonusOnce(t *testing.T) {
	st := newAndroidAppStore(t)
	ctx := context.Background()
	u := androidAppUser(t, st, "android_concurrent")
	const n = 12
	var wg sync.WaitGroup
	results := make(chan AndroidAppActivationResult, n)
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := st.RecordAndroidAppUse(ctx, u.ID, "1.2.1", "", 7, true)
			if err != nil {
				errs <- err
				return
			}
			results <- r
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	first, granted := 0, 0
	for r := range results {
		if r.FirstUse {
			first++
		}
		granted += r.BonusDays
	}
	if first != 1 || granted != 7 {
		t.Fatalf("concurrent claims = first %d, total reward %d; want 1,7", first, granted)
	}
}

func TestAndroidAppUsageCountsUniqueAccountsAndRecentVersions(t *testing.T) {
	st := newAndroidAppStore(t)
	ctx := context.Background()
	now := time.Now()
	old := androidAppUser(t, st, "android_old")
	recent := androidAppUser(t, st, "android_recent")
	unused := androidAppUser(t, st, "android_unused")
	if _, err := st.RecordAndroidAppUse(ctx, old.ID, "1.2.0", "", 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordAndroidAppUse(ctx, recent.ID, "1.2.1", "", 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.write.ExecContext(ctx, "UPDATE users SET android_app_last_seen=?,android_app_version=? WHERE id=?", now.Add(-8*24*time.Hour).Unix(), "1.2.0", old.ID); err != nil {
		t.Fatal(err)
	}
	usage, err := st.AndroidAppUsage(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if usage.Total != 2 || usage.Active7d != 1 || usage.Active30d != 2 {
		t.Fatalf("usage counts = %+v (unused account %s)", usage, unused.ID)
	}
	if len(usage.Versions) != 2 || usage.Versions[0].Version != "1.2.0" || usage.Versions[0].Users != 1 || usage.Versions[1].Version != "1.2.1" || usage.Versions[1].Users != 1 {
		t.Fatalf("recent version distribution = %+v", usage.Versions)
	}
}
