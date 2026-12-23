import { CheckinCard } from '@/components/CheckinCard'
import { InviteCard } from '@/components/InviteCard'
import { MembershipCard } from '@/components/MembershipCard'
import { PageHeader } from '@/components/PageHeader'
import { Crown, RefreshCw } from 'lucide-react'
import { Link } from 'react-router-dom'

/**
 * Account 是普通用户的「我的账户」页。
 *
 * 会员状态、每日签到、邀请好友原本挤在总览页上，把真正要看的统计数据
 * 推到了首屏之外 —— 手机上要滑三屏才看到查询量。这三块都是低频操作，
 * 收敛到独立页面，总览只留数据。
 */
export default function Account() {
  return (
    <div className="space-y-6">
      <PageHeader
        title="我的账户"
        description="会员状态、每日签到与邀请好友"
        icon={<Crown className="size-5" />}
      />
      <MembershipCard />
      <Link
        to="/app/subscriptions"
        className="m-surface flex min-h-16 items-center justify-between rounded-2xl px-4 py-3 text-sm font-medium transition-colors hover:bg-primary/5"
      >
        <span className="flex items-center gap-3"><RefreshCw className="size-5 text-primary" />订阅列表</span>
        <span className="text-xs text-muted-foreground">管理外部规则列表与自动更新</span>
      </Link>
      <div className="grid gap-4 lg:grid-cols-2">
        <CheckinCard />
        <InviteCard />
      </div>
    </div>
  )
}
