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

func saveAndroidReward(t *testing.T, s *Store, days int) {
	t.Helper()
	err := s.SaveAppVersion(context.Background(), &model.AppVersion{Channel: "android", Version: "1.2.2", URL: "https://downloads.example/app.apk", BonusDays: days})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAndroidAppRollbackAndNoRepeatAfterReopen(t *testing.T) {
	s := newAndroidAppStore(t)
	ctx := context.Background()
	u := androidAppUser(t, s, "android_rollback")
	saveAndroidReward(t, s, 14)
	before := time.Now().Add(72 * time.Hour).Unix()
	if err := s.SetMembership(ctx, u.ID, "vip", before); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordAndroidAppUse(ctx, u.ID, "1.2.1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.write.Exec(`CREATE TRIGGER deny_claim BEFORE UPDATE OF android_app_bonus_claimed_at ON users BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimAndroidAppBonus(ctx, u.ID, 14, "local"); err == nil {
		t.Fatal("missing write error")
	}
	got, err := s.AndroidAppBonusStatus(ctx, u.ID)
	if err != nil || got.MemberUntil != before || !got.ClaimAvailable {
		t.Fatalf("failed write did not roll back: %+v %v", got, err)
	}
	if _, err := s.write.Exec(`DROP TRIGGER deny_claim`); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimAndroidAppBonus(ctx, u.ID, 14, "local")
	if err != nil || !claimed.Granted || claimed.MemberUntil != before+14*86400 {
		t.Fatal(claimed, err)
	}
	var n int
	if err := s.read.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE user_id=? AND action='android_app_first_install_bonus'`, u.ID).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err := s.write.Exec(`DELETE FROM audit_log`); err != nil {
		t.Fatal(err)
	}
	other, err := Open(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	status, err := other.RecordAndroidAppUse(ctx, u.ID, "1.2.3")
	if err != nil || !status.AlreadyClaimed || status.ClaimAvailable || status.MemberUntil != claimed.MemberUntil {
		t.Fatal(status, err)
	}
}

func TestAndroidAppActivationOffersRewardButNeverGrantsIt(t *testing.T) {
	st := newAndroidAppStore(t)
	ctx := context.Background()
	u := androidAppUser(t, st, "android_repeat")
	saveAndroidReward(t, st, 14)
	before := time.Now().Unix()
	first, err := st.RecordAndroidAppUse(ctx, u.ID, "1.2.1")
	if err != nil {
		t.Fatal(err)
	}
	if !first.FirstUse || !first.ClaimAvailable || first.BonusDays != 14 || first.MemberUntil != 0 {
		t.Fatalf("activation should offer, not grant, the reward: %+v", first)
	}
	var memberUntil int64
	if err := st.read.QueryRowContext(ctx, "SELECT member_until FROM users WHERE id=?", u.ID).Scan(&memberUntil); err != nil || memberUntil != 0 {
		t.Fatalf("activation changed member_until=%d err=%v", memberUntil, err)
	}
	claimed, err := st.ClaimAndroidAppBonus(ctx, u.ID, 14, "local")
	if err != nil {
		t.Fatal(err)
	}
	if !claimed.Claimed || !claimed.Granted || claimed.BonusDays != 14 || claimed.MemberUntil < before+14*86400 {
		t.Fatalf("explicit claim = %+v", claimed)
	}
	repeat, err := st.ClaimAndroidAppBonus(ctx, u.ID, 14, "local")
	if err != nil || !repeat.Claimed || repeat.Granted || repeat.BonusDays != 0 || repeat.MemberUntil != claimed.MemberUntil {
		t.Fatalf("repeat claim duplicated reward: first=%+v repeat=%+v err=%v", claimed, repeat, err)
	}
	status, err := st.RecordAndroidAppUse(ctx, u.ID, "1.2.1")
	if err != nil || status.ClaimAvailable || !status.AlreadyClaimed {
		t.Fatalf("claimed activation status=%+v err=%v", status, err)
	}
	var seen, updated int64
	var version string
	if err := st.read.QueryRowContext(ctx, "SELECT android_app_first_seen,android_app_last_seen,android_app_version FROM users WHERE id=?", u.ID).Scan(&seen, &updated, &version); err != nil {
		t.Fatal(err)
	}
	if seen == 0 || updated < seen || version != "1.2.1" {
		t.Fatalf("usage record first=%d last=%d version=%q", seen, updated, version)
	}
}

func TestAndroidAppUnclaimedExistingAccountCanClaimAfterUpgrade(t *testing.T) {
	st := newAndroidAppStore(t)
	ctx := context.Background()
	u := androidAppUser(t, st, "android_existing_unclaimed")
	saveAndroidReward(t, st, 0)
	old, err := st.RecordAndroidAppUse(ctx, u.ID, "1.2.0")
	if err != nil {
		t.Fatal(err)
	}
	if !old.FirstUse || old.ClaimAvailable || old.AlreadyClaimed {
		t.Fatalf("disabled reward should not be offered: %+v", old)
	}
	stale, err := st.ClaimAndroidAppBonus(ctx, u.ID, 30, "local")
	if err != nil || stale.Granted || stale.Claimed || stale.BonusDays != 0 {
		t.Fatalf("disabled reward claim = %+v err=%v", stale, err)
	}
	saveAndroidReward(t, st, 30)
	upgraded, err := st.RecordAndroidAppUse(ctx, u.ID, "1.2.1")
	if err != nil {
		t.Fatal(err)
	}
	if upgraded.FirstUse || !upgraded.ClaimAvailable || upgraded.AlreadyClaimed {
		t.Fatalf("upgraded unclaimed account should be offered the reward: %+v", upgraded)
	}
}

func TestAndroidAppConcurrentExplicitClaimAwardsOnce(t *testing.T) {
	st := newAndroidAppStore(t)
	ctx := context.Background()
	u := androidAppUser(t, st, "android_concurrent")
	saveAndroidReward(t, st, 7)
	if _, err := st.RecordAndroidAppUse(ctx, u.ID, "1.2.1"); err != nil {
		t.Fatal(err)
	}
	const n = 12
	var wg sync.WaitGroup
	results := make(chan AndroidAppBonusClaimResult, n)
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := st.ClaimAndroidAppBonus(ctx, u.ID, 7, "local")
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
	granted, days, claimed := 0, 0, 0
	for r := range results {
		if r.Granted {
			granted++
			days += r.BonusDays
		}
		if r.Claimed {
			claimed++
		}
	}
	if granted != 1 || days != 7 || claimed != n {
		t.Fatalf("concurrent explicit claims=%d granted, %d days, %d claimed; want 1,7,%d", granted, days, claimed, n)
	}
}

func TestAndroidAppPermanentMemberDoesNotClaimOrChangeMembership(t *testing.T) {
	st := newAndroidAppStore(t)
	ctx := context.Background()
	u := androidAppUser(t, st, "android_permanent")
	saveAndroidReward(t, st, 7)
	if _, err := st.RecordAndroidAppUse(ctx, u.ID, "1.2.1"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetMembership(ctx, u.ID, "", model.MemberForever); err != nil {
		t.Fatal(err)
	}
	got, err := st.ClaimAndroidAppBonus(ctx, u.ID, 7, "local")
	if err != nil || got.Granted || got.Claimed || got.MemberUntil != model.MemberForever {
		t.Fatalf("permanent account claim: %+v, %v", got, err)
	}
	status, err := st.RecordAndroidAppUse(ctx, u.ID, "1.2.1")
	if err != nil || status.ClaimAvailable || !status.PermanentMember {
		t.Fatalf("permanent account status: %+v, %v", status, err)
	}
}

func TestAndroidAppUsageCountsUniqueAccountsAndRecentVersions(t *testing.T) {
	st := newAndroidAppStore(t)
	ctx := context.Background()
	now := time.Now()
	old := androidAppUser(t, st, "android_old")
	recent := androidAppUser(t, st, "android_recent")
	unused := androidAppUser(t, st, "android_unused")
	if _, err := st.RecordAndroidAppUse(ctx, old.ID, "1.2.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordAndroidAppUse(ctx, recent.ID, "1.2.1"); err != nil {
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
