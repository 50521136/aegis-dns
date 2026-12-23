package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/50521136/aegis-dns/server/internal/model"
)

// AndroidAppActivationResult describes account-level eligibility to manually claim.
type AndroidAppActivationResult struct {
	LatestVersion   string
	DownloadURL     string
	FirstUse        bool
	ClaimAvailable  bool
	AlreadyClaimed  bool
	PermanentMember bool
	BonusDays       int
	MemberUntil     int64
}

type AndroidAppBonusClaimResult struct {
	Claimed         bool
	Granted         bool
	PermanentMember bool
	BonusDays       int
	MemberUntil     int64
}

// AndroidAppVersionUsers is an aggregate, not a device- or user-level record.
type AndroidAppVersionUsers struct {
	Version string `json:"version"`
	Users   int    `json:"users"`
}

// AndroidAppUsageStats contains unique-account totals and a recent-version breakdown.
type AndroidAppUsageStats struct {
	Total     int                      `json:"total"`
	Active7d  int                      `json:"active_7d"`
	Active30d int                      `json:"active_30d"`
	Versions  []AndroidAppVersionUsers `json:"versions"`
}

// androidBonus returns a consistent view of the account and the current offer.
// Opening the app, changing version or dismissing a prompt cannot spend a claim.
func androidBonus(ctx context.Context, q sqlExecer, uid string) (AndroidAppActivationResult, error) {
	var out AndroidAppActivationResult
	var seen, claimed int64
	var days int
	err := q.QueryRowContext(ctx, `SELECT u.android_app_first_seen, u.android_app_bonus_claimed_at, u.member_until,
        COALESCE(a.bonus_days,0), COALESCE(a.version,''), COALESCE(a.url,'')
        FROM users u LEFT JOIN app_versions a ON a.channel='android' AND a.version<>'' AND a.url<>''
        WHERE u.id=? AND u.role=? AND u.enabled=1`, uid, model.RoleUser).Scan(&seen, &claimed, &out.MemberUntil, &days, &out.LatestVersion, &out.DownloadURL)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	out.FirstUse = seen == 0
	out.AlreadyClaimed = claimed > 0
	out.PermanentMember = out.MemberUntil >= model.MemberForever
	if !out.AlreadyClaimed && !out.PermanentMember && days > 0 && days <= 3650 {
		out.ClaimAvailable = true
		out.BonusDays = days
	}
	return out, nil
}

// RecordAndroidAppUse only updates usage. Existing installations are eligible too.
func (s *Store) RecordAndroidAppUse(ctx context.Context, uid, version string) (AndroidAppActivationResult, error) {
	var result AndroidAppActivationResult
	if uid == "" || version == "" || len(version) > 32 {
		return result, errors.New("Android 应用激活参数无效")
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = androidBonus(ctx, tx, uid)
		if err != nil {
			return err
		}
		now := time.Now().Unix()
		_, err = tx.ExecContext(ctx, `UPDATE users
            SET android_app_first_seen=CASE WHEN android_app_first_seen=0 THEN ? ELSE android_app_first_seen END,
                android_app_last_seen=?, android_app_version=? WHERE id=?`, now, now, version, uid)
		return err
	})
	return result, err
}

// AndroidAppPreview reads the advertised version and account-specific days in
// one snapshot. A preview for a new user does not unlock the actual claim.
func (s *Store) AndroidAppPreview(ctx context.Context, uid string) (AndroidAppActivationResult, error) {
	return androidBonus(ctx, s.read, uid)
}

// AndroidAppBonusStatus reconciles an uncertain claim without another POST.
func (s *Store) AndroidAppBonusStatus(ctx context.Context, uid string) (AndroidAppActivationResult, error) {
	status, err := s.AndroidAppPreview(ctx, uid)
	if status.FirstUse {
		status.ClaimAvailable = false
		status.BonusDays = 0
	}
	return status, err
}

// ClaimAndroidAppBonus reads the reward under the same write lock as membership,
// the durable per-account claim marker and the audit event. Never grant a stale offer.
func (s *Store) ClaimAndroidAppBonus(ctx context.Context, uid string, expectedDays int, ip string) (AndroidAppBonusClaimResult, error) {
	var result AndroidAppBonusClaimResult
	if uid == "" || expectedDays < 1 || expectedDays > 3650 {
		return result, errors.New("Android 应用奖励参数无效")
	}
	tiers, err := s.TierMap(ctx)
	if err != nil {
		return result, err
	}
	settings, err := s.GetSettings(ctx)
	if err != nil {
		return result, err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		status, err := androidBonus(ctx, tx, uid)
		if err != nil {
			return err
		}
		result.MemberUntil = status.MemberUntil
		result.PermanentMember = status.PermanentMember
		result.Claimed = status.AlreadyClaimed
		if status.FirstUse || !status.ClaimAvailable || status.BonusDays != expectedDays {
			return nil
		}
		next, err := grantMember(ctx, tx, uid, settings.SignupMemberTier, status.BonusDays, tiers)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE users SET android_app_bonus_claimed_at=? WHERE id=? AND android_app_bonus_claimed_at=0`, time.Now().Unix(), uid)
		if err != nil {
			return fmt.Errorf("记录 Android 应用奖励领取失败: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("Android 应用奖励领取状态已改变")
		}
		if err := insertAudit(ctx, tx, uid, "android_app_first_install_bonus", fmt.Sprint(status.BonusDays), ip); err != nil {
			return err
		}
		result.Claimed = true
		result.Granted = true
		result.BonusDays = status.BonusDays
		result.MemberUntil = next
		return nil
	})
	if err != nil {
		return AndroidAppBonusClaimResult{}, err
	}
	return result, nil
}

// AndroidAppUsage returns unique-account counts and versions for active accounts in 30 days.
func (s *Store) AndroidAppUsage(ctx context.Context, now time.Time) (AndroidAppUsageStats, error) {
	var out AndroidAppUsageStats
	if now.IsZero() {
		now = time.Now()
	}
	nowSec := now.Unix()
	err := s.read.QueryRowContext(ctx,
		`SELECT COUNT(*),
		        COALESCE(SUM(CASE WHEN android_app_last_seen >= ? THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN android_app_last_seen >= ? THEN 1 ELSE 0 END), 0)
		   FROM users WHERE android_app_first_seen > 0`,
		nowSec-7*86400, nowSec-30*86400).
		Scan(&out.Total, &out.Active7d, &out.Active30d)
	if err != nil {
		return out, fmt.Errorf("统计 Android 使用人数失败: %w", err)
	}
	rows, err := s.read.QueryContext(ctx,
		`SELECT android_app_version, COUNT(*)
		   FROM users
		  WHERE android_app_first_seen > 0 AND android_app_last_seen >= ? AND android_app_version != ''
		  GROUP BY android_app_version ORDER BY android_app_version`, nowSec-30*86400)
	if err != nil {
		return out, fmt.Errorf("统计 Android 版本分布失败: %w", err)
	}
	defer rows.Close()
	out.Versions = make([]AndroidAppVersionUsers, 0)
	for rows.Next() {
		var item AndroidAppVersionUsers
		if err := rows.Scan(&item.Version, &item.Users); err != nil {
			return out, err
		}
		out.Versions = append(out.Versions, item)
	}
	return out, rows.Err()
}
