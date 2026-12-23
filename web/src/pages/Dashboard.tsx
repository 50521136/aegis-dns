import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from 'react-router-dom'
import { motion } from 'framer-motion'
import {
  Area,
  AreaChart,
  CartesianGrid,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from 'recharts'
import {
  Eraser,
  Activity,
  Ban,
  BookOpen,
  Database,
  Globe2,
  RefreshCw,
  ShieldCheck,
  TrendingUp,
  Users,
  Crown,
  CheckCircle2,
  CalendarCheck,
  ChartNoAxesCombined,
  ArrowRight,
  ChevronDown,
  ChevronUp,
  Server,
} from 'lucide-react'
import { flushCache, flushMyCache, getSummary, getTimeseries, getTop, type StatsRange } from '@/api/stats'
import { getAdminUserTraffic } from '@/api/adminStats'
import type { Scope, UpstreamHit } from '@/api/types'
import { getCheckin } from '@/api/member'
import { useAuth } from '@/hooks/useAuth'
import { useToast } from '@/components/ui/toast'
import { errorMessage } from '@/api/client'
import { StatCard } from '@/components/StatCard'
import { ConfirmDialog } from '@/components/ConfirmDialog'
import { PageHeader } from '@/components/PageHeader'
import { AndroidAppEntry } from '@/components/AndroidAppEntry'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Badge } from '@/components/ui/badge'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { ErrorState } from '@/components/ErrorState'
import { EmptyState } from '@/components/EmptyState'
import { formatCompact, formatNumber, formatPercent, shortUpstream } from '@/lib/format'

function formatTs(ts: string | number): string {
  const d = typeof ts === 'number' ? new Date(ts * 1000) : new Date(ts)
  if (Number.isNaN(d.getTime())) return String(ts)
  return `${d.getMonth() + 1}/${d.getDate()} ${String(d.getHours()).padStart(2, '0')}:00`
}

const RANGES: { value: StatsRange; label: string }[] = [
  { value: '1h', label: '1 小时' },
  { value: 'today', label: '今日' },
  { value: '24h', label: '24 小时' },
  { value: '7d', label: '7 天' },
  { value: '30d', label: '30 天' },
]

/** 排行榜默认渲染的行数。超出的部分靠「显示全部」展开 ——
 *  默认全铺开会在手机上拖出很长一页，把下面的内容全挤到屏幕外。 */
const TRAFFIC_PREVIEW = 20


export default function Dashboard({ scope = 'user' }: { scope?: Scope }) {
  const { user, dnsConfig } = useAuth()
  const isAdmin = scope === 'global'
  // 默认「今日」：每日请求量额度按北京自然日计，看今日才是能对上额度的数字
  const toast = useToast()
  const qc = useQueryClient()
  const [range, setRange] = useState<StatsRange>('today')
  // 流量排行用自己的时间范围：它和上面的总览是不同的看法
  // （总览看「今天的量」，排行常看「这周谁用得最多」），
  // 共用一个下拉会互相干扰。
  const [trafficRange, setTrafficRange] = useState<StatsRange>('today')
  // 排行榜默认只渲染前 20 行（长榜单在手机上要滚很久），
  // 「显示全部」展开到接口返回的全部租户。数据层已经取满 200 条，
  // 截断只发生在渲染这一步，不会悄悄丢数据。
  const [trafficExpanded, setTrafficExpanded] = useState(false)
  // 清缓存是全站级破坏操作（所有租户命中率归零、一起回源），必须二次确认。
  const [flushOpen, setFlushOpen] = useState(false)

  // 清除缓存：管理员清全站，普通用户只清自己那份
  const flush = useMutation({
    mutationFn: () => (isAdmin ? flushCache() : flushMyCache()),
    onSuccess: (res) => {
      toast.success('清除指令已下发', res.message)
      qc.invalidateQueries({ queryKey: ['stats'] })
    },
    onError: (err) => toast.error('清除失败', errorMessage(err)),
  })

  // 区间同时决定三个查询：改一次区间要一起变，否则卡片和图对不上。
  const summary = useQuery({
    queryKey: ['stats', 'summary', scope, range],
    queryFn: () => getSummary(range, scope),
  })

  const timeseries = useQuery({
    queryKey: ['stats', 'timeseries', scope, range],
    queryFn: () => getTimeseries(range, undefined, scope),
  })

  const top = useQuery({
    queryKey: ['stats', 'top', scope, range],
    queryFn: () => getTop(range, 8, 'blocked', scope),
  })

  // 流量排行只对管理员有意义（租户侧只有一个用户）
  const traffic = useQuery({
    queryKey: ['stats', 'traffic', trafficRange],
    // 直接把范围透传下去：后端 timeRange() 认识 today/1h/24h/7d/30d，
    // 之前这里把 today 硬映射成 24h，选了今日其实拿的是滚动 24 小时。
    queryFn: () => getAdminUserTraffic(trafficRange),
    enabled: isAdmin,
  })

  const refreshing =
    summary.isFetching || timeseries.isFetching || top.isFetching || traffic.isFetching
  const refreshAll = () => {
    void summary.refetch()
    void timeseries.refetch()
    void top.refetch()
    if (isAdmin) void traffic.refetch()
    else void qc.refetchQueries({ queryKey: ['android-app-preview', user?.id], type: 'active' })
  }

  const s = summary.data
  // 上游使用情况：只有管理员视角后端才会返回这个字段。
  const upstreams: UpstreamHit[] = s?.upstreams ?? []
  const chartData = (timeseries.data?.points ?? []).map((p) => ({
    ...p,
    label: formatTs(p.ts),
  }))

  return (
    <div className="space-y-6">
      {isAdmin ? (
      <PageHeader
        title="全站总览"
        description="所有租户的查询与拦截情况"
        icon={<Activity className="size-5" />}
        actions={
          <div className="flex flex-wrap items-center gap-2">
            <Select value={range} onValueChange={(v) => setRange(v as StatsRange)}>
              <SelectTrigger className="h-9 w-28 text-xs">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {RANGES.map((r) => (
                  <SelectItem key={r.value} value={r.value}>
                    {r.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Button variant="outline" size="sm" onClick={refreshAll} disabled={refreshing}>
              <RefreshCw className={refreshing ? 'animate-spin' : undefined} />
              刷新
            </Button>
            <Button variant="outline" size="sm" asChild>
              <Link to="/app/setup">
                <BookOpen />
                接入配置
              </Link>
            </Button>
          </div>
        }
      />
      ) : (
        <UserGreeting
          username={user?.username ?? ''}
          actions={
            <div className="flex flex-wrap items-center gap-2">
              <Select value={range} onValueChange={(v) => setRange(v as StatsRange)}>
                <SelectTrigger className="h-9 w-28 text-xs">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {RANGES.map((r) => (
                    <SelectItem key={r.value} value={r.value}>
                      {r.label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
              <Button variant="outline" size="sm" onClick={refreshAll} disabled={refreshing}>
                <RefreshCw className={refreshing ? 'animate-spin' : undefined} />
                刷新
              </Button>
              <Button variant="outline" size="sm" asChild>
                <Link to="/app/setup">
                  <BookOpen />
                  接入配置
                </Link>
              </Button>
              <Button variant="outline" size="sm" asChild>
                <Link to="/app/upstream-monitor">
                  <ChartNoAxesCombined />
                  上游延迟
                </Link>
              </Button>
            </div>
          }
        />
      )}



      {/* 统计卡：1 -> 2 -> 4 列 */}
      {summary.isError ? (
        <ErrorState
          title="无法加载统计"
          message={errorMessage(summary.error)}
          onRetry={() => summary.refetch()}
        />
      ) : (
        <div className="grid grid-cols-2 gap-3 sm:gap-4 xl:grid-cols-4">
          {summary.isLoading
            ? Array.from({ length: 4 }).map((_, i) => <Skeleton key={i} className="h-[132px] rounded-2xl" />)
            : (
              <>
                <StatCard
                  label="总查询量"
                  value={s?.total ?? 0}
                  icon={<Globe2 className="size-4" />}
                  tone="primary"
                />
                <StatCard
                  label="已拦截"
                  value={s?.blocked ?? 0}
                  icon={<Ban className="size-4" />}
                  tone="danger"
                  delta={s?.block_rate}
                  deltaLabel="拦截率"
                />
                <StatCard
                  label="缓存命中"
                  value={s?.cached ?? 0}
                  icon={<Database className="size-4" />}
                  tone="success"
                  delta={s?.cache_hit_rate}
                  deltaLabel="命中率"
                  action={
                    <Button
                      variant="ghost"
                      size="sm"
                      className="h-10 min-w-[7.5rem] px-3 text-xs text-muted-foreground hover:text-danger"
                      loading={flush.isPending}
                      onClick={() => setFlushOpen(true)}
                      title={isAdmin ? '清空全站解析缓存' : '清空你自己的解析缓存'}
                    >
                      <Eraser className="size-3.5" />
                      {isAdmin ? '清除全站缓存' : '清除我的缓存'}
                    </Button>
                  }
                />
                <StatCard
                  label="平均延迟"
                  value={s?.avg_latency_ms ?? 0}
                  suffix="ms"
                  icon={<TrendingUp className="size-4" />}
                  tone="warning"
                />
              </>
            )}
        </div>
      )}

      <div className="grid grid-cols-1 gap-6 lg:grid-cols-3">
        {/* 时间序列 */}
        <Card className="lg:col-span-2">
          <CardHeader className="flex-row items-center justify-between">
            <CardTitle>查询趋势（{RANGES.find((r) => r.value === range)?.label}）</CardTitle>
            <div className="flex items-center gap-3 text-xs text-muted-foreground">
              <span className="flex items-center gap-1.5">
                <span className="size-2.5 rounded-full bg-primary" /> 总量
              </span>
              <span className="flex items-center gap-1.5">
                <span className="size-2.5 rounded-full bg-danger" /> 拦截
              </span>
            </div>
          </CardHeader>
          <CardContent>
            {timeseries.isLoading ? (
              <Skeleton className="h-64 w-full rounded-xl" />
            ) : timeseries.isError ? (
              <ErrorState
                message={errorMessage(timeseries.error)}
                onRetry={() => timeseries.refetch()}
              />
            ) : chartData.length === 0 ? (
              <EmptyState
                icon={<Activity className="size-6" />}
                title="暂无统计数据"
                description="接入 DNS 并产生查询后，这里会显示趋势图。"
              />
            ) : (
              <div className="h-64 w-full">
                <ResponsiveContainer width="100%" height="100%">
                  <AreaChart data={chartData} margin={{ top: 8, right: 8, left: -12, bottom: 0 }}>
                    <defs>
                      <linearGradient id="gTotal" x1="0" y1="0" x2="0" y2="1">
                        <stop offset="0%" stopColor="rgb(var(--primary))" stopOpacity={0.35} />
                        <stop offset="100%" stopColor="rgb(var(--primary))" stopOpacity={0} />
                      </linearGradient>
                      <linearGradient id="gBlocked" x1="0" y1="0" x2="0" y2="1">
                        <stop offset="0%" stopColor="rgb(var(--danger))" stopOpacity={0.3} />
                        <stop offset="100%" stopColor="rgb(var(--danger))" stopOpacity={0} />
                      </linearGradient>
                    </defs>
                    <CartesianGrid strokeDasharray="3 3" stroke="rgb(var(--border))" vertical={false} />
                    <XAxis
                      dataKey="label"
                      tick={{ fontSize: 11, fill: 'rgb(var(--muted-foreground))' }}
                      tickLine={false}
                      axisLine={false}
                      minTickGap={28}
                    />
                    <YAxis
                      tick={{ fontSize: 11, fill: 'rgb(var(--muted-foreground))' }}
                      tickLine={false}
                      axisLine={false}
                      tickFormatter={(v) => formatCompact(Number(v))}
                    />
                    <Tooltip
                      contentStyle={{
                        background: 'rgb(var(--card))',
                        border: '1px solid rgb(var(--border))',
                        borderRadius: 12,
                        fontSize: 12,
                        color: 'rgb(var(--foreground))',
                      }}
                      formatter={(value: number, name: string) => [formatNumber(value), name === 'total' ? '总量' : '拦截']}
                    />
                    <Area
                      type="monotone"
                      dataKey="total"
                      stroke="rgb(var(--primary))"
                      strokeWidth={2}
                      fill="url(#gTotal)"
                    />
                    <Area
                      type="monotone"
                      dataKey="blocked"
                      stroke="rgb(var(--danger))"
                      strokeWidth={2}
                      fill="url(#gBlocked)"
                    />
                  </AreaChart>
                </ResponsiveContainer>
              </div>
            )}
          </CardContent>
        </Card>

        {/* TOP 拦截域名 */}
        <Card className="lg:max-h-[420px] flex flex-col">
          <CardHeader className="shrink-0">
            <CardTitle>拦截最多的域名</CardTitle>
          </CardHeader>
          <CardContent className="min-h-0 flex-1 space-y-1 overflow-y-auto">
            {top.isLoading ? (
              Array.from({ length: 6 }).map((_, i) => <Skeleton key={i} className="h-9 w-full rounded-lg" />)
            ) : top.isError ? (
              <ErrorState message={errorMessage(top.error)} onRetry={() => top.refetch()} />
            ) : (top.data?.items?.length ?? 0) === 0 ? (
              <EmptyState icon={<ShieldCheck className="size-6" />} title="暂无拦截记录" className="py-8" />
            ) : (
              top.data!.items.map((d, i) => (
                <motion.div
                  key={d.domain}
                  initial={{ opacity: 0, x: -6 }}
                  animate={{ opacity: 1, x: 0 }}
                  transition={{ delay: i * 0.03, duration: 0.2 }}
                  className="flex items-center gap-3 rounded-lg px-2 py-2 transition-colors hover:bg-muted/50"
                >
                  <span className="flex size-6 shrink-0 items-center justify-center rounded-md bg-muted text-xs font-semibold tabular-nums text-muted-foreground">
                    {i + 1}
                  </span>
                  <span className="min-w-0 flex-1 truncate font-mono text-[13px]" title={d.domain}>
                    {d.domain}
                  </span>
                  {/* 这张卡按「拦截次数」排序（type=blocked），数字也必须显示
                      拦截次数。之前显示的是 hits（总查询量），于是会出现
                      「单个域名的拦截数比全站总拦截量还大」的假象 ——
                      用户一眼就看出数字不对。 */}
                  <Badge variant="danger" className="tabular-nums">
                    {formatCompact(d.blocked ?? 0)}
                  </Badge>
                </motion.div>
              ))
            )}
          </CardContent>
        </Card>

      </div>

      {/* 上游 + 流量排行：同一行并排，两卡等高、内容溢出时各自内部滚动。
          为什么不用「撑开页面」而是内部滚动：这两个榜都可能几十行，
          撑开会把下面的快捷入口顶到很远处，而它们本质上只是「扫一眼」的
          信息 —— 固定高度 + 滚动既保证一行放得下，又不丢数据。 */}
      {isAdmin && (
        <div className="grid grid-cols-1 gap-6 lg:grid-cols-2">
        {/* 上游服务器 */}
        <Card className="lg:max-h-[420px] flex flex-col">
          <CardHeader className="shrink-0">
            <CardTitle>上游服务器</CardTitle>
            <p className="mt-1 text-xs text-muted-foreground">
              按请求次数排序，响应时间只算真实回源的查询
            </p>
          </CardHeader>
          <CardContent className="min-h-0 flex-1 space-y-1 overflow-y-auto">
            {upstreams.length === 0 ? (
              <EmptyState
                icon={<Server className="size-6" />}
                title="暂无上游记录"
                className="py-8"
              />
            ) : (
              upstreams.map((u, i) => (
                <div key={u.upstream} className="rounded-lg px-2 py-2 transition-colors hover:bg-muted/50">
                  <div className="flex items-center gap-3">
                    <span className="flex size-6 shrink-0 items-center justify-center rounded-md bg-muted text-xs font-semibold tabular-nums text-muted-foreground">
                      {i + 1}
                    </span>
                    <span className="min-w-0 flex-1 truncate font-mono text-[13px]" title={u.upstream}>
                      {shortUpstream(u.upstream)}
                    </span>
                    <span className="shrink-0 text-right font-mono text-xs tabular-nums">
                      {formatCompact(u.hits)}
                    </span>
                    <Badge
                      variant={
                        u.avg_latency_ms < 30 ? 'success' : u.avg_latency_ms < 60 ? 'secondary' : 'warning'
                      }
                      className="w-16 shrink-0 justify-center tabular-nums"
                    >
                      {u.avg_latency_ms.toFixed(0)}ms
                    </Badge>
                  </div>
                  <div className="mt-1.5 flex items-center gap-2 pl-9">
                    <div className="h-1 flex-1 overflow-hidden rounded-full bg-muted">
                      <div
                        className="h-full rounded-full bg-primary/60"
                        style={{ width: `${Math.max(u.share * 100, 1)}%` }}
                      />
                    </div>
                    <span className="w-10 shrink-0 text-right text-[10px] tabular-nums text-muted-foreground">
                      {(u.share * 100).toFixed(0)}%
                    </span>
                  </div>
                </div>
              ))
            )}
          </CardContent>
        </Card>

        {/* 流量排行 */}
        <Card className="lg:max-h-[420px] flex flex-col">
          <CardHeader className="flex-row items-center justify-between shrink-0">
            <div>
              <CardTitle>流量排行</CardTitle>
              <p className="mt-1 text-xs text-muted-foreground">按租户统计请求量与拦截率</p>
            </div>
            <div className="flex items-center gap-2">
              <Select
                value={trafficRange}
                onValueChange={(v) => setTrafficRange(v as StatsRange)}
              >
                <SelectTrigger className="h-8 w-24 text-xs" aria-label="排行时间范围">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {RANGES.map((r) => (
                    <SelectItem key={r.value} value={r.value}>
                      {r.label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
              <Badge variant="secondary" className="tabular-nums">
                {traffic.data?.active_users ?? 0} 个活跃租户
              </Badge>
            </div>
          </CardHeader>
          <CardContent className="min-h-0 flex-1 overflow-y-auto">
            {traffic.isLoading ? (
              <div className="space-y-2">
                {Array.from({ length: 5 }).map((_, i) => (
                  <Skeleton key={i} className="h-10 rounded-lg" />
                ))}
              </div>
            ) : traffic.isError ? (
              <ErrorState message={errorMessage(traffic.error)} onRetry={() => traffic.refetch()} />
            ) : (traffic.data?.items?.length ?? 0) === 0 ? (
              <EmptyState icon={<Users className="size-6" />} title="暂无租户流量" className="py-8" />
            ) : (
              <div className="space-y-1">
                {(trafficExpanded
                  ? traffic.data!.items
                  : traffic.data!.items.slice(0, TRAFFIC_PREVIEW)
                ).map((row, i) => (
                  <div
                    key={row.user_id}
                    className="flex items-center gap-3 rounded-lg px-2 py-2 transition-colors hover:bg-muted/50"
                  >
                    <span className="flex size-6 shrink-0 items-center justify-center rounded-md bg-muted text-xs font-semibold tabular-nums text-muted-foreground">
                      {i + 1}
                    </span>
                    <span
                      className={
                        row.anonymous
                          ? 'min-w-0 flex-1 truncate text-sm font-medium text-muted-foreground'
                          : 'min-w-0 flex-1 truncate text-sm font-medium'
                      }
                    >
                      {row.username}
                      {row.anonymous && (
                        <span className="ml-1.5 rounded bg-muted px-1 py-0.5 text-[10px] font-normal text-muted-foreground">
                          非用户
                        </span>
                      )}
                    </span>
                    <span className="w-24 text-right font-mono text-xs tabular-nums">
                      {formatNumber(row.total)}
                    </span>
                    <Badge variant="danger" className="w-16 justify-center tabular-nums">
                      {formatPercent(row.block_rate)}
                    </Badge>
                  </div>
                ))}
                {traffic.data!.items.length > TRAFFIC_PREVIEW && (
                  <button
                    type="button"
                    onClick={() => setTrafficExpanded((v) => !v)}
                    className="mt-1 flex min-h-9 w-full items-center justify-center gap-1.5 rounded-lg py-2 text-xs text-muted-foreground transition-colors hover:bg-muted/60 hover:text-foreground focus:outline-none focus-visible:ring-2 focus-visible:ring-primary/30"
                  >
                    {trafficExpanded ? (
                      <>
                        收起
                        <ChevronUp className="size-3.5" />
                      </>
                    ) : (
                      <>
                        显示全部 {traffic.data!.items.length} 个租户
                        <ChevronDown className="size-3.5" />
                      </>
                    )}
                  </button>
                )}
              </div>
            )}
          </CardContent>
        </Card>
        </div>
      )}

      {/* 快捷入口：租户侧才有意义 */}
      <div className={isAdmin ? 'hidden' : 'grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3'}>
        <QuickLink
          to="/app/setup"
          icon={<BookOpen className="size-5" />}
          title="我的 DNS"
          desc={dnsConfig ? dnsConfig.doh_url : '查看专属接入地址与二维码'}
        />
        <QuickLink
          to="/app/rules"
          icon={<ShieldCheck className="size-5" />}
          title="规则管理"
          desc="添加拦截 / 放行 / 改写规则"
        />
        <QuickLink
          to="/app/subscriptions"
          icon={<RefreshCw className="size-5" />}
          title="订阅列表"
          desc="管理外部规则列表与自动更新"
        />
      </div>

      {/* 清除缓存前二次确认：管理员是全站级操作，会打断所有租户的命中缓存。 */}
      <ConfirmDialog
        open={flushOpen}
        onOpenChange={setFlushOpen}
        title={isAdmin ? '清除全站解析缓存？' : '清除我的解析缓存？'}
        description={
          isAdmin
            ? '所有租户的 DNS 缓存会被清空，之后的查询会重新回源，短时间内延迟上升、命中率归零。规则与配置不受影响。'
            : '你自己的 DNS 缓存会被清空，之后的查询会重新回源。其他租户不受影响。'
        }
        destructive
        confirmText="确认清除"
        loading={flush.isPending}
        onConfirm={() => {
          flush.mutate(undefined, { onSettled: () => setFlushOpen(false) })
        }}
      />
    </div>
  )
}

function QuickLink({
  to,
  icon,
  title,
  desc,
}: {
  to: string
  icon: React.ReactNode
  title: string
  desc: string
}) {
  return (
    <Link
      to={to}
      className="group flex items-start gap-3 rounded-2xl border border-border/50 bg-card p-5 shadow-sm transition-all duration-200 hover:-translate-y-0.5 hover:shadow-md"
    >
      <div className="flex size-10 shrink-0 items-center justify-center rounded-xl bg-primary/10 text-primary">
        {icon}
      </div>
      <div className="min-w-0">
        <p className="text-sm font-semibold">{title}</p>
        <p className="mt-0.5 truncate text-xs text-muted-foreground" title={desc}>
          {desc}
        </p>
      </div>
    </Link>
  )
}

/**
 * UserGreeting 是普通用户总览页的头部。
 *
 * 取代原来的 PageHeader：标题行右侧把「用户名 / 会员状态 / 剩余天数 / 签到状态」
 * 一次给全，用户不用再点进「我的账户」才知道自己还剩几天、今天签没签。
 *
 * 高度刻意与 PageHeader 一致（标题 + 一行副文本），不额外撑高首屏 ——
 * 总览最该先看到的是四个统计数字，不是身份信息。
 */
function UserGreeting({
  username,
  actions,
}: {
  username: string
  actions?: React.ReactNode
}) {
  const checkin = useQuery({
    queryKey: ['checkin'],
    queryFn: getCheckin,
    // 签到状态一天只变一次，没必要频繁拉
    staleTime: 60_000,
  })

  // 用后端算好的 is_member，不要拿 member_days > 0 判断：
  // 永久会员的剩余天数是 0（用 member_forever 表示），那样会被显示成普通用户。
  const isMember = checkin.data?.is_member ?? false
  const forever = checkin.data?.member_forever ?? false
  const days = checkin.data?.member_days ?? 0
  const tierName = checkin.data?.tier_name ?? '会员'
  const checkedToday = checkin.data?.checked_today ?? false
  const checkinOn = checkin.data?.enabled ?? false

  return (
    <div className="flex flex-col gap-4 sm:flex-row sm:items-center sm:justify-between">
      <div className="flex min-w-0 items-start gap-3 sm:flex-1">
        <div className="m-pill mt-0.5 hidden size-10 shrink-0 items-center justify-center rounded-xl text-primary min-[380px]:max-sm:flex min-[1100px]:flex">
          <Activity className="size-5" />
        </div>
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 items-center gap-2">
            <h1 className="flex min-w-0 items-center text-2xl font-semibold leading-tight tracking-tight md:max-lg:text-lg">
              <span className="shrink-0">你好，</span>
              <span title={username} className="min-w-0 truncate rounded-lg bg-primary/10 px-2 py-0.5 font-mono text-base text-primary md:max-lg:px-1">
                {username}
              </span>
            </h1>
            <AndroidAppEntry placement="overview" />
          </div>
          {/* 手机上一行只放得下「说明 + 两个标签」，放不下就折行。
              说明文字在小屏隐藏：页面标题已经是「总览」，重复一遍纯占高度。 */}
          <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-sm text-muted-foreground">
            <span className="hidden min-[1170px]:inline">这里是你的 DNS 服务总览</span>
            <span aria-hidden className="hidden text-border min-[1170px]:inline">·</span>
            {isMember ? (
              <span className="inline-flex items-center gap-1 rounded-full bg-warning/10 px-2 py-0.5 text-xs text-warning">
                <Crown className="size-3" />
                {tierName}
                <span className="hidden sm:inline"> · </span>
                <span className="sm:hidden"> </span>
                {forever ? '永久' : `剩 ${days} 天`}
              </span>
            ) : (
              <span className="inline-flex items-center gap-1 rounded-full bg-muted px-2 py-0.5 text-xs">
                普通用户
              </span>
            )}
            {checkinOn && (
              checkedToday ? (
                <span className="inline-flex items-center gap-1 rounded-full bg-success/10 px-2 py-0.5 text-xs text-success">
                  <CheckCircle2 className="size-3" />
                  今日已签到
                </span>
              ) : (
                <Link
                  to="/app/account"
                  className="inline-flex items-center gap-1 rounded-full border border-primary/40 px-2 py-0.5 text-xs text-primary transition-colors hover:bg-primary/10"
                >
                  <CalendarCheck className="size-3" />
                  去签到
                  <ArrowRight className="size-3" />
                </Link>
              )
            )}
          </div>
        </div>
      </div>
      {actions && <div className="flex flex-wrap items-center gap-2 sm:max-w-[max(12.5rem,calc(100%-18rem))] md:max-lg:[&_a]:px-2">{actions}</div>}
    </div>
  )
}
