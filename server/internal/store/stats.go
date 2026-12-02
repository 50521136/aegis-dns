package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/50521136/aegis-dns/server/internal/id"
	"github.com/50521136/aegis-dns/server/internal/model"
)

// === 统计写入（dnsd 侧批量落库）===

// RollupBucket 是一个 5 分钟聚合桶，dnsd 每 60s 批量提交一次。
type RollupBucket struct {
	UserID     string
	TS         int64
	Total      int64
	Blocked    int64
	Cached     int64
	Allowed    int64
	LatencySum int64
}

// TopBucket 是一个 TOP 域名聚合桶。
type TopBucket struct {
	UserID  string
	TS      int64
	Domain  string
	Hits    int64
	Blocked int64
}

// WriteStats 在一个事务里批量写入 rollup、top 域名与查询日志。
//
// 单事务的意义：dnsd 每 60s 攒一批，一次提交。如果逐条提交，SQLite 每秒
// 都要 fsync，几百 QPS 就会把磁盘打满（文档 R4 的对策之一）。
func (s *Store) WriteStats(ctx context.Context, rollups []RollupBucket, tops []TopBucket, logs []model.QueryLogRow) error {
	if len(rollups) == 0 && len(tops) == 0 && len(logs) == 0 {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if len(rollups) > 0 {
			stmt, err := tx.PrepareContext(ctx,
				`INSERT INTO query_rollup (user_id, ts, total, blocked, cached, allowed, latency_sum)
				 VALUES (?,?,?,?,?,?,?)
				 ON CONFLICT(user_id, ts) DO UPDATE SET
				   total = total + excluded.total,
				   blocked = blocked + excluded.blocked,
				   cached = cached + excluded.cached,
				   allowed = allowed + excluded.allowed,
				   latency_sum = latency_sum + excluded.latency_sum`)
			if err != nil {
				return err
			}
			defer stmt.Close()
			for _, r := range rollups {
				if _, err := stmt.ExecContext(ctx, r.UserID, r.TS, r.Total, r.Blocked, r.Cached, r.Allowed, r.LatencySum); err != nil {
					return err
				}
			}
		}
		if len(tops) > 0 {
			stmt, err := tx.PrepareContext(ctx,
				`INSERT INTO top_domains (user_id, ts, domain, hits, blocked)
				 VALUES (?,?,?,?,?)
				 ON CONFLICT(user_id, ts, domain) DO UPDATE SET
				   hits = hits + excluded.hits,
				   blocked = blocked + excluded.blocked`)
			if err != nil {
				return err
			}
			defer stmt.Close()
			for _, t := range tops {
				if _, err := stmt.ExecContext(ctx, t.UserID, t.TS, t.Domain, t.Hits, t.Blocked); err != nil {
					return err
				}
			}
		}
		if len(logs) > 0 {
			stmt, err := tx.PrepareContext(ctx,
				`INSERT INTO query_log (user_id, ts, domain, qtype, rcode, action, cache_hit, client, latency_ms,
				                        proto, ecs, upstream, answer, tracker, client_name, side)
				 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
			if err != nil {
				return err
			}
			defer stmt.Close()
			for _, l := range logs {
				if _, err := stmt.ExecContext(ctx, l.UserID, l.TS, l.Domain, l.QType, l.RCode, l.Action,
					boolInt(l.CacheHit), l.Client, l.LatencyMS,
					l.Proto, l.ECS, l.Upstream, l.Answer, l.Tracker, l.ClientName, l.Side); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// === 统计读取（apid 侧）===

// StatsSummary 是总览统计。
type StatsSummary struct {
	Total      int64   `json:"total"`
	Blocked    int64   `json:"blocked"`
	Cached     int64   `json:"cached"`
	Allowed    int64   `json:"allowed"`
	BlockRate  float64 `json:"block_rate"`
	CacheRate  float64 `json:"cache_hit_rate"`
	AvgLatency float64 `json:"avg_latency_ms"`
}

// Summary 汇总某用户在某时间区间内的统计。
//
// uid 为空表示全局（管理员视角）；否则只统计该用户。
func (s *Store) Summary(ctx context.Context, uid string, since int64) (*StatsSummary, error) {
	where := []string{"ts >= ?"}
	args := []any{since}
	if uid != "" {
		where = append(where, "user_id = ?")
		args = append(args, uid)
	}
	var out StatsSummary
	var latencySum int64
	err := s.read.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(total),0), COALESCE(SUM(blocked),0), COALESCE(SUM(cached),0),
		        COALESCE(SUM(allowed),0), COALESCE(SUM(latency_sum),0)
		 FROM query_rollup WHERE `+strings.Join(where, " AND "), args...).
		Scan(&out.Total, &out.Blocked, &out.Cached, &out.Allowed, &latencySum)
	if err != nil {
		return nil, fmt.Errorf("汇总统计失败: %w", err)
	}
	if out.Total > 0 {
		out.BlockRate = float64(out.Blocked) / float64(out.Total)
		out.CacheRate = float64(out.Cached) / float64(out.Total)
		out.AvgLatency = float64(latencySum) / float64(out.Total)
	}
	return &out, nil
}

// TimePoint 是时间序列上的一个点。
type TimePoint struct {
	TS      int64 `json:"ts"`
	Total   int64 `json:"total"`
	Blocked int64 `json:"blocked"`
	Cached  int64 `json:"cached"`
	Allowed int64 `json:"allowed"`
}

// Timeseries 返回按 interval 秒对齐的时间序列。
func (s *Store) Timeseries(ctx context.Context, uid string, since, interval int64) ([]TimePoint, error) {
	if interval <= 0 {
		interval = 3600
	}
	where := []string{"ts >= ?"}
	args := []any{since}
	if uid != "" {
		where = append(where, "user_id = ?")
		args = append(args, uid)
	}
	// 用整数除法对齐到 interval 边界，避免 Go 侧再做一轮聚合。
	rows, err := s.read.QueryContext(ctx,
		`SELECT (ts / ?) * ? AS bucket,
		        COALESCE(SUM(total),0), COALESCE(SUM(blocked),0),
		        COALESCE(SUM(cached),0), COALESCE(SUM(allowed),0)
		 FROM query_rollup WHERE `+strings.Join(where, " AND ")+`
		 GROUP BY bucket ORDER BY bucket`, append([]any{interval, interval}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("查询时间序列失败: %w", err)
	}
	defer rows.Close()
	var out []TimePoint
	for rows.Next() {
		var p TimePoint
		if err := rows.Scan(&p.TS, &p.Total, &p.Blocked, &p.Cached, &p.Allowed); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// TopDomain 是 TOP 域名条目。
type TopDomain struct {
	Domain  string `json:"domain"`
	Hits    int64  `json:"hits"`
	Blocked int64  `json:"blocked"`
}

// TopDomains 返回某区间内的 TOP 域名。
//
// blockedOnly 为 true 时只统计被拦截的域名（对应 ?type=blocked）。
func (s *Store) TopDomains(ctx context.Context, uid string, since int64, limit int, blockedOnly bool) ([]TopDomain, error) {
	where := []string{"ts >= ?"}
	args := []any{since}
	if uid != "" {
		where = append(where, "user_id = ?")
		args = append(args, uid)
	}
	having := ""
	if blockedOnly {
		having = " HAVING SUM(blocked) > 0"
	}
	args = append(args, limit)
	rows, err := s.read.QueryContext(ctx,
		`SELECT domain, COALESCE(SUM(hits),0) AS h, COALESCE(SUM(blocked),0) AS b
		 FROM top_domains WHERE `+strings.Join(where, " AND ")+`
		 GROUP BY domain`+having+`
		 ORDER BY `+orderByForTop(blockedOnly)+` DESC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("查询 TOP 域名失败: %w", err)
	}
	defer rows.Close()
	var out []TopDomain
	for rows.Next() {
		var t TopDomain
		if err := rows.Scan(&t.Domain, &t.Hits, &t.Blocked); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func orderByForTop(blockedOnly bool) string {
	if blockedOnly {
		return "b"
	}
	return "h"
}

// UniqueDomains 返回区间内的唯一域名数。
func (s *Store) UniqueDomains(ctx context.Context, uid string, since int64) (int64, error) {
	where := []string{"ts >= ?"}
	args := []any{since}
	if uid != "" {
		where = append(where, "user_id = ?")
		args = append(args, uid)
	}
	var n int64
	err := s.read.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT domain) FROM top_domains WHERE `+strings.Join(where, " AND "), args...).Scan(&n)
	return n, err
}

// QueryLogFilter 是查询日志的筛选条件。
type QueryLogFilter struct {
	UserID string
	Domain string
	Action string
	Limit  int
	Offset int
	// SinceTS > 0 时只返回该时间之后的记录。
	// 用户「清空自己的日志」不删数据，只把自己的视图起点往后推，
	// 靠的就是这个字段；管理员查询不传，所以不受影响。
	SinceTS int64
}

// CountUserQueriesSince 从 query_rollup 汇总某个用户在 since 之后的请求总量。
//
// 不能用 query_log 统计：它只保留很短时间（可能被设成 10 分钟），
// 拿它算「今日请求量」会得到一个明显偏小的数。query_rollup 是按
// 5 分钟对齐的聚合表，不受日志保留策略影响。
func (s *Store) CountUserQueriesSince(ctx context.Context, uid string, since int64) (int64, error) {
	var n int64
	err := s.read.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(total),0) FROM query_rollup WHERE user_id = ? AND ts >= ?`,
		uid, since).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("统计用户请求量失败: %w", err)
	}
	return n, nil
}

// QueryLogs 分页查询日志。
func (s *Store) QueryLogs(ctx context.Context, f QueryLogFilter) ([]model.QueryLogRow, int, error) {
	where := []string{"1=1"}
	args := []any{}
	// UserID 为空表示查全站（管理员视角），非空则限定到单个用户。
	if f.UserID != "" {
		where = append(where, "l.user_id = ?")
		args = append(args, f.UserID)
	}
	if f.Domain != "" {
		where = append(where, "l.domain LIKE ?")
		args = append(args, "%"+f.Domain+"%")
	}
	if f.Action != "" {
		where = append(where, "l.action = ?")
		args = append(args, f.Action)
	}
	if f.SinceTS > 0 {
		where = append(where, "l.ts > ?")
		args = append(args, f.SinceTS)
	}
	clause := " WHERE " + strings.Join(where, " AND ")

	var total int
	if err := s.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM query_log l`+clause, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("统计查询日志失败: %w", err)
	}

	args = append(args, f.Limit, f.Offset)
	// LEFT JOIN 而不是 JOIN：用户被删后日志仍保留，要能看到历史行。
	rows, err := s.read.QueryContext(ctx,
		`SELECT l.id, l.user_id, COALESCE(u.username,''), l.ts, l.domain, l.qtype, l.rcode, l.action, l.cache_hit, l.client, l.latency_ms,
		        l.proto, l.ecs, l.upstream, l.answer, l.tracker, l.client_name, l.side
		 FROM query_log l LEFT JOIN users u ON u.id = l.user_id`+clause+
			` ORDER BY l.ts DESC, l.id DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("查询日志失败: %w", err)
	}
	defer rows.Close()
	var out []model.QueryLogRow
	for rows.Next() {
		var l model.QueryLogRow
		var cacheHit int
		if err := rows.Scan(&l.ID, &l.UserID, &l.Username, &l.TS, &l.Domain, &l.QType, &l.RCode, &l.Action, &cacheHit, &l.Client, &l.LatencyMS,
			&l.Proto, &l.ECS, &l.Upstream, &l.Answer, &l.Tracker, &l.ClientName, &l.Side); err != nil {
			return nil, 0, err
		}
		l.CacheHit = cacheHit != 0
		out = append(out, l)
	}
	return out, total, rows.Err()
}

// Cleanup 按保留期清理统计与日志，返回删除行数。
const (
	// maxRollupRows / maxTopDomainRows 是「保留期设为 0」时的行数兜底上限。
	//
	// 取这两个数的依据（56 用户规模实测）：
	//   - query_rollup：每用户每 5 分钟一行 ≈ 每天 288 行/用户，
	//     2000 万行 ≈ 1200 天 × 56 用户，足够长期趋势，也远小于磁盘风险线；
	//   - top_domains：线上 24 小时约 50 万行（长尾域名多），
	//     500 万行 ≈ 10 天量级，配合「按 ts 删最旧」不会突然把图表清空。
	//
	// 上限只在 retentionDays=0 时生效；设了天数就按天数删，两个机制不叠加。
	maxRollupRows    = 20_000_000
	maxTopDomainRows = 5_000_000
)

func (s *Store) Cleanup(ctx context.Context, retentionDays, logRetentionMin, maxLogRows int) (map[string]int64, error) {
	out := map[string]int64{}
	now := time.Now().Unix()

	// retentionDays <= 0 表示「不按时间清理」。必须显式判断：
	// 直接算 now - 0 得到的就是 now，会把全部历史数据删光。
	type del struct {
		name string
		sql  string
		args []any
	}
	var jobs []del
	if retentionDays > 0 {
		statCutoff := now - int64(retentionDays)*86400
		jobs = append(jobs,
			del{"query_rollup", `DELETE FROM query_rollup WHERE ts < ?`, []any{statCutoff}},
			del{"top_domains", `DELETE FROM top_domains WHERE ts < ?`, []any{statCutoff}},
		)
	}
	// 查询日志按分钟保留（默认 60 分钟）。
	// 原来按天（默认 7 天），小机器上几百万行会把磁盘和分页查询一起拖死；
	// 而日志的用途只是「刚才那条为什么被拦」，一小时足够定位。
	if logRetentionMin > 0 {
		logCutoff := now - int64(logRetentionMin)*60
		jobs = append(jobs, del{"query_log", `DELETE FROM query_log WHERE ts < ?`, []any{logCutoff}})
	}
	// 汇总表在 retentionDays=0（「不按时间清理」）下会**无界增长** ——
	// 线上就是这么把 top_domains 涨到 52.9 万行的：管理员把保留期设成 0
	// 本意是「别删我的历史统计」，结果变成「长到把磁盘吃满」。
	//
	// 保留「0 = 不按时间删」这个语义，但同时叠一层**行数上限**兜底：
	// 老数据留下来是好事，但无限增长不是。上限按「长期趋势还能看」的量级取
	// （rollup 每用户每 5 分钟一行；top_domains 每用户每桶每域名一行）。
	if retentionDays <= 0 {
		// 注意：query_rollup 与 top_domains 都是 **WITHOUT ROWID** 表
		// （主键分别是 (user_id,ts) 与 (user_id,ts,domain)），所以不能用 rowid
		// 定位 —— 第一版就写成了 `WHERE rowid IN (SELECT rowid ...)`，
		// 直接报 `no such column: rowid`。改成「先算出截断的 ts 边界，再按 ts 删」，
		// 既兼容 WITHOUT ROWID，也能走 idx_rollup_ts / idx_top_ts 索引。
		//
		// 边界取第 (总数-上限) 条的 ts：ts 小于它的行都删掉，数量自然收敛到上限附近
		// （同一 ts 有多行时会略少，对统计表无所谓）。
		jobs = append(jobs,
			del{"query_rollup", `DELETE FROM query_rollup WHERE ts < (
				SELECT ts FROM query_rollup ORDER BY ts ASC LIMIT 1 OFFSET MAX(0, (SELECT COUNT(*) FROM query_rollup) - ?))`,
				[]any{maxRollupRows}},
			del{"top_domains", `DELETE FROM top_domains WHERE ts < (
				SELECT ts FROM top_domains ORDER BY ts ASC LIMIT 1 OFFSET MAX(0, (SELECT COUNT(*) FROM top_domains) - ?))`,
				[]any{maxTopDomainRows}},
		)
	}
	jobs = append(jobs, del{"refresh_tokens", `DELETE FROM refresh_tokens WHERE expires_at < ?`, []any{now}})

	err := s.tx(ctx, func(tx *sql.Tx) error {
		for _, q := range jobs {
			res, err := tx.ExecContext(ctx, q.sql, q.args...)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			out[q.name] += n
		}
		// 查询日志再叠一层总量上限，防止「保留期没到但已经几百万条」。
		if maxLogRows > 0 {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM query_log`).Scan(&n); err != nil {
				return err
			}
			if n > maxLogRows {
				excess := n - maxLogRows
				res, err := tx.ExecContext(ctx,
					`DELETE FROM query_log WHERE id IN (SELECT id FROM query_log ORDER BY id ASC LIMIT ?)`, excess)
				if err != nil {
					return err
				}
				d, _ := res.RowsAffected()
				out["query_log"] += d
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("清理过期数据失败: %w", err)
	}
	// SQLite 删行不还盘：文件大小只增不减，1 小时日志攒下的 5 万行删掉后
	// 页还在 free list 里，库文件依旧是 121MB。incremental_vacuum 会把这些
	// 空闲页还给文件系统，让库文件跟着日志一起缩回去。
	// 只有 auto_vacuum=INCREMENTAL 的库才生效，否则是一条空操作，不会报错。
	if out["query_log"] > 0 {
		if _, err := s.write.ExecContext(ctx, "PRAGMA incremental_vacuum"); err != nil {
			// 收缩失败不影响清理结果，记在返回值里让调用方知道
			out["vacuum_error"] = 0
		}
	}
	return out, nil
}

// === 令牌 ===

// ErrRefreshTokenInvalid 表示 refresh token 不能被消费。
//
// 轮转必须在写事务内重新检查旧 token，调用方据此返回未授权；其它错误
// （例如新 token 的唯一键冲突或数据库故障）必须保留为持久化错误。
var ErrRefreshTokenInvalid = errors.New("refresh token 无效、已撤销、已过期或用户不匹配")

// SaveRefreshToken 记录一个 refresh token 的 jti，用于支持撤销。
func (s *Store) SaveRefreshToken(ctx context.Context, jti, uid string, expiresAt int64) error {
	_, err := s.write.ExecContext(ctx,
		`INSERT INTO refresh_tokens (jti, user_id, expires_at, revoked) VALUES (?,?,?,0)`,
		jti, uid, expiresAt)
	if err != nil {
		return fmt.Errorf("保存 refresh token 失败: %w", err)
	}
	return nil
}

// RotateRefreshToken 在一个事务内消费旧 token 并保存新 token。
//
// UPDATE 的条件同时约束 jti、用户、撤销状态和过期时间，并检查受影响行数；
// 这样并发轮转同一个旧 token 时只有一个事务能消费成功。新 token 插入失败
// 会让整个事务回滚，旧 token 保持可用，且唯一键冲突不会被吞掉。
func (s *Store) RotateRefreshToken(ctx context.Context, oldJTI, newJTI, uid string, expiresAt int64) error {
	now := time.Now().Unix()
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE refresh_tokens
			SET revoked = 1
			WHERE jti = ? AND user_id = ? AND revoked = 0 AND expires_at > ?`,
			oldJTI, uid, now)
		if err != nil {
			return fmt.Errorf("消费旧 refresh token 失败: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("检查旧 refresh token 消费结果失败: %w", err)
		}
		if n != 1 {
			return ErrRefreshTokenInvalid
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO refresh_tokens (jti, user_id, expires_at, revoked) VALUES (?,?,?,0)`,
			newJTI, uid, expiresAt); err != nil {
			return fmt.Errorf("保存新 refresh token 失败: %w", err)
		}
		return nil
	})
}

// IsRefreshTokenValid 判断 jti 是否仍然有效（存在、未撤销、未过期）。
func (s *Store) IsRefreshTokenValid(ctx context.Context, jti string) (bool, error) {
	var revoked int
	var expires int64
	err := s.read.QueryRowContext(ctx, `SELECT revoked, expires_at FROM refresh_tokens WHERE jti = ?`, jti).
		Scan(&revoked, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return revoked == 0 && expires > time.Now().Unix(), nil
}

// RevokeRefreshToken 撤销单个 refresh token。
func (s *Store) RevokeRefreshToken(ctx context.Context, jti string) error {
	_, err := s.write.ExecContext(ctx, `UPDATE refresh_tokens SET revoked = 1 WHERE jti = ?`, jti)
	return err
}

// RevokeAllUserTokens 撤销某用户的全部 refresh token（改密码后调用）。
func (s *Store) RevokeAllUserTokens(ctx context.Context, uid string) error {
	_, err := s.write.ExecContext(ctx, `UPDATE refresh_tokens SET revoked = 1 WHERE user_id = ?`, uid)
	return err
}

// PATToken 是一条长期 API Token 的元信息（不含原文）。
type PATToken struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Prefix    string `json:"prefix"`
	CreatedAt int64  `json:"-"`
	LastUsed  int64  `json:"-"`
	ExpiresAt int64  `json:"-"`
}

// CreatePAT 保存一个 PAT 的哈希。
func (s *Store) CreatePAT(ctx context.Context, uid, name, hash, prefix string, expiresAt int64) (string, error) {
	pid := id.New("pat_")
	_, err := s.write.ExecContext(ctx,
		`INSERT INTO pat_tokens (id, user_id, name, token_hash, prefix, created_at, expires_at)
		 VALUES (?,?,?,?,?,?,?)`, pid, uid, name, hash, prefix, time.Now().Unix(), expiresAt)
	if err != nil {
		return "", fmt.Errorf("创建 API Token 失败: %w", err)
	}
	return pid, nil
}

// ListPATs 列出某用户的 PAT 元信息。
func (s *Store) ListPATs(ctx context.Context, uid string) ([]*PATToken, error) {
	rows, err := s.read.QueryContext(ctx,
		`SELECT id, name, prefix, created_at, last_used, expires_at FROM pat_tokens WHERE user_id = ? ORDER BY created_at DESC`, uid)
	if err != nil {
		return nil, fmt.Errorf("列出 API Token 失败: %w", err)
	}
	defer rows.Close()
	var out []*PATToken
	for rows.Next() {
		var p PATToken
		if err := rows.Scan(&p.ID, &p.Name, &p.Prefix, &p.CreatedAt, &p.LastUsed, &p.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, &p)
	}
	return out, rows.Err()
}

// DeletePAT 删除一个 PAT。
func (s *Store) DeletePAT(ctx context.Context, uid, pid string) error {
	res, err := s.write.ExecContext(ctx, `DELETE FROM pat_tokens WHERE id = ? AND user_id = ?`, pid, uid)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// LookupPAT 按哈希查出归属用户，并刷新 last_used。
func (s *Store) LookupPAT(ctx context.Context, hash string) (string, error) {
	var uid string
	var expires int64
	err := s.read.QueryRowContext(ctx, `SELECT user_id, expires_at FROM pat_tokens WHERE token_hash = ?`, hash).
		Scan(&uid, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if expires > 0 && expires < time.Now().Unix() {
		return "", ErrNotFound
	}
	// 更新使用时间是「尽力而为」：失败不影响鉴权结果。
	_, _ = s.write.ExecContext(ctx, `UPDATE pat_tokens SET last_used = ? WHERE token_hash = ?`, time.Now().Unix(), hash)
	return uid, nil
}

// UserTrafficRow 是某个用户在时间区间内的请求量汇总，用于管理员排行榜。
type UserTrafficRow struct {
	UserID    string  `json:"user_id"`
	Username  string  `json:"username"`
	Total     int64   `json:"total"`
	Blocked   int64   `json:"blocked"`
	Allowed   int64   `json:"allowed"`
	Cached    int64   `json:"cached"`
	BlockRate float64 `json:"block_rate"`
}

// UserTraffic 按用户汇总请求量，供管理员排行榜使用。
//
// 用 LEFT JOIN 而不是 JOIN：用户被删后 rollup 里仍有历史数据，
// 直接内连会让这些行从排行榜里消失，看起来像「总请求量对不上」。
func (s *Store) UserTraffic(ctx context.Context, since int64, limit int) ([]UserTrafficRow, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := s.read.QueryContext(ctx,
		`SELECT r.user_id, COALESCE(u.username,''),
		        COALESCE(SUM(r.total),0), COALESCE(SUM(r.blocked),0),
		        COALESCE(SUM(r.allowed),0), COALESCE(SUM(r.cached),0)
		 FROM query_rollup r
		 LEFT JOIN users u ON u.id = r.user_id
		 WHERE r.ts >= ?
		 GROUP BY r.user_id, u.username
		 ORDER BY SUM(r.total) DESC
		 LIMIT ?`, since, limit)
	if err != nil {
		return nil, fmt.Errorf("按用户汇总失败: %w", err)
	}
	defer rows.Close()

	out := []UserTrafficRow{}
	for rows.Next() {
		var it UserTrafficRow
		if err := rows.Scan(&it.UserID, &it.Username, &it.Total, &it.Blocked, &it.Allowed, &it.Cached); err != nil {
			return nil, err
		}
		if it.Total > 0 {
			it.BlockRate = float64(it.Blocked) / float64(it.Total)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// DailyReportData 是某一天某个用户的汇总，供邮件日报使用。
type DailyReportData struct {
	Total      int64
	Blocked    int64
	Cached     int64
	LatencySum int64 // 用于算平均延迟
	Requests   int64 // 有延迟记录的请求数
	TopDomains []TopDomain
}

// DailyReport 汇总 [from, to) 区间的数据。
//
// 数据来自 query_rollup 与 top_domains，都不受查询日志保留策略影响 ——
// 日志可能只留 10 分钟，但日报要覆盖整天。
func (s *Store) DailyReport(ctx context.Context, uid string, from, to int64, topN int) (*DailyReportData, error) {
	out := &DailyReportData{}
	err := s.read.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(total),0), COALESCE(SUM(blocked),0),
		        COALESCE(SUM(cached),0), COALESCE(SUM(latency_sum),0)
		   FROM query_rollup WHERE user_id = ? AND ts >= ? AND ts < ?`,
		uid, from, to).Scan(&out.Total, &out.Blocked, &out.Cached, &out.LatencySum)
	if err != nil {
		return nil, fmt.Errorf("汇总日报数据失败: %w", err)
	}
	// latency_sum 是每条请求的毫秒数之和，平均延迟要除以请求数。
	// 这里用 total 近似：rollup 里每条请求都会累加延迟，
	// 少部分无应答的查询延迟记 0，会让平均值略微偏低，可以接受。
	out.Requests = out.Total

	if topN <= 0 {
		topN = 5
	}
	rows, err := s.read.QueryContext(ctx,
		`SELECT domain, COALESCE(SUM(hits),0)
		   FROM top_domains WHERE user_id = ? AND ts >= ? AND ts < ?
		  GROUP BY domain ORDER BY SUM(hits) DESC LIMIT ?`,
		uid, from, to, topN)
	if err != nil {
		return nil, fmt.Errorf("汇总日报 TOP 域名失败: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var t TopDomain
		if err := rows.Scan(&t.Domain, &t.Hits); err != nil {
			return nil, err
		}
		out.TopDomains = append(out.TopDomains, t)
	}
	return out, rows.Err()
}
