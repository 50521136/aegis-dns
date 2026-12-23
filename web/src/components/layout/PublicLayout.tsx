import { ForgeMark } from '@/components/ForgeMark'
import { Link, Outlet, useLocation } from 'react-router-dom'
import { ArrowRight, ChevronLeft } from 'lucide-react'
import { useAuth } from '@/hooks/useAuth'
import { ThemeToggle } from './ThemeToggle'

export function PublicLayout() {
  // 已登录时不能再显示「登录 / 注册」—— 刚注册完的用户看到这两个按钮会以为没登上。
  const { isAuthenticated, isAdmin } = useAuth()
  const { pathname } = useLocation()
  if (pathname !== '/') {
    return (
      <div className="flex min-h-[100dvh] flex-col bg-background">
        <header className="mx-auto flex w-full max-w-6xl items-center justify-between px-4 py-3">
          <Link to="/" className="flex min-h-10 items-center gap-1 text-sm font-medium text-primary">
            <ChevronLeft className="size-5" />首页
          </Link>
          <ThemeToggle />
        </header>
        <main className="flex flex-1 flex-col justify-center pb-12"><Outlet /></main>
      </div>
    )
  }
  return (
    <div className="flex min-h-[100dvh] flex-col bg-background">
      <header className="sticky top-0 z-30 border-b border-border/60 bg-background/85 backdrop-blur-lg">
        <div className="mx-auto flex h-16 w-full max-w-6xl items-center justify-between px-4 md:px-6">
          <Link to="/" className="flex items-center gap-1.5">
            <ForgeMark className="size-9 shrink-0" />
            <span className="text-base font-bold tracking-tight">DNSForge</span>
          </Link>
          <div className="flex items-center gap-1">
            <ThemeToggle />
            {isAuthenticated ? (
              <Link
                to={isAdmin ? '/admin' : '/app'}
                className="flex items-center gap-1.5 rounded-xl bg-primary px-2 py-2 text-sm sm:px-4 font-medium text-primary-foreground shadow-sm transition-colors hover:bg-primary/90"
              >
                进入控制台
                <ArrowRight className="size-4" />
              </Link>
            ) : (
              <>
                <Link
                  to="/login"
                  className="rounded-xl px-2 py-2 text-sm sm:px-4 font-medium text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
                >
                  登录
                </Link>
                <Link
                  to="/register"
                  className="rounded-xl bg-primary px-2 py-2 text-sm sm:px-4 font-medium text-primary-foreground shadow-sm transition-colors hover:bg-primary/90"
                >
                  注册
                </Link>
              </>
            )}
          </div>
        </div>
      </header>

      <main className="flex-1">
        <Outlet />
      </main>

      <footer className="border-t border-border/60 py-6">
        <div className="mx-auto flex w-full max-w-6xl flex-col items-center justify-between gap-2 px-4 text-xs text-muted-foreground sm:flex-row md:px-6">
          <p>© {new Date().getFullYear()} DNSForge · 多租户加密 DNS 服务</p>
          <p className="font-mono">DoT · DoH · UDP/TCP 53</p>
        </div>
      </footer>
    </div>
  )
}