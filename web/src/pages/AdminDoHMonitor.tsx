import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ChartNoAxesCombined, RefreshCw } from 'lucide-react'
import { CartesianGrid, Line, LineChart, ResponsiveContainer, Tooltip, XAxis, YAxis } from 'recharts'
import { api, errorMessage } from '@/api/client'
import { PageHeader } from '@/components/PageHeader'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'

type Check = {
  id: string
  label: string
  scope: 'dns' | 'path'
  status: 'ok' | 'fail' | 'unknown'
  stage: string
  tcp_ms: number | null
  tls_ms: number | null
  doh_ms: number | null
  total_ms: number | null
}
type Sample = { time: string; checks: Check[] }
type Snapshot = { enabled: boolean; stale: boolean; latest: Sample | null; samples: Sample[] }
const periods = [1, 6, 24] as const
const fields = [['tcp_ms', 'TCP'], ['tls_ms', 'TLS'], ['doh_ms', 'DoH 首包'], ['total_ms', '总耗时']] as const
const stages: Record<string, string> = {
  endpoint_lookup: '端点域名查找失败', tcp_or_unknown: '连接未确认', tls: 'TLS 失败',
  http: 'HTTP 失败', media: '响应类型异常', dns_answer: 'DNS 应答失败', wire_shape: '应答结构异常',
  probe_runner: '本机探测不可用', probe_provider: '第三方探测无数据',
}
const colors = ['#16856a', '#3181c3', '#c46524', '#875cba', '#bf4863', '#298b97', '#788a27', '#9b6938']
const shortTime = new Intl.DateTimeFormat('zh-CN', { hour: '2-digit', minute: '2-digit', hour12: false, timeZone: 'Asia/Shanghai' })
const fullTime = new Intl.DateTimeFormat('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false, timeZone: 'Asia/Shanghai' })

function statusText(c: Check) {
  return c.status === 'ok' ? '通过' : stages[c.stage] ?? (c.status === 'unknown' ? '无数据' : '异常')
}

export default function AdminDoHMonitor() {
  const [hours, setHours] = useState<(typeof periods)[number]>(1)
  const query = useQuery({
    queryKey: ['admin', 'doh-monitor', hours],
    queryFn: async ({ signal }) => (await api.get<Snapshot>('/admin/doh-monitor', { params: { hours }, signal })).data,
    refetchInterval: 60_000,
    refetchOnWindowFocus: true,
    placeholderData: (previous) => previous,
  })
  const snapshot = query.data
  const latest = snapshot?.latest
  const history = snapshot?.samples ?? []
  const series = new Map<string, string>()
  for (const row of history) for (const check of row.checks) series.set(check.id, check.label)
  const chart = history.map((row) => ({
    timestamp: Date.parse(row.time),
    values: Object.fromEntries(row.checks.map((c) => [c.id, c.status === 'ok' ? c.total_ms : null])),
  }))
  const exceptions = history.flatMap((row) => row.checks.filter((c) => c.status !== 'ok').map((check) => ({ time: row.time, check })))
  const recent = exceptions.slice(-8).reverse()

  return (
    <div className="min-w-0 space-y-6">
      <PageHeader title="DoH 外网监控" icon={<ChartNoAxesCombined className="size-5" />} actions={(
        <Button variant="outline" size="icon" aria-label="刷新监控数据" title="刷新监控数据" loading={query.isFetching} onClick={() => void query.refetch()}>
          <RefreshCw />
        </Button>
      )} />
      {query.isPending && <p role="status" className="text-sm text-muted-foreground">正在读取监控数据…</p>}
      {query.isError && <p role="alert" className="rounded-lg border border-danger/30 px-4 py-3 text-sm text-danger">读取失败：{errorMessage(query.error)}{latest && '（下方保留上次成功读取的数据）'}</p>}
      {snapshot && !latest && <p role="status" className="rounded-lg border border-border px-4 py-3 text-sm text-muted-foreground">
        {snapshot.enabled ? '等待外网节点首次上报。' : '尚未配置外网监控上报。'}
      </p>}
      {latest && (
        <>
          <section aria-labelledby="doh-latest">
            <div className="mb-3 flex flex-wrap items-baseline justify-between gap-2">
              <h2 id="doh-latest" className="text-base font-semibold">最新探测</h2>
              <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                <time dateTime={latest.time}>{fullTime.format(Date.parse(latest.time))} 北京时间</time>
                {snapshot.stale && <Badge variant="warning">数据已过期</Badge>}
                {!snapshot.enabled && <Badge variant="warning">上报已关闭</Badge>}
              </div>
            </div>
            <div className="divide-y divide-border rounded-lg border border-border bg-card">
              {latest.checks.map((check) => (
                <div key={check.id} className="grid gap-3 px-4 py-3 lg:grid-cols-[minmax(0,1fr)_minmax(0,2fr)] lg:items-center">
                  <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1">
                    <div className="min-w-0 break-words">
                      <p className="text-sm font-medium">{check.label}</p>
                      <p className="text-xs text-muted-foreground">{check.scope === 'dns' ? '完整 DNS 校验' : '源站链路'}</p>
                    </div>
                    <Badge variant={check.status === 'ok' ? 'success' : check.status === 'fail' ? 'danger' : 'warning'}>{statusText(check)}</Badge>
                  </div>
                  <dl className="grid grid-cols-4 gap-x-2 gap-y-1 text-xs">
                    {fields.map(([field, label]) => <div key={field} className="min-w-0">
                      <dt className="text-muted-foreground">{label}</dt>
                      <dd className="break-words tabular-nums">{check[field] ?? '–'}{check[field] != null && <span className="text-muted-foreground"> ms</span>}</dd>
                    </div>)}
                  </dl>
                </div>
              ))}
            </div>
          </section>
          <section aria-labelledby="doh-trend">
            <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
              <h2 id="doh-trend" className="text-base font-semibold">总耗时趋势 <span className="text-xs font-normal text-muted-foreground">{history.length} 轮</span></h2>
              <div role="group" aria-label="趋势时间范围" className="flex gap-1 rounded-lg border border-border p-0.5">
                {periods.map((period) => <Button key={period} size="sm" variant={hours === period ? 'secondary' : 'ghost'} aria-pressed={hours === period} onClick={() => setHours(period)}>{period} 小时</Button>)}
              </div>
            </div>
            {query.isPlaceholderData ? <p role="status" className="h-64 px-4 py-3 text-sm text-muted-foreground">正在切换时间范围…</p> : chart.length > 0 && history.some((s) => s.checks.some((c) => c.status === 'ok')) ? (
              <div className="rounded-lg border border-border bg-card p-3">
                <div className="mb-3 flex flex-wrap gap-x-4 gap-y-1 px-2 text-xs">
                  {[...series].map(([id, label], i) => <span key={id} className="flex items-center gap-1.5"><span className="h-0.5 w-3" style={{ backgroundColor: colors[i] }} />{label}</span>)}
                </div>
                <div className="h-64 min-w-0" aria-label="各探测点成功采样的总耗时折线图">
                  <ResponsiveContainer width="100%" height="100%">
                    <LineChart data={chart} margin={{ top: 8, right: 12, left: -12, bottom: 0 }}>
                      <CartesianGrid vertical={false} stroke="hsl(var(--border))" />
                      <XAxis dataKey="timestamp" type="number" scale="time" domain={['dataMin', 'dataMax']} minTickGap={32} tickFormatter={(time) => shortTime.format(time)} tick={{ fontSize: 11 }} />
                      <YAxis tick={{ fontSize: 11 }} unit=" ms" />
                      <Tooltip labelFormatter={(time) => fullTime.format(Number(time))} formatter={(value) => `${value} ms`}
                        contentStyle={{ backgroundColor: 'hsl(var(--card))', borderColor: 'hsl(var(--border))', color: 'hsl(var(--foreground))' }} />
                      {[...series].map(([id, label], i) => <Line key={id} name={label} dataKey={(point: (typeof chart)[number]) => point.values[id] ?? null}
                        type="linear" stroke={colors[i]} strokeWidth={2} dot={chart.length < 90 ? { r: 2 } : false} isAnimationActive={false} connectNulls={false} />)}
                    </LineChart>
                  </ResponsiveContainer>
                </div>
              </div>
            ) : <p className="rounded-lg border border-border px-4 py-3 text-sm text-muted-foreground">该时段没有成功的探测样本。</p>}
          </section>
          <section aria-labelledby="doh-exceptions">
            <h2 id="doh-exceptions" className="mb-3 text-base font-semibold">异常与缺测 <span className="text-xs font-normal text-muted-foreground">{exceptions.length} 项</span></h2>
            {recent.length ? <ul className="divide-y divide-border rounded-lg border border-border bg-card">
              {recent.map(({ time, check }) => <li key={`${time}:${check.id}`} className="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2 text-sm">
                <time dateTime={time} className="text-xs tabular-nums text-muted-foreground">{fullTime.format(Date.parse(time))}</time>
                <span className="break-words">{check.label}</span>
                <Badge variant={check.status === 'fail' ? 'danger' : 'warning'}>{statusText(check)}</Badge>
              </li>)}
            </ul> : <p className="text-sm text-muted-foreground">该时段没有异常或缺测。</p>}
          </section>
        </>
      )}
    </div>
  )
}