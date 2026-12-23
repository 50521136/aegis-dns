import { ForgeMark } from '@/components/ForgeMark'
import { Link } from 'react-router-dom'
import { motion } from 'framer-motion'
import {
  ArrowRight,
  BarChart3,
  Blocks,
  Globe2,
  Lock,
  RefreshCw,
  ShieldCheck,
  Zap,
} from 'lucide-react'
import { Button } from '@/components/ui/button'
import { useQuery } from '@tanstack/react-query'
import { useAuth } from '@/hooks/useAuth'
import { getPublicStats } from '@/api/stats'
import { formatNumber, formatPercent } from '@/lib/format'

const features = [
  {
    icon: Globe2,
    title: '三种接入协议',
    desc: 'DoH / DoT / 普通 UDP·TCP 53，一个专属子域名全部搞定，无需额外配置。',
  },
  {
    icon: ShieldCheck,
    title: '规则引擎',
    desc: '拦截、放行、A/AAAA/CNAME 改写，支持域名后缀匹配。',
  },
  {
    icon: RefreshCw,
    title: '订阅自动更新',
    desc: '支持 Adblock / Hosts / DNSMasq 等格式，定时拉取，失败自动保留旧规则。',
  },
  {
    icon: Lock,
    title: '加密与隔离',
    desc: '每个用户独立规则与缓存，多租户完全隔离，通配证书自动签发续期。',
  },
  {
    icon: BarChart3,
    title: '实时统计',
    desc: '查询总量、拦截率、缓存命中率、TOP 域名与逐条查询日志一目了然。',
  },
  {
    icon: Zap,
    title: '故障隔离',
    desc: 'DNS 引擎与 API 双进程解耦，API 宕机也不影响解析，稳定可用。',
  },
]

const container = {
  hidden: {},
  show: { transition: { staggerChildren: 0.05 } },
}
const item = {
  hidden: { opacity: 0, y: 12 },
  show: { opacity: 1, y: 0, transition: { duration: 0.3, ease: 'easeOut' } },
}

export default function Landing() {
  const { isAuthenticated, isAdmin } = useAuth()

  // 首页数字：只取聚合量，24 小时滚动窗口，后台读不到时整块隐藏而不是显示 0
  const stats = useQuery({
    queryKey: ['public', 'stats'],
    queryFn: getPublicStats,
    staleTime: 30000,
  })
  const ps = stats.data
  const showStats = Boolean(ps?.available && (ps?.total ?? 0) > 0)

  return (
    <div className="mx-auto w-full max-w-6xl px-4 md:px-6">
      {/* Hero */}
      <section className="flex flex-col items-center pb-12 pt-8 text-center sm:pb-16 sm:pt-12">
        <ForgeMark hero className="w-[min(92%,390px)]" />
        <h1 className="mt-3 text-[clamp(1.8rem,5vw,3.25rem)] font-bold leading-tight tracking-tight">
          你的私人 <span className="text-primary">DNS</span>
        </h1>
        <p className="mt-4 max-w-lg text-pretty text-[16px] leading-relaxed text-muted-foreground">
          用一个专属地址连接手机和电脑。选择要拦截的域名，随时查看解析记录。
        </p>
        <motion.div
          initial={{ opacity: 0, y: 12 }}
          animate={{ opacity: 1, y: 0 }}
          transition={{ duration: 0.4, delay: 0.15, ease: 'easeOut' }}
          className="mt-7 flex flex-wrap justify-center gap-3"
        >
          {isAuthenticated ? (
            <Button asChild size="lg">
              <Link to={isAdmin ? '/admin' : '/app'}>
                进入控制台
                <ArrowRight />
              </Link>
            </Button>
          ) : (
            <>
              <Button asChild size="lg">
                <Link to="/register">
                  注册账号
                  <ArrowRight />
                </Link>
              </Button>
              <Button asChild size="lg" variant="secondary">
                <Link to="/login">登录</Link>
              </Button>
            </>
          )}
        </motion.div>

      </section>

      {/* 实时数字：给访客一个「这服务真的在跑」的直接观感 */}
      {showStats && (
        <section className="pb-16">
          <div className="grid grid-cols-2 gap-3 md:grid-cols-4">
            <PublicStat label="近 24 小时解析" value={formatNumber(ps!.total ?? 0)} tone="primary" />
            <PublicStat label="已拦截请求" value={formatNumber(ps!.blocked ?? 0)} tone="danger" />
            <PublicStat label="拦截率" value={formatPercent(ps!.block_rate ?? 0)} tone="danger" />
            <PublicStat label="独立域名" value={formatNumber(ps!.unique_domains ?? 0)} tone="success" />
          </div>
        </section>
      )}

      {/* Features */}
      <section className="pb-20">
        <div className="mb-10 text-center">
          <h2 className="text-3xl font-bold tracking-tight">DNSForge 功能</h2>
          <p className="mt-2 text-sm text-muted-foreground">开源 · 自托管</p>
        </div>

        <motion.div
          variants={container}
          initial="hidden"
          whileInView="show"
          viewport={{ once: true, margin: '-60px' }}
          className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3"
        >
          {features.map((f) => {
            const Icon = f.icon
            return (
              <motion.div
                key={f.title}
                variants={item}
                className="rounded-2xl border border-border/50 bg-card p-6 shadow-sm transition-all duration-200 hover:-translate-y-0.5 hover:shadow-md"
              >
                <div className="flex size-11 items-center justify-center rounded-xl bg-primary/10 text-primary">
                  <Icon className="size-5" />
                </div>
                <h3 className="mt-4 text-base font-semibold">{f.title}</h3>
                <p className="mt-1.5 text-sm leading-relaxed text-muted-foreground">{f.desc}</p>
              </motion.div>
            )
          })}
        </motion.div>
      </section>

      {/* CTA */}
      <section className="pb-20">
        <div className="relative overflow-hidden rounded-3xl border border-border/50 bg-gradient-to-br from-primary/10 via-card to-accent/10 p-8 text-center md:p-14">
          <div className="mx-auto flex size-14 items-center justify-center rounded-2xl bg-primary text-primary-foreground shadow-md">
            <Blocks className="size-7" />
          </div>
          <h2 className="mt-6 text-3xl font-bold tracking-tight">三步开启你的加密 DNS</h2>
          <p className="mx-auto mt-3 max-w-xl text-sm text-muted-foreground">
            注册账号 → 复制专属地址 → 在设备中填入。全程不到一分钟。
          </p>
          <Button asChild size="lg" className="mt-8">
            <Link to={isAuthenticated ? (isAdmin ? '/admin' : '/app/setup') : '/register'}>
              {isAuthenticated ? (isAdmin ? '管理后台' : '查看我的 DNS 配置') : '立即注册'}
              <ArrowRight />
            </Link>
          </Button>
        </div>
      </section>
    </div>
  )
}

/**
 * PublicStat 是首页的数字卡。
 *
 * 刻意做得很轻：没有图表、没有交互 —— 访客扫一眼就走，
 * 这一屏的作用是「证明服务在正常工作」，不是给他分析数据。
 */
function PublicStat({ label, value, tone }: { label: string; value: string; tone: 'primary' | 'danger' | 'success' }) {
  const toneClass = {
    primary: 'text-primary',
    danger: 'text-danger',
    success: 'text-success',
  }[tone]
  return (
    <div className="rounded-2xl border border-border/50 bg-card p-4 text-center shadow-sm">
      <p className={`font-mono text-2xl font-semibold tabular-nums ${toneClass}`}>{value}</p>
      <p className="mt-1 text-xs text-muted-foreground">{label}</p>
    </div>
  )
}