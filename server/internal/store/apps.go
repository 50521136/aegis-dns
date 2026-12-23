package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/50521136/aegis-dns/server/internal/model"
)

// AndroidAppActivationResult describes the first Android activation of an account.
type AndroidAppActivationResult struct {
	FirstUse    bool
	BonusDays   int
	MemberUntil int64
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

// RecordAndroidAppUse records a heartbeat and atomically awards the first-use bonus.
// 客户端的安装时间仅作为筛选条件，不是设备认证。服务端以账号为单位去重。
func (s *Store) RecordAndroidAppUse(ctx context.Context, uid, version, tierID string, bonusDays int, eligible bool) (AndroidAppActivationResult, error) {
	var result AndroidAppActivationResult
	if uid == "" || version == "" || len(version) > 32 || bonusDays < 0 || bonusDays > 3650 {
		return result, errors.New("Android 应用激活参数无效")
	}
	tiers, err := s.TierMap(ctx)
	if err != nil {
		return result, err
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var firstSeen, memberUntil int64
		if err := tx.QueryRowContext(ctx,
			`SELECT android_app_first_seen, member_until FROM users WHERE id = ?`, uid).
			Scan(&firstSeen, &memberUntil); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		result.FirstUse = firstSeen == 0
		result.MemberUntil = memberUntil
		if result.FirstUse && eligible && bonusDays > 0 && memberUntil < model.MemberForever {
			next, err := grantMember(ctx, tx, uid, tierID, bonusDays, tiers)
			if err != nil {
				return err
			}
			result.MemberUntil = next
			result.BonusDays = bonusDays
		}

		now := time.Now().Unix()
		res, err := tx.ExecContext(ctx,
			`UPDATE users
			 SET android_app_first_seen = CASE WHEN android_app_first_seen = 0 THEN ? ELSE android_app_first_seen END,
			     android_app_last_seen = ?, android_app_version = ?
			 WHERE id = ?`, now, now, version, uid)
		if err != nil {
			return fmt.Errorf("记录 Android 应用使用失败: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
	return result, err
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
