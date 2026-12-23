import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ChevronRight, Download, Gift, ShieldCheck, Smartphone } from 'lucide-react'
import { QRCodeSVG } from 'qrcode.react'

import { getAndroidAppPreview } from '@/api/androidApp'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogTitle, DialogTrigger } from '@/components/ui/dialog'
import { useAuth } from '@/hooks/useAuth'

// iPadOS 在桌面模式下也可能报告 Macintosh。
function isAppleMobile() {
  return /iPhone|iPad|iPod/i.test(navigator.userAgent) ||
    (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1)
}

export function AndroidAppEntry({
  placement,
  onOpen,
}: {
  placement: 'overview' | 'account' | 'sidebar'
  onOpen?: () => void
}) {
  const { user } = useAuth()
  const [open, setOpen] = useState(false)
  const enabled = user?.role === 'user' && !isAppleMobile()
  const preview = useQuery({
    queryKey: ['android-app-preview', user?.id],
    queryFn: getAndroidAppPreview,
    enabled,
    staleTime: 0,
    gcTime: 0,
    retry: false,
  })
  const app = preview.isError ? null : preview.data
  const overview = placement === 'overview'
  const sidebar = placement === 'sidebar'
  const showEntry = app && (!overview || app.bonus_days > 0)
  if (!enabled || (!showEntry && !open)) return null

  const mobile = /Android|Mobile/i.test(navigator.userAgent)
  return (
    <Dialog open={open} onOpenChange={(next) => {
      setOpen(next)
      // 打开时再确认一次，避免在网页停留期间已领取、改天数或下架。
      if (next) {
        onOpen?.()
        void preview.refetch()
      }
    }}>
      {showEntry && (
        <DialogTrigger asChild>
          {overview ? (
            <button type="button" className="relative inline-flex h-6 shrink-0 items-center gap-1 whitespace-nowrap rounded-full bg-primary/10 px-2 text-xs font-semibold text-primary transition-colors before:absolute before:-bottom-1 before:-top-4 before:inset-x-0 hover:bg-primary/20 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 dark:text-blue-300">
              <Gift aria-hidden className="size-3.5" />
              {app.used ? 'APP 福利待领取' : `APP 领 ${app.bonus_days} 天会员`}
              <ChevronRight aria-hidden className="hidden size-3 lg:block" />
            </button>
          ) : (
            <button
              type="button"
              className={sidebar
                ? 'relative flex w-full items-center gap-3 rounded-xl px-3 py-2.5 text-sm font-medium text-muted-foreground transition-all duration-150 hover:bg-[var(--hover-bg)] hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50'
                : 'flex min-h-11 w-full items-center gap-2 rounded-xl bg-primary/8 px-3 text-sm font-medium text-primary transition-colors hover:bg-primary/10 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 dark:text-blue-300'}
            >
              <Smartphone aria-hidden className="size-4" />
              下载 DNSForge APP
              <ChevronRight aria-hidden className="ml-auto size-4" />
            </button>
          )}
        </DialogTrigger>
      )}
      <DialogContent className="gap-5 rounded-t-3xl px-5 md:max-w-[24rem] md:rounded-3xl md:px-6">
        <div className="flex items-center gap-3 pr-7">
          <div className="flex size-12 shrink-0 items-center justify-center rounded-2xl bg-primary text-primary-foreground shadow-accent">
            <ShieldCheck aria-hidden className="size-7" />
          </div>
          <div className="min-w-0">
            <DialogTitle className="text-[19px]">DNSForge APP</DialogTitle>
            <DialogDescription className="mt-1 break-words text-xs">
              Android{app && !preview.isFetching ? ` · v${app.version}` : ''}
            </DialogDescription>
          </div>
        </div>
        {preview.isFetching ? (
          <p role="status" className="text-sm text-muted-foreground">正在确认下载信息…</p>
        ) : app ? (
          <>
            {app.bonus_days > 0 && (
              <div className="rounded-2xl bg-primary/8 p-4">
                <p className="flex items-center gap-2 text-[17px] font-semibold text-primary dark:text-blue-300">
                  <Gift aria-hidden className="size-5" />
                  可领取 {app.bonus_days} 天会员
                </p>
                <p className="mt-1.5 text-sm leading-relaxed">
                  用当前账号登录 APP，在「我的」点击「领取 APP 会员福利」。每个账号限领一次。
                </p>
              </div>
            )}
            <p className="text-sm text-muted-foreground">在手机上查看解析记录、管理规则，还能每日签到。</p>
            {!mobile && (
              <figure className="flex flex-col items-center gap-2">
                <QRCodeSVG role="img" aria-label="Android 下载二维码" value={app.url} level="M" size={164} marginSize={4} className="rounded-xl" />
                <figcaption className="text-xs text-muted-foreground">用安卓手机扫码下载</figcaption>
              </figure>
            )}
            <Button asChild size="lg" className="w-full shrink-0 rounded-2xl">
              <a href={app.url} download rel="noreferrer"><Download aria-hidden />下载 Android 版</a>
            </Button>
          </>
        ) : (
          <p role="status" className="text-sm text-muted-foreground">暂时无法下载，请稍后再试。</p>
        )}
      </DialogContent>
    </Dialog>
  )
}
