package subsub

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/store"
)

// refreshBudget 是单个订阅在一次定时刷新里的总预算。
//
// FetchTimeout（300s）是**单次网络尝试**的上限，而一轮刷新里还有
// 镜像回退、重试、解析、写库。给一个粗于单次请求、细于整个窗口的
// 上限，避免某个源卡死把整个摊开窗口拖过界。
//
// 取 6 分钟而不是更大：一轮刷新摊在 60 分钟内，单订阅上限 6 分钟时
// 即使最坏情况也不会把窗口挤爆。
const refreshBudget = 6 * time.Minute

// RefreshResult 是一次订阅刷新的结果。
type RefreshResult struct {
	SubID       string `json:"id"`
	LastCount   int    `json:"last_count"`
	LastStatus  string `json:"last_status"`
	FetchedAt   int64  `json:"last_fetched"`
	DurationMS  int64  `json:"duration_ms"`
	NotModified bool   `json:"not_modified"`
}

// Manager 负责订阅的拉取与入库。
//
// 它不直接写快照：刷新完成后通过 onChanged 回调通知 coord 重建，
// 这样「谁改了数据」和「怎么发布配置」两件事保持解耦。
type Manager struct {
	st      *store.Store
	fetcher *Fetcher
	log     *slog.Logger
	// onChanged 在条目真正写库之后通知上层重建快照。
	//
	// global 来自订阅自身（sub.IsGlobal），不是来自「谁调用了刷新」：
	// 全局订阅的条目对所有启用全局层的用户生效，只按创建者重建会让
	// 其他人一直停留在旧规则上。
	onChanged func(ctx context.Context, userID string, global bool)

	// locks 按 sub_id 串行化刷新，避免用户连点两次「立即刷新」
	// 导致同一订阅的两个事务互相覆盖（文档 6.3 并发控制）。
	locks sync.Map
	// sem 限制跨订阅的并发拉取数。
	sem chan struct{}
}

// NewManager 创建订阅管理器。
func NewManager(st *store.Store, log *slog.Logger, onChanged func(context.Context, string, bool)) *Manager {
	return &Manager{
		st:        st,
		fetcher:   NewFetcher(),
		log:       log,
		onChanged: onChanged,
		sem:       make(chan struct{}, 4),
	}
}

// subLock 取得某个订阅的互斥锁。
func (m *Manager) subLock(subID string) *sync.Mutex {
	v, _ := m.locks.LoadOrStore(subID, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// Refresh 刷新单个订阅。
func (m *Manager) Refresh(ctx context.Context, sub *model.Subscription) (*RefreshResult, error) {
	return m.refresh(ctx, sub, false, nil)
}

// RefreshForce 忽略 ETag / Last-Modified，强制完整重新拉取并重新解析。
//
// 存在的理由：条目上限、解析规则这类设置改完之后，已经缓存的订阅会一直走
// 304，永远不会用新设置重新解析 —— 管理员改了配置却看不到任何变化，
// 还以为是设置没生效。强制刷新给一个明确的「现在就按新规则重算」入口。
func (m *Manager) RefreshForce(ctx context.Context, sub *model.Subscription) (*RefreshResult, error) {
	return m.refresh(ctx, sub, true, nil)
}

func (m *Manager) refresh(ctx context.Context, sub *model.Subscription, force bool, sess *refreshSession) (*RefreshResult, error) {
	mu := m.subLock(sub.ID)
	mu.Lock()
	defer mu.Unlock()

	// 全局并发上限。
	select {
	case m.sem <- struct{}{}:
		defer func() { <-m.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	start := time.Now()
	res := &RefreshResult{SubID: sub.ID}
	// 任何一步失败都保留上次成功的条目数和条件请求头，确保下一次可以重试。
	recordFailure := func(err error) int {
		res.LastStatus = DescribeStatus(err)
		res.FetchedAt = time.Now().Unix()
		res.DurationMS = time.Since(start).Milliseconds()
		count, failures, uerr := m.st.RecordSubFailure(ctx, sub.ID, res.LastStatus, res.FetchedAt)
		if uerr != nil {
			m.log.Warn("更新订阅状态失败", "sub", sub.ID, "err", uerr)
			count, failures = sub.LastCount, sub.FailCount+1
		}
		res.LastCount = count
		return failures
	}

	etag, lastMod := sub.LastETag, sub.LastModified
	if force {
		// 传空值让 Fetch 不带 If-None-Match / If-Modified-Since
		etag, lastMod = "", ""
	}

	// 一轮刷新内按内容等价键共享下载与解析。
	//
	// 只在 sess 非 nil（定时批量刷新）时生效：用户手动点「立即刷新」
	// 有明确的目标订阅，跟别的订阅共享结果没有收益，反而容易让人
	// 疑惑「我刷的是这个，为什么状态里显示的是另一个的耗时」。
	var canonKey string
	if sess != nil && !force {
		canonKey = CanonicalURL(sub.URL)
	}
	var fetchKey string
	if canonKey != "" {
		// Different validators can produce different 304/200 results even for
		// the same source. Share only equivalent conditional requests; a 304
		// received by a subscriber without prior content is fetched again below.
		fetchKey = canonKey + "\x00" + etag + "\x00" + lastMod
	}

	var fr *FetchResult
	var err error
	// 订阅自己配了超时就用它，否则走全局默认（0 会让 FetchTimeout 用默认值）。
	var subTimeout time.Duration
	if sub.TimeoutSec > 0 {
		subTimeout = time.Duration(sub.TimeoutSec) * time.Second
	}
	if fetchKey != "" {
		fr, err = sess.fetch.do(fetchKey, func() (*FetchResult, error) {
			return m.fetcher.FetchTimeout(ctx, sub.URL, etag, lastMod, subTimeout)
		})
	} else {
		fr, err = m.fetcher.FetchTimeout(ctx, sub.URL, etag, lastMod, subTimeout)
	}
	if err != nil {
		failures := recordFailure(err)
		m.log.Warn("订阅刷新失败，保留旧规则", "sub", sub.ID, "url", sub.URL, "err", err, "fail_count", failures)
		return res, fmt.Errorf("刷新订阅失败: %w", err)
	}

	if fr.NotModified {
		hasContent, contentErr := m.st.HasSubContent(ctx, sub.ID)
		if contentErr != nil {
			recordFailure(contentErr)
			return nil, fmt.Errorf("确认订阅已有内容失败: %w", contentErr)
		}
		if !hasContent {
			// A 304 cannot initialize a subscriber that never received the body.
			fr, err = m.fetcher.FetchTimeout(ctx, sub.URL, "", "", subTimeout)
			if err != nil {
				recordFailure(err)
				return res, fmt.Errorf("订阅缺少可复用内容且完整拉取失败: %w", err)
			}
			if fr.NotModified {
				err = fmt.Errorf("订阅源无条件请求仍返回 HTTP 304")
				recordFailure(err)
				return res, err
			}
		}
	}
	if fr.NotModified {
		res.NotModified = true
		// 304 时**保留原有的 ok 后缀**，不要一律写成 "ok"。
		//
		// 状态里的「忽略 N 条指向固定 IP 的改写」「含 N 条改写降级为拦截」
		// 描述的是这份源的内容特征，内容没变这些特征就没变。写成裸 "ok"
		// 会把它抹掉 —— 实测升级解析器后强制刷新，304 一覆盖，
		// 管理员再也看不出这份源里还有 147 行改写被忽略。
		// 原状态是 error（上次失败）时才需要恢复成 ok。
		status := sub.LastStatus
		if status == "" || strings.HasPrefix(status, "error") || strings.HasPrefix(status, model.StatusPending) {
			status = "ok"
		}
		res.LastStatus = status
		res.LastCount = sub.LastCount
		res.FetchedAt = time.Now().Unix()
		res.DurationMS = time.Since(start).Milliseconds()
		if uerr := m.st.UpdateSubStatus(ctx, sub.ID, pick(fr.ETag, sub.LastETag), pick(fr.LastModified, sub.LastModified), status, res.FetchedAt, sub.LastCount, 0); uerr != nil {
			m.log.Warn("更新订阅状态失败", "sub", sub.ID, "err", uerr)
		}
		m.log.Debug("订阅未变更（304）", "sub", sub.ID)
		m.publishIfPending(ctx, sub)
		return res, nil
	}

	// 解析结果同样按「实际响应 + 格式 + 列表类型」共享：24 万条列表里跑一遍
	// `||domain^` 正则并不便宜，同组第二份没必要重跑。
	var parsed *ParseResult
	if canonKey != "" {
		key := parseKey{fr, sub.Format, sub.ListType}
		if cached, ok := sess.parse.get(key); ok {
			parsed = cached
		} else {
			parsed, err = Parse(fr.Content, Format(sub.Format), sub.ListType)
			if err == nil {
				sess.parse.put(key, parsed)
			}
		}
	} else {
		parsed, err = Parse(fr.Content, Format(sub.Format), sub.ListType)
	}
	if err != nil {
		recordFailure(err)
		m.log.Warn("订阅解析失败，保留旧规则", "sub", sub.ID, "err", err)
		return res, err
	}

	mixed := parsed.Entries
	if set, serr := m.st.GetSettings(ctx); serr == nil && set.MaxSubEntries > 0 && len(mixed) > set.MaxSubEntries {
		primary := "block"
		if sub.ListType == model.ListAllow {
			primary = "allow"
		}
		mixed = limitPrimary(mixed, primary, set.MaxSubEntries)
		if dropped := len(parsed.Entries) - len(mixed); dropped > 0 {
			m.log.Warn("订阅条目超过上限，已截断", "sub", sub.ID, "url", sub.URL,
				"got", set.MaxSubEntries+dropped, "limit", set.MaxSubEntries)
		}
	}

	changed, err := m.st.ReplaceSubEntriesMixedIfChanged(ctx, sub.ID, mixed)
	if err != nil {
		recordFailure(err)
		return res, fmt.Errorf("写入订阅条目失败: %w", err)
	}

	// Parse 已按域名去重，截断后可直接得到有效条数，无需再扫描条目表。
	count := len(mixed)
	res.NotModified = !changed
	now := time.Now().Unix()
	// 有降级时把数字写进状态：这份源是靠把 $dnsrewrite 降级成拦/放才生效的，
	// 状态里不体现的话，排查「为什么某条规则没按改写生效」时无从下手。
	status := "ok"
	if parsed.RewriteDowngraded > 0 {
		status = fmt.Sprintf("ok: 含 %d 条改写降级为拦截", parsed.RewriteDowngraded)
	}
	// 「改写目标指向真实地址」的行被忽略时必须写进状态：这类行表达的是
	// 加速（指定优选 IP），订阅层承载不了改写，忽略是对的；但不说明的话，
	// 用户对比源里的条数会觉得「少了一些规则」。
	if parsed.RewriteIgnored > 0 {
		if status == "ok" {
			status = fmt.Sprintf("ok: 忽略 %d 条指向固定 IP 的改写", parsed.RewriteIgnored)
		} else {
			status = fmt.Sprintf("%s，忽略 %d 条指向固定 IP 的改写", status, parsed.RewriteIgnored)
		}
	}
	if err := m.st.UpdateSubStatus(ctx, sub.ID, fr.ETag, fr.LastModified, status, now, count, 0); err != nil {
		m.log.Warn("更新订阅状态失败", "sub", sub.ID, "err", err)
	}

	res.LastCount = count
	res.LastStatus = status
	res.FetchedAt = now
	res.DurationMS = time.Since(start).Milliseconds()

	m.log.Info("订阅已刷新",
		"sub", sub.ID,
		"url", sub.URL,
		"changed", changed,
		"entries", count,
		"skipped", parsed.Skipped,
		"rewrite_downgraded", parsed.RewriteDowngraded,
		"rewrite_ignored", parsed.RewriteIgnored,
		"format", parsed.Detected,
		"truncated", fr.Truncated,
		"took_ms", res.DurationMS,
	)

	if changed && m.onChanged != nil {
		m.onChanged(ctx, sub.UserID, sub.IsGlobal)
	} else {
		m.publishIfPending(ctx, sub)
	}
	return res, nil
}

func (m *Manager) publishIfPending(ctx context.Context, sub *model.Subscription) {
	pending, err := m.st.SubscriptionPublishPending(ctx, sub.UserID, sub.IsGlobal)
	if err != nil {
		m.log.Warn("检查待发布订阅快照失败", "sub", sub.ID, "err", err)
		return
	}
	if pending && m.onChanged != nil {
		m.onChanged(ctx, sub.UserID, sub.IsGlobal)
	}
}

// limitPrimary 只限制主类，保留所有例外（例如拦截列表中的 @@ 放行）。
// 先取到首个超限条目之前的只读前缀，尾部仍有例外时才分配新数组，
// 避免覆盖同组其他订阅复用的解析结果。
func limitPrimary(entries []Entry, primary string, limit int) []Entry {
	for i, e := range entries {
		if e.Kind != primary {
			continue
		}
		if limit > 0 {
			limit--
			continue
		}
		out := entries[:i:i]
		for _, extra := range entries[i+1:] {
			if extra.Kind != primary {
				out = append(out, extra)
			}
		}
		return out
	}
	return entries
}

// refreshGroups 只保留分组后的 ID。下载和解析缓存的生命周期限于同一来源，
// 组内任务结束后即可回收，避免整轮保留所有订阅的正文和规则。
func (m *Manager) refreshGroups(ctx context.Context) ([][]string, int) {
	bySource := make(map[string][]string)
	total := 0
	err := m.st.WalkEnabledSubSources(ctx, func(id, url string) {
		key := CanonicalURL(url)
		bySource[key] = append(bySource[key], id)
		total++
	})
	if err != nil {
		m.log.Error("读取启用订阅失败", "err", err)
		return nil, 0
	}
	groups := make([][]string, 0, len(bySource))
	for _, key := range slices.Sorted(maps.Keys(bySource)) {
		groups = append(groups, bySource[key])
	}
	return groups, total
}

func (m *Manager) refreshByID(ctx context.Context, sid string, sess *refreshSession) (*RefreshResult, error) {
	sub, err := m.st.GetSubByID(ctx, sid)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !sub.Enabled) {
		return nil, nil // 排队期间已被删除或停用。
	}
	if err != nil {
		m.log.Warn("读取订阅失败", "sub", sid, "err", err)
		return nil, err
	}
	return m.refresh(ctx, sub, false, sess)
}

// RefreshAll 刷新全部启用订阅，返回成功与失败计数。
func (m *Manager) RefreshAll(ctx context.Context) (refreshed, failed int) {
	start := time.Now()
	groups, _ := m.refreshGroups(ctx)
	shared := 0
	for _, ids := range groups {
		sess := newRefreshSession()
		for _, sid := range ids {
			if ctx.Err() != nil {
				return refreshed, failed
			}
			if res, err := m.refreshByID(ctx, sid, sess); err != nil {
				failed++
			} else if res != nil {
				refreshed++
			}
		}
		shared += sess.fetch.savedFetches
	}
	if shared > 0 {
		m.log.Info("订阅刷新去重生效", "省掉的重复拉取", shared,
			"耗时", time.Since(start).String())
	}
	return refreshed, failed
}

// Scheduler 周期性刷新订阅（文档 6.3）。
type Scheduler struct {
	mgr      *Manager
	interval time.Duration
	jitter   time.Duration
	log      *slog.Logger
	hour     int
	minute   int
}

// SchedulerOptions 是调度器的可配置项。
type SchedulerOptions struct {
	// IntervalHours 是刷新周期（小时），<=0 时用 24。
	IntervalHours int
	// Hour 是每天几点开始刷新（本地时区 0-23）。
	//
	// 为什么要按「整点」而不是纯粹按 interval 轮转：公共规则源大多在
	// 固定时段更新，深夜刷新对用户影响最小，也让 CPU 尖峰避开业务高峰。
	//
	// **0 是合法值**（0 点刷新是常见需求），所以能不能用 0 取决于
	// HourSet —— 不能只看 Hour >= 0，那会让「没配置」和「设为 0 点」
	// 无法区分，结果默认值永远生效（实测就是这样把默认 3 点变成 0 点、
	// 又把显式配置的 0 点顶成 3 点）。调用方从设置里取值时必须同时置
	// HourSet=true。
	Hour    int
	HourSet bool
	// Minute 是起始分钟（0-59），同样用 MinuteSet 区分未配置与 0。
	Minute    int
	MinuteSet bool
	// SpreadMinutes 是「把这一批订阅摊开的窗口」（分钟）。
	//
	// 原来所有订阅在同一个 tick 里挤着刷新，实测一小时 64 次拉取、
	// 47 次快照重建，每次重建 9-14 秒 —— 2 核机器直接被顶满。
	// 摊开之后同样的工作量分散到整个窗口，CPU 变成平滑的。
	SpreadMinutes int
}

// NewScheduler 用默认选项创建调度器（兼容旧调用）。
func NewScheduler(mgr *Manager, intervalHours int, log *slog.Logger) *Scheduler {
	return NewSchedulerWithOptions(mgr, SchedulerOptions{IntervalHours: intervalHours}, log)
}

// NewSchedulerWithOptions 创建带完整选项的调度器。
func NewSchedulerWithOptions(mgr *Manager, opt SchedulerOptions, log *slog.Logger) *Scheduler {
	if opt.IntervalHours <= 0 {
		opt.IntervalHours = 24
	}
	// 时刻：未显式指定时用凌晨 3 点；指定了就必须落在合法区间，
	// 越界同样回落默认（0 点在这里是合法值）。
	if !opt.HourSet || opt.Hour < 0 || opt.Hour > 23 {
		opt.Hour = 3
	}
	if !opt.MinuteSet || opt.Minute < 0 || opt.Minute > 59 {
		opt.Minute = 0
	}
	if opt.SpreadMinutes <= 0 {
		opt.SpreadMinutes = 60 // 默认摊开一小时
	}
	if opt.SpreadMinutes > 24*60 {
		opt.SpreadMinutes = 24 * 60
	}
	return &Scheduler{
		mgr:      mgr,
		interval: time.Duration(opt.IntervalHours) * time.Hour,
		jitter:   time.Duration(opt.SpreadMinutes) * time.Minute,
		log:      log,
		hour:     opt.Hour,
		minute:   opt.Minute,
	}
}

// nextRun 计算距下一个刷新时刻的等待时间。
//
// 按「每天 hour:minute（北京时间）」对齐，而不是「启动后 +24h」：
// apid 重启很频繁（每次升级、每次改配置重建都可能重启），
// 用启动时刻做基准会让刷新时间点漂移到任意时刻 —— 管理员明明设了
// 凌晨 3 点，实际可能中午才跑。对齐到固定整点才符合「可配置」的语义。
func (s *Scheduler) nextRun(now time.Time) time.Time {
	loc := now.Location()
	next := time.Date(now.Year(), now.Month(), now.Day(), s.hour, s.minute, 0, 0, loc)
	for !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	return next
}

// Run 启动调度循环直到 ctx 取消。
func (s *Scheduler) Run(ctx context.Context) {
	// 启动时不立即刷新：apid 重启频率远高于订阅变化频率，
	// 每次重启都全量拉一遍会把公共规则源当成压测目标。
	s.log.Info("订阅调度器已启动",
		"周期", s.interval.String(),
		"每日时刻", fmt.Sprintf("%02d:%02d", s.hour, s.minute),
		"摊开窗口", s.jitter.String())

	for {
		now := time.Now()
		next := s.nextRun(now)
		wait := next.Sub(now)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		s.log.Info("开始订阅定时刷新", "摊开窗口", s.jitter.String())
		s.runSpread(ctx)
	}
}

// runSpread 把这一轮的所有订阅摊到 jitter 窗口内陆续刷新。
//
// 按绝对时刻派发，限制作业数。尚未到期的任务只保留 ID，无需各占一个
// goroutine、定时器和完整订阅对象。
func (s *Scheduler) runSpread(ctx context.Context) {
	groups, total := s.mgr.refreshGroups(ctx)
	if total == 0 {
		return
	}

	window := s.jitter
	if window <= 0 {
		window = time.Minute
	}
	step := max(time.Second, window/time.Duration(total))
	next := time.Now()
	workers := make(chan struct{}, cap(s.mgr.sem))
	var (
		wg                        sync.WaitGroup
		mu                        sync.Mutex
		refreshed, failed, shared int
	)

scheduling:
	for _, ids := range groups {
		sess := newRefreshSession()
		remaining := len(ids)
		for _, sid := range ids {
			if delay := time.Until(next); delay > 0 {
				t := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					t.Stop()
					break scheduling
				case <-t.C:
				}
			}
			next = next.Add(step)
			select {
			case <-ctx.Done():
				break scheduling
			case workers <- struct{}{}:
			}
			wg.Go(func() {
				defer func() { <-workers }()
				rctx, cancel := context.WithTimeout(ctx, refreshBudget)
				defer cancel()
				res, err := s.mgr.refreshByID(rctx, sid, sess)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					failed++
				} else if res != nil {
					refreshed++
				}
				remaining--
				if remaining == 0 {
					shared += sess.fetch.savedFetches
				}
			})
		}
	}
	wg.Wait()

	s.log.Info("订阅定时刷新完成",
		"refreshed", refreshed, "failed", failed,
		"摊开窗口", window.String(),
		"省掉的重复拉取", shared)
}

// pick 返回第一个非空值。
func pick(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// SetProxy 更新订阅拉取的出口代理，立即对所有后续拉取生效。
func (m *Manager) SetProxy(raw string) error {
	if m.fetcher == nil {
		return nil
	}
	return m.fetcher.SetProxy(raw)
}

// SetDefaultTimeout 更新订阅拉取的默认超时。
//
// 面板上改了 sub_fetch_timeout_sec 之后由调用方重新调一次即可生效，
// 不需要重启 apid。订阅自己配了 timeout_sec 时仍然优先用自己的。
func (m *Manager) SetDefaultTimeout(d time.Duration) {
	if m.fetcher == nil || d <= 0 {
		return
	}
	m.fetcher.SetTimeout(d)
	m.log.Info("订阅默认拉取超时已更新", "timeout", d.String())
}
