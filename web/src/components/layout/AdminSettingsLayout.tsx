import { Suspense } from 'react'
import { Link, matchPath, Outlet, useLocation } from 'react-router-dom'
import { Settings } from 'lucide-react'
import { PageHeader } from '@/components/PageHeader'
import { RouteFallback } from '@/components/RouteFallback'
import { cn } from '@/lib/utils'

export function AdminSettingsLayout({ sections }: {
  sections: readonly { to: string; label: string }[]
}) {
  const { pathname, search, hash } = useLocation()
  return (
    <div className="min-w-0 space-y-5">
      <PageHeader title="系统设置" icon={<Settings className="size-5" aria-hidden="true" />} />
      <nav aria-label="系统设置分类" className="grid grid-cols-2 gap-1 rounded-xl bg-muted p-1 min-[380px]:grid-cols-3 lg:grid-cols-6">
        {sections.map(({ to, label }) => {
          const isActive = Boolean(matchPath(to, pathname))
          return (
            <Link
              key={to}
              to={isActive ? { pathname, search, hash } : to}
              aria-current={isActive ? 'page' : undefined}
              className={cn(
                'flex min-h-11 min-w-0 items-center justify-center whitespace-nowrap rounded-lg px-2 text-sm font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-primary',
                isActive
                  ? 'bg-card font-semibold text-primary shadow-sm'
                  : 'text-muted-foreground hover:text-foreground',
              )}
            >
              {label}
            </Link>
          )
        })}
      </nav>
      <Suspense fallback={<RouteFallback />}>
        <Outlet />
      </Suspense>
    </div>
  )
}