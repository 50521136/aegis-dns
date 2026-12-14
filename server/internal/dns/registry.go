package dns

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/50521136/aegis-dns/server/internal/model"
	"github.com/50521136/aegis-dns/server/internal/resolver"
	"github.com/50521136/aegis-dns/server/internal/rules"
	"github.com/50521136/aegis-dns/server/internal/splitrule"
)

// Registry 保存全部用户的运行时配置，是 dnsd 的核心数据结构。
//
// 查询通过 Acquire 短暂加锁登记快照租约，之后只读不可变配置；
// 热更新时构建全新快照再发布，旧连接等旧快照的最后一个请求释放后回收。
// 这是文档 3.3 的设计，也是「配置生效延迟 < 2s 且零停机」的实现基础。
type Registry struct {
	// lifecycle protects O(1) snapshot lease accounting and publication only.
	// buildMu serializes expensive builds without blocking query acquisitions.
	lifecycle sync.Mutex
	buildMu   sync.Mutex
	closed    bool // protected by buildMu
	current   atomic.Pointer[registrySnapshot]
	pools     *resolver.Cache
	version   atomic.Int64
	reloads   atomic.Int64
	buildMS   atomic.Int64
	lastBuild atomic.Int64
}

// registrySnapshot 是一次构建产生的不可变配置快照。
type registrySnapshot struct {
	disk       *diskIndex
	version    int64
	byClientID map[string]*UserRuntime
	byUserID   map[string]*UserRuntime
	byIP       *cidrIndex
	fallback   *UserRuntime
	defaults   model.Defaults
	loadedAt   time.Time
	// DomesticSet 是国内域名白名单：命中走国内上游。
	DomesticSet *splitrule.Set
	// GfwSet 是被墙域名黑名单：白名单未命中时再查，命中走境外上游。
	GfwSet *splitrule.Set
	// users 是全部租户（含禁用的），供管理统计使用。
	users []*UserRuntime
	// leasePools 是构建时预计算的去重连接池集合；查询路径只改 active。
	leasePools []*resolver.Pool
	active     int // protected by Registry.lifecycle
	retired    bool
	leaseHeld  bool // 临时构建保护转为退休快照保护
}

// UserRuntime 是单个租户的运行时状态。
//
// Rules 与 Pool 用 atomic.Pointer 单独持有，使增量重载可以只替换某个用户的
// RuleSet，而其余用户继续复用旧对象（文档 7.5 增量重建）。
type UserRuntime struct {
	UserID   string
	ClientID string
	Enabled  bool
	// Rules 是该用户当前的规则集，热更新时整体替换。
	Rules atomic.Pointer[rules.RuleSet]
	// Upstreams 是该用户自定义的上游地址（空表示用全局默认）。
	Upstreams []string
	// Pool 是该用户实际使用的上游池（可能与其他用户共享）。
	Pool *resolver.Pool
	// PoolOverseas 是境外域名专用的上游池。为 nil 表示未配置分流，
	// 此时所有查询都走 Pool，行为与引入分流前完全一致。
	PoolOverseas *resolver.Pool
	// RuleStats 保存构建时的规则条数统计，供 UI 展示。
	RuleStats rules.Stats
	// DailyQueries 是该用户的每日请求量上限，0 表示不限。
	// 由 apid 按会员档位算好放进快照，dnsd 只当数字用。
	DailyQueries int64
	// MemberUntil 仅用于排障展示。
	MemberUntil int64
}

// overseasPoolFor 返回境外域名专用的上游池。
//
// 返回 nil 表示不分流，调用方应退回用默认池 —— 这样「没配境外上游」
// 与「引入分流功能之前」的行为完全一致，不会因为新代码改变现有部署。
//
// 用户自定义了上游时也返回 nil：用户显式指定了上游，就该只用他的，
// 不该被全局的境外上游悄悄接管（否则他会发现「我配的上游没生效」）。
func overseasPoolFor(r *Registry, snap *model.Snapshot, userUpstreams []string) *resolver.Pool {
	if len(userUpstreams) > 0 {
		return nil
	}
	d := snap.Defaults
	if len(d.UpstreamsOS) == 0 {
		return nil
	}
	// 境外池不挂 fallback：它的用途是「解析境外域名」，而 fallback 是
	// 「主上游全挂」时的兜底，两者语义不同。给境外池配 fallback 会让
	// 它悄悄回退到国内上游，等于分流失效却看不出来。
	p, err := r.pools.GetWithMode(d.UpstreamsOS, nil, d.UpstreamMode, d.BootstrapDNS)
	if err != nil {
		// nil 会关闭分流。保留空池让境外查询明确返回 SERVFAIL，
		// 国内查询仍可用，修正配置后随快照重建恢复。
		return &resolver.Pool{}
	}
	return p
}

// NewRegistry 创建一个空的 Registry。
func NewRegistry(pools *resolver.Cache) *Registry {
	r := &Registry{pools: pools}
	// 放一个空快照，保证 Load 永不为 nil（避免启动瞬间的 nil 判断散落各处）。
	r.current.Store(&registrySnapshot{
		byClientID: map[string]*UserRuntime{},
		byIP:       newCIDRIndex(),
		fallback:   &UserRuntime{UserID: "", ClientID: ""},
	})
	return r
}

// Load 返回当前快照（无锁），用于诊断和只读观察。
// 实际查询必须使用 Acquire，并在整个请求期间持有其 release。
func (r *Registry) Load() *registrySnapshot { return r.current.Load() }

// Acquire 返回当前快照及其上游池租约。调用方必须在整个查询生命周期
// 持有该快照，并恰好调用一次 release（release 可重复调用）。
//
// 该锁与 Build 的发布/回收区间互斥，避免获取到旧快照后、租约尚未登记前，
// Build 就 Sweep 并关闭旧连接。
func (r *Registry) Acquire() (*registrySnapshot, func()) {
	r.lifecycle.Lock()
	snap := r.current.Load()
	if snap != nil {
		snap.active++
	}
	r.lifecycle.Unlock()

	var once sync.Once
	return snap, func() {
		once.Do(func() {
			var retiredPools []*resolver.Pool
			r.lifecycle.Lock()
			if snap != nil {
				snap.active--
				if snap.retired && snap.active == 0 && snap.leaseHeld {
					snap.leaseHeld = false
					retiredPools = snap.leasePools
				}
			}
			r.lifecycle.Unlock()
			if retiredPools != nil {
				r.pools.ReleaseLease(retiredPools...)
			}
		})
	}
}

func snapshotPools(snap *registrySnapshot) []*resolver.Pool {
	if snap == nil {
		return nil
	}
	pools := make([]*resolver.Pool, 0, len(snap.users)*2+2)
	for _, user := range snap.users {
		pools = append(pools, user.Pool, user.PoolOverseas)
	}
	if snap.fallback != nil {
		pools = append(pools, snap.fallback.Pool, snap.fallback.PoolOverseas)
	}
	return pools
}

// Domain 返回**生效的**主域名（来自数据库设置），不是 config.yaml 里那个兜底值。
//
// 这两者经常不一致：config.yaml 的 domain 只在首次初始化、数据库还没有
// setting.domain 时才会被写进库。之后管理员在后台改域名，config.yaml 不会跟着变。
// 启动横幅如果直接打印 config.Domain，就会报出一个早就不用的域名，
// 排查时极易被误导（「明明配的是 A，日志说 B」）。
func (r *Registry) Domain() string {
	snap := r.current.Load()
	if snap == nil {
		return ""
	}
	return snap.defaults.Domain
}

// Version 返回当前快照版本号。
func (r *Registry) Version() int64 { return r.version.Load() }

// BuildInfo 返回构建耗时与重载次数，供 /admin/system 展示。
func (r *Registry) BuildInfo() (reloads int64, lastBuildMS int64, lastBuildAt int64) {
	return r.reloads.Load(), r.buildMS.Load(), r.lastBuild.Load()
}

// Fallback 返回默认策略的 UserRuntime（未识别请求使用）。
func (s *registrySnapshot) Fallback() *UserRuntime {
	if s == nil || s.fallback == nil {
		return &UserRuntime{}
	}
	return s.fallback
}

// Defaults 返回全局默认配置。
func (s *registrySnapshot) Defaults() model.Defaults {
	if s == nil {
		return model.Defaults{}
	}
	return s.defaults
}

// Users 返回全部租户运行时。
func (s *registrySnapshot) Users() []*UserRuntime {
	if s == nil {
		return nil
	}
	return s.users
}

// LookupClientID 按 client_id 查租户（DoT SNI / DoH Host / 路径式）。
func (s *registrySnapshot) LookupClientID(cid string) *UserRuntime {
	if s == nil || cid == "" {
		return nil
	}
	// client_id 只含小写字母数字，DNS 标签不区分大小写，这里统一转小写。
	return s.byClientID[strings.ToLower(cid)]
}

// LookupHost 按完整主机名（如 k7m2p9xq4a.dns.example.com）识别租户。
//
// 只取第一段作为 client_id：因为主域名固定，多段前缀不会出现在本系统里。
func (s *registrySnapshot) LookupHost(host string) *UserRuntime {
	if s == nil || host == "" {
		return nil
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	// 去掉可能的端口（Host 头可能带 :443）。
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	// IPv6 字面量形式 [::1] 已在上面被截断，这里直接判定非域名。
	if strings.Contains(host, ":") {
		return nil
	}
	label, _, _ := strings.Cut(host, ".")
	if label == "" {
		return nil
	}
	return s.byClientID[label]
}

// LookupIP 按来源 IP 识别租户。
func (s *registrySnapshot) LookupIP(ip net.IP) *UserRuntime {
	if s == nil || s.byIP == nil {
		return nil
	}
	uid, _, ok := s.byIP.Lookup(ip)
	if !ok {
		return nil
	}
	return s.byUserID[uid]
}

// Build 根据快照构建（或增量更新）Registry。
//
// changedUsers 非空时，未列出的用户直接复用当前 Registry 里的 UserRuntime
// 对象与其 RuleSet 指针 —— 这是「增量重建」的全部意义：
// 一个用户改一条规则，不该让另外几百个用户的十万条规则重新建 Trie。
func (r *Registry) Build(snap *model.Snapshot) error { return r.build(snap, nil) }
func (r *Registry) build(snap *model.Snapshot, p *prepared) error {
	r.buildMu.Lock()
	defer r.buildMu.Unlock()
	if r.closed {
		return fmt.Errorf("Registry 已关闭")
	}

	start := time.Now()

	if snap.Schema > model.SnapshotSchema {
		return fmt.Errorf("快照 schema 版本 %d 高于本二进制支持的 %d，拒绝加载", snap.Schema, model.SnapshotSchema)
	}
	if p != nil && p.base != r.current.Load() {
		return fmt.Errorf("配置基线已变化，请重试")
	}
	if snap.Version <= r.version.Load() {
		return nil // 已经是最新，重复加载直接跳过
	}

	// Pin the current snapshot before resetting generation refs. Queries keep
	// acquiring it during the build; at publication this pin either transfers to
	// in-flight readers or is released immediately.
	prev := r.current.Load()
	r.pools.RetainLease(prev.leasePools...)
	buildLeaseHeld := true
	defer func() {
		if buildLeaseHeld {
			r.pools.ReleaseLease(prev.leasePools...)
		}
	}()

	// 让上游池引用计数归零，构建完成后 Sweep 掉无人引用的旧池。
	r.pools.BeginGeneration()
	generationCommitted := false
	defer func() {
		if !generationCommitted {
			r.pools.AbortGeneration()
		}
	}()

	changed := map[string]bool{}
	for _, u := range snap.ChangedUsers {
		changed[u] = true
	}
	// A skipped generation may contain changes for any other tenant.
	incremental := len(changed) > 0 && snap.Version == prev.version+1

	// 全局层只构建一次，所有租户共享同一份 —— 见 rules.GlobalLayer 的说明。
	// 这是「小服务器稳定运行」的关键：内存与租户数脱钩。
	// 必须放在用户循环之外，放进去就变成每个用户建一份，等于没改。
	var sharedGlobal *rules.GlobalLayer
	if p != nil {
		sharedGlobal = p.global
	} else {
		sharedGlobal = rules.BuildGlobal(&snap.Global)
	}

	// 分流集合每次重建都重新构建：规则文件每天更新，而快照重建本身
	// 是低频操作（只在配置变更时发生），没必要为它做增量。
	domesticSet := splitrule.NewSet(snap.Defaults.DomesticDomains, false)
	gfwSet := splitrule.NewSet(snap.Defaults.GfwDomains, false)

	newSnap := &registrySnapshot{
		version:     snap.Version,
		byClientID:  make(map[string]*UserRuntime, len(snap.Users)),
		byUserID:    make(map[string]*UserRuntime, len(snap.Users)),
		byIP:        newCIDRIndex(),
		defaults:    snap.Defaults,
		DomesticSet: domesticSet,
		GfwSet:      gfwSet,
		loadedAt:    time.Now(),
		users:       make([]*UserRuntime, 0, len(snap.Users)),
	}

	if p != nil {
		// Copy the index so the prepared candidate and its base can be collected.
		index := p.diskIndex
		newSnap.disk = &index
	}
	for i := range snap.Users {
		us := &snap.Users[i]
		cid := strings.ToLower(us.ClientID)

		// 增量路径：该用户没变且上一版存在，直接复用整个运行时对象
		// （包括已构建好的 RuleSet 指针）。
		canReuse := incremental && !changed[us.UserID]
		if p != nil {
			canReuse = p.reused[us.UserID]
		}
		if canReuse {
			if old := prev.LookupClientID(cid); old != nil && old.UserID == us.UserID {
				newSnap.byClientID[cid] = old
				newSnap.byUserID[us.UserID] = old
				newSnap.users = append(newSnap.users, old)
				// 保留旧运行时实际引用的连接，含备用链与境外池；
				// 新默认配置未必与旧策略相同，不能按新地址重新 Get。
				r.pools.Retain(old.Pool)
				r.pools.Retain(old.PoolOverseas)
				for _, c := range us.IPs {
					_ = newSnap.byIP.Add(c, us.UserID, cid)
				}
				continue
			}
		}

		var rs *rules.RuleSet
		if p != nil {
			rs = p.compiled[us.UserID]
			if rs == nil {
				return fmt.Errorf("缺少用户 %s 的规则", us.UserID)
			}
		} else {
			rs = compileRules(sharedGlobal, us)
		}

		ur := &UserRuntime{
			UserID:       us.UserID,
			ClientID:     cid,
			Enabled:      us.Enabled,
			Upstreams:    us.Upstreams,
			RuleStats:    rs.Stats,
			DailyQueries: us.DailyQueries,
			MemberUntil:  us.MemberUntil,
		}
		ur.Rules.Store(rs)

		addrs := upstreamsFor(us.Upstreams, snap.Defaults)
		// 用户自定义了上游就只用他的那份，不叠加全局备用池 ——
		// 否则「自定义上游」会被全局备用悄悄兜底，用户以为生效的其实没生效。
		var fb []string
		if len(us.Upstreams) == 0 {
			fb = snap.Defaults.FallbackUpstreams
		}
		pool, err := r.pools.GetWithMode(addrs, fb, snap.Defaults.UpstreamMode, snap.Defaults.BootstrapDNS)
		if err != nil {
			return fmt.Errorf("为用户 %s 创建上游池失败: %w", us.UserID, err)
		}
		ur.Pool = pool
		ur.PoolOverseas = overseasPoolFor(r, snap, us.Upstreams)

		newSnap.byClientID[cid] = ur
		newSnap.byUserID[us.UserID] = ur
		newSnap.users = append(newSnap.users, ur)
		for _, c := range us.IPs {
			if err := newSnap.byIP.Add(c, us.UserID, cid); err != nil {
				// 非法 CIDR 只跳过这一条，不让整个快照加载失败。
				continue
			}
		}
	}

	// 默认策略集：未识别请求使用。
	fallbackRules, err := buildFallbackRules(snap)
	if err != nil {
		fallbackRules, _ = rules.Build(rules.Layers{})
	}
	fallbackPool, err := r.pools.GetWithMode(
		snap.Defaults.Upstreams, snap.Defaults.FallbackUpstreams,
		snap.Defaults.UpstreamMode, snap.Defaults.BootstrapDNS)
	if err != nil {
		return fmt.Errorf("创建默认上游池失败: %w", err)
	}
	fallback := &UserRuntime{
		UserID:       "",
		ClientID:     "",
		Enabled:      true,
		Pool:         fallbackPool,
		PoolOverseas: overseasPoolFor(r, snap, nil),
		RuleStats:    fallbackRules.Stats,
	}
	fallback.Rules.Store(fallbackRules)
	newSnap.fallback = fallback
	newSnap.leasePools = r.pools.LeasePools(snapshotPools(newSnap)...)

	// Publish and retire under the same short lock used by Acquire. The old
	// snapshot's build pin now protects only the readers that already hold it.
	r.lifecycle.Lock()
	r.current.Store(newSnap)
	r.version.Store(snap.Version)
	prev.retired = true
	prev.leaseHeld = true
	releasePrev := prev.active == 0
	if releasePrev {
		prev.leaseHeld = false
	}
	r.lifecycle.Unlock()
	if releasePrev {
		r.pools.ReleaseLease(prev.leasePools...)
	}
	buildLeaseHeld = false

	// 回收不再被当前快照或在途请求租约引用的上游池。
	r.pools.Sweep()
	r.pools.CommitGeneration()
	generationCommitted = true

	r.reloads.Add(1)
	r.buildMS.Store(time.Since(start).Milliseconds())
	r.lastBuild.Store(time.Now().Unix())
	return nil
}

// Close stops publication and retires the current snapshot. Active queries
// retain their transports until release; the cache rejects subsequent builds.
func (r *Registry) Close() error {
	r.buildMu.Lock()
	defer r.buildMu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	prev := r.current.Load()
	r.pools.RetainLease(prev.leasePools...)
	r.lifecycle.Lock()
	prev.retired = true
	prev.leaseHeld = true
	releasePrev := prev.active == 0
	if releasePrev {
		prev.leaseHeld = false
	}
	r.current.Store(&registrySnapshot{
		byClientID: map[string]*UserRuntime{},
		byIP:       newCIDRIndex(),
		fallback:   &UserRuntime{},
	})
	r.lifecycle.Unlock()
	if releasePrev {
		r.pools.ReleaseLease(prev.leasePools...)
	}
	return r.pools.Close()
}

// upstreamsFor 决定某用户实际使用的上游地址列表。
func upstreamsFor(user []string, def model.Defaults) []string {
	if len(user) > 0 {
		return user
	}
	// 配了国内上游就用它当主力。没配则退回旧的 Upstreams 字段，
	// 保证已有部署升级后行为不变。
	if len(def.UpstreamsCN) > 0 {
		return def.UpstreamsCN
	}
	return def.Upstreams
}

// buildFallbackRules 按 fallback_policy 构建未识别请求使用的规则集。
//
//	passthrough   —— 空规则集，纯转发（默认）
//	refused       —— 空规则集，由 handler 直接返回 REFUSED
//	blocklist_only—— 合并所有租户的订阅黑名单，作为「全局黑名单」
func buildFallbackRules(snap *model.Snapshot) (*rules.RuleSet, error) {
	if snap.Defaults.FallbackPolicy != model.FallbackBlocklistOnly {
		return rules.Build(rules.Layers{})
	}
	// 兜底规则集 = 全局层 + 所有启用用户的个人订阅拦截项。
	//
	// 不做手动去重：条目合并后直接喂给 rules.Build，交给 suffixSet.finish()
	//（排序 + 就地去重）处理——实测这样更快。而且 finish() 是对规范化后的域名
	// 去重，比 raw 字符串更彻底（大小写、标点等差异会被合并掉）。
	//
	// 长度提前算准再 make：append 到占满容量后不再触发负增长，只一次 copy。
	// 测试里 56MB 的差距就是那条：不提前算的 append 增长多出了好几份数组。
	total := len(snap.Global.SubBlock)
	for _, u := range snap.Users {
		if !u.Enabled {
			continue
		}
		total += len(u.SubBlock)
	}
	block := make([]string, 0, total)
	for _, d := range snap.Global.SubBlock {
		block = append(block, d)
	}
	for _, u := range snap.Users {
		if !u.Enabled {
			continue
		}
		block = append(block, u.SubBlock...)
	}
	return rules.Build(rules.Layers{
		SubBlock: block,
		Global:   &model.GlobalSnap{SubAllow: snap.Global.SubAllow},
	})
}

// poolStats 汇总所有池的上游地址（系统状态展示用）。
func (r *Registry) poolStats() []string {
	seen := map[string]struct{}{}
	var out []string
	for _, u := range r.current.Load().Users() {
		for _, a := range u.Pool.Addrs() {
			if _, ok := seen[a]; ok {
				continue
			}
			seen[a] = struct{}{}
			out = append(out, a)
		}
	}
	return out
}

func compileRules(sharedGlobal *rules.GlobalLayer, us *model.UserSnap) *rules.RuleSet {
	// 关掉全局规则的用户拿 nil，其余用户共用同一份 sharedGlobal。
	var gl *rules.GlobalLayer
	if us.UseGlobalRules {
		gl = sharedGlobal
	}
	rs, err := rules.BuildWithGlobal(gl, rules.Layers{
		UserRules: us.Rules,
		SubAllow:  us.SubAllow,
		SubBlock:  us.SubBlock,
	})
	if err != nil {
		// 单用户构建失败不影响其他用户（文档 P4 优雅降级）。
		rs, _ = rules.BuildWithGlobal(gl, rules.Layers{})
	}

	return rs
}
