import { NavLink } from 'react-router-dom'
import { motion } from 'framer-motion'
import { ShieldCheck } from 'lucide-react'
import { cn } from '@/lib/utils'
import { useAuth } from '@/hooks/useAuth'
import { useUnreadCounts } from '@/hooks/useUnreadCounts'
import { AndroidAppEntry } from '@/components/AndroidAppEntry'
import { GROUP_LABEL, navItems, type NavItem } from './navItems'
import { NavBadge } from './NavBadge'

export function Sidebar() {
  const { user, isAdmin } = useAuth()
  // 侧栏比底部栏宽，可以显示数字而不是纯圆点。
  const { notifications, feedback } = useUnreadCounts()
  const badgeFor = (to: string) =>
    to === '/app/notifications' ? notifications
    : to === '/app/feedback' || to === '/admin/feedback' ? feedback
    : 0
  // 管理员是控制面角色：既看不到租户功能（userOnly），也独占管理功能（adminOnly）
  const items = navItems.filter((i) => (i.adminOnly ? isAdmin : !(i.userOnly && isAdmin)))
  const mainItems = items.filter((i) => i.group === 'main')
  const adminItems = items.filter((i) => i.group === 'admin')

  return (
    <aside className="m-rail hairline-r hidden md:sticky md:top-0 md:flex md:h-[100dvh] md:w-64 md:flex-col md:overflow-y-auto lg:w-64">
      <div className="flex h-16 items-center gap-2.5 px-6">
        <div className="flex size-9 items-center justify-center rounded-xl bg-primary text-primary-foreground shadow-accent">
          <ShieldCheck className="size-5" />
        </div>
        <div className="leading-tight">
          <p className="text-base font-bold tracking-tight">DNSForge</p>
          <p className="text-2xs text-muted-foreground">AegisDNS 控制台</p>
        </div>
      </div>

      <nav className="flex-1 space-y-1 overflow-y-auto px-3 py-4">
        {mainItems.map((item) => (
          <SidebarLink key={item.to} item={item} badge={badgeFor(item.to)} />
        ))}

        {!isAdmin && <AndroidAppEntry placement="sidebar" />}

        {/* 管理员分区：用一条细线 + 眉标隔开，普通用户看不到这一段 */}
        {adminItems.length > 0 && (
          <>
            <div className="hairline-t mx-2 my-3" />
            <p className="eyebrow px-3 pb-1">{GROUP_LABEL.admin}</p>
            {adminItems.map((item) => (
              <SidebarLink key={item.to} item={item} badge={badgeFor(item.to)} />
            ))}
          </>
        )}
      </nav>

      <div className="hairline-t p-4">
        <div className="m-groove flex items-center gap-3 rounded-xl p-3">
          <div className="flex size-9 shrink-0 items-center justify-center rounded-full bg-primary/15 text-sm font-semibold text-primary uppercase">
            {user?.username?.slice(0, 1) ?? '?'}
          </div>
          <div className="min-w-0 flex-1">
            <p className="truncate text-sm font-medium">{user?.username}</p>
            <p className="truncate text-2xs text-muted-foreground">
              {isAdmin ? '管理员' : '普通用户'}
            </p>
          </div>
        </div>
      </div>
    </aside>
  )
}

function SidebarLink({ item, badge = 0 }: { item: NavItem; badge?: number }) {
  const Icon = item.icon
  return (
    <NavLink
      to={item.to}
      end={item.end}
      className={({ isActive }) =>
        cn(
          'relative flex items-center gap-3 rounded-xl px-3 py-2.5 text-sm font-medium transition-all duration-150',
          isActive
            ? 'm-pill text-foreground'
            : 'text-muted-foreground hover:bg-[var(--hover-bg)] hover:text-foreground',
        )
      }
    >
      {({ isActive }) => (
        <>
          {isActive && (
            <motion.span
              layoutId="sidebar-active"
              className="absolute inset-y-2 left-1 w-1 rounded-full bg-primary"
              transition={{ type: 'spring', stiffness: 500, damping: 34 }}
            />
          )}
          <span className="relative inline-flex shrink-0">
            <Icon className={cn('size-[18px]', isActive && 'text-primary')} />
            {/* 侧栏空间够，但图标只有 18px —— 数字徽章压在图标右上角
                会和相邻行贴太近，所以这里用纯圆点，数量在悬停 title 里。 */}
            <NavBadge count={badge} dot />
          </span>
          <span className="min-w-0 flex-1 truncate">{item.label}</span>
          {badge > 0 && (
            <span className="shrink-0 text-[10px] font-semibold tabular-nums text-danger">
              {badge > 99 ? '99+' : badge}
            </span>
          )}
        </>
      )}
    </NavLink>
  )
}
