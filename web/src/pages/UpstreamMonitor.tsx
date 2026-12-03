import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ChartNoAxesCombined, RefreshCw } from 'lucide-react'
import { CartesianGrid, Line, LineChart, ResponsiveContainer, Tooltip, XAxis, YAxis } from 'recharts'
import { api, errorMessage } from '@/api/client'
import { PageHeader } from '@/components/PageHeader'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'

type Metrics = {
  samples: number; transport_failures: number; dns_errors: number; skipped?: number
  mean_ms: number | null; p50_ms: number | null; p95_ms: number | null; p99_ms: number | null
}
type Point = Metrics & { time: number }
type Group = { configured?: number; monitored?: number; latest: number; summary: Metrics; points: Point[] }
type Stats = { domestic: Group; overseas: Group; now: number }

const ranges = [1, 6, 24] as const
const groups = { domestic: '国内上游', overseas: '国外上游' } as const
const series = [
  { key: 'mean_ms', title: '平均', color: '#2875ca' },
  { key: 'p50_ms', title: 'P50', color: '#178367' },
  { key: 'p95_ms', title: 'P95', color: '#b7621a' },
  { key: 'p99_ms', title: 'P99', color: '#cd4159' },
] as const
const axisTime = new Intl.DateTimeFormat('zh-CN', { hour: '2-digit', minute: '2-digit', hourCycle: 'h23', timeZone: 'Asia/Shanghai' })
const fullTime = new Intl.DateTimeFormat('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23', timeZone: 'Asia/Shanghai' })
const number = new Intl.NumberFormat('zh-CN')

function ms(value: number | null) {
  return value == null ? '–' : value > 0 && value < 0.1 ? '<0.1' : value.toFixed(1)
}

function counts(failed: number, samples: number) {
  return samples > 0 ? `${number.format(failed)} (${(failed * 100 / samples).toFixed(1)}%)` : '–'
}

function Trend({ title, lines, data }: { title: string; lines: readonly (typeof series)[number][]; data: Point[] }) {
  const byTime = new Map(data.map((p) => [p.time, p]))
  const successful = data.filter((p) => p.mean_ms != null).length
  return <section className="min-w-0 border-t border-border pt-4" aria-label={title}>
    <h3 className="mb-2 text-sm font-semibold">{title}</h3>
    <div className="flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground">
      {lines.map((line) => <span key={line.key} className="flex items-center gap-1.5">
        <span aria-hidden="true" className="h-0.5 w-4" style={{ backgroundColor: line.color }} />{line.title}
      </span>)}
    </div>
    <div className="mt-2 h-48 sm:h-56">
      {successful ? <ResponsiveContainer width="100%" height="100%">
        <LineChart data={data} margin={{ top: 8, right: 12, bottom: 0, left: 0 }}>
          <CartesianGrid vertical={false} stroke="hsl(var(--border))" />
          <XAxis dataKey="time" tickFormatter={(v) => axisTime.format(Number(v) * 1000)} minTickGap={30} tick={{ fontSize: 11 }} />
          <YAxis domain={[0, 'auto']} width={54} tick={{ fontSize: 11 }} unit=" ms" />
          <Tooltip filterNull={false} content={({ active, label }) => {
            const point = byTime.get(Number(label))
            if (!active || !point) return null
            return <div className="space-y-1 rounded-md border border-border bg-card p-2 text-xs text-foreground shadow-sm tabular-nums">
              <div className="font-medium">{fullTime.format(point.time * 1000)}</div>
              <div>样本 {number.format(point.samples)}</div>
              <div>传输失败 {counts(point.transport_failures, point.samples)}</div>
              <div>DNS 错误 {counts(point.dns_errors, point.samples)}</div>
              {!!point.skipped && <div>跳过 {number.format(point.skipped)}</div>}
              {lines.map((line) => <div key={line.key}>{line.title}：{ms(point[line.key])}{point[line.key] != null && ' ms'}</div>)}
            </div>
          }} />
          {lines.map((line) => <Line key={line.key} name={line.title} type="linear" dataKey={line.key}
            stroke={line.color} strokeWidth={2} dot={successful < 15 ? { r: 3 } : false}
            isAnimationActive={false} connectNulls={false} />)}
        </LineChart>
      </ResponsiveContainer> : <p className="grid h-full place-items-center text-sm text-muted-foreground">该时段没有成功样本</p>}
    </div>
  </section>
}

export default function UpstreamMonitor({ scope }: { scope: 'admin' | 'user' }) {
  const [group, setGroup] = useState<keyof typeof groups>('domestic')
  const [hours, setHours] = useState<(typeof ranges)[number]>(24)
  const query = useQuery({
    queryKey: [scope, 'upstream-monitor', hours],
    queryFn: async ({ signal }) => (await api.get<Stats>(scope === 'admin' ? '/admin/upstream-monitor' : '/stats/upstream-monitor', { params: { hours }, signal })).data,
    refetchInterval: 30_000,
    refetchOnWindowFocus: true,
  })
  const result = query.data?.[group]
  const start = result?.points.findIndex((point) => point.samples > 0) ?? -1
  const data = start < 0 ? [] : result!.points.slice(start)
  return <div className="min-w-0 space-y-5">
    <PageHeader title="上游延迟" description={scope === 'user' ? '服务端到上游 DNS 的探测延迟，不含设备到服务端的连接耗时' : undefined} icon={<ChartNoAxesCombined className="size-5" />} actions={
      <Button variant="outline" size="icon" className="size-11" aria-label="刷新监控数据" title="刷新监控数据" loading={query.isFetching} onClick={() => void query.refetch()}>
        <RefreshCw />
      </Button>
    } />
    <div className="flex flex-wrap justify-between gap-2">
      <div role="group" aria-label="上游分组" className="flex rounded-lg border border-border p-0.5">
        {(Object.keys(groups) as (keyof typeof groups)[]).map((key) => <Button key={key} size="sm" className="h-11" variant={group === key ? 'secondary' : 'ghost'} aria-pressed={group === key} onClick={() => setGroup(key)}>{groups[key]}</Button>)}
      </div>
      <div role="group" aria-label="趋势时间范围" className="flex rounded-lg border border-border p-0.5">
        {ranges.map((n) => <Button key={n} size="sm" className="h-11" variant={hours === n ? 'secondary' : 'ghost'} aria-pressed={hours === n} onClick={() => setHours(n)}>{n} 小时</Button>)}
      </div>
    </div>
    {query.isPending && <p role="status" className="text-sm text-muted-foreground">正在读取上游探测数据…</p>}
    {query.isError && <p role="alert" className="text-sm text-danger">读取失败：{errorMessage(query.error)}</p>}
    {result && <section aria-labelledby="upstream-group" className="space-y-4">
      <div className="space-y-2">
        <div className="flex flex-wrap items-baseline justify-between gap-1">
          <h2 id="upstream-group" className="text-base font-semibold">{groups[group]}</h2>
          <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
            {result.monitored != null && result.configured != null && <span>{result.monitored}{result.monitored < result.configured && ` / ${result.configured}`} 个上游</span>}
            {result.latest > 0 && <time dateTime={new Date(result.latest * 1000).toISOString()}>{fullTime.format(result.latest * 1000)} 北京时间</time>}
            {result.latest > 0 && query.data!.now - result.latest > 120 && <Badge variant="warning">采样已过期</Badge>}
          </div>
        </div>
        {result.configured === 0 && <p role="status" className="text-sm text-muted-foreground">未配置{groups[group]}</p>}
        {result.configured !== 0 && result.summary.samples === 0 && <p role="status" className="text-sm text-muted-foreground">该时段暂无探测数据</p>}
        <dl className="flex flex-wrap gap-x-5 gap-y-1 text-sm tabular-nums">
          <div className="flex gap-1.5"><dt className="text-muted-foreground">样本</dt><dd>{number.format(result.summary.samples)}</dd></div>
          <div className="flex gap-1.5"><dt className="text-muted-foreground">传输失败</dt><dd>{counts(result.summary.transport_failures, result.summary.samples)}</dd></div>
          <div className="flex gap-1.5"><dt className="text-muted-foreground">DNS 错误</dt><dd>{counts(result.summary.dns_errors, result.summary.samples)}</dd></div>
          {!!result.summary.skipped && <div className="flex gap-1.5"><dt className="text-muted-foreground">跳过</dt><dd>{number.format(result.summary.skipped)}</dd></div>}
        </dl>
      </div>
      <dl className="grid grid-cols-2 gap-2 sm:grid-cols-4">
        {series.map((line) => <div key={line.key} className="min-w-0 rounded-lg border border-border bg-card px-3 py-2.5">
          <dt className="text-xs text-muted-foreground">{line.title}</dt>
          <dd className="mt-0.5 break-words text-lg font-semibold tabular-nums">{ms(result.summary[line.key])}{result.summary[line.key] != null && <span className="ml-1 text-xs font-normal text-muted-foreground">ms</span>}</dd>
        </div>)}
      </dl>
      <Trend title="平均与 P50" lines={series.slice(0, 2)} data={data} />
      <Trend title="P95 与 P99" lines={series.slice(2)} data={data} />
    </section>}
  </div>
}