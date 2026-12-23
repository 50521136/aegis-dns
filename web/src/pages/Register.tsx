import { ForgeMark } from '@/components/ForgeMark'
import { useEffect, useRef, useState } from 'react'
import { Link, useNavigate, useSearchParams } from 'react-router-dom'
import { useQuery } from '@tanstack/react-query'
import { useForm } from 'react-hook-form'
import { zodResolver } from '@hookform/resolvers/zod'
import { z } from 'zod'
import { QRCodeSVG } from 'qrcode.react'
import { ArrowRight, CheckCircle2, ChevronDown, Eye, EyeOff, PartyPopper } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Checkbox } from '@/components/ui/checkbox'
import { CopyField } from '@/components/CopyField'
import { TermsDialog } from '@/components/TermsDialog'
import { getPublicConfig, sendEmailCode } from '@/api/member'
import { useAuth } from '@/hooks/useAuth'
import { useToast } from '@/components/ui/toast'
import { errorMessage, normalizeError } from '@/api/client'
import { GeetestCaptcha, useCaptchaGate } from '@/components/GeetestCaptcha'
import type { DnsConfig } from '@/api/types'

const schema = z.object({
  username: z
    .string()
    .min(3, '用户名至少 3 个字符')
    .max(32, '用户名最多 32 个字符')
    .regex(/^[a-zA-Z0-9_-]+$/, '仅支持字母、数字、下划线与连字符'),
  email: z.string().email('请输入有效的邮箱地址'),
  invite_code: z.string().optional(),
  email_code: z.string().optional(),
  password: z
    .string()
    .min(8, '密码至少 8 个字符')
    .regex(/[A-Za-z]/, '密码需包含字母')
    .regex(/[0-9]/, '密码需包含数字'),
})

type FormValues = z.infer<typeof schema>

export default function Register() {
  const { register: registerUser } = useAuth()
  const toast = useToast()
  const navigate = useNavigate()
  // 邀请链接形如 /register?invite=CODE，直接预填，
  // 别让用户从聊天窗口再手动抄一遍码
  const [params] = useSearchParams()
  const inviteFromLink = (params.get('invite') ?? '').toUpperCase()
  const [showPassword, setShowPassword] = useState(false)
  // 后台配置的允许邮箱后缀（空 = 不限制）
  const [emailLocal, setEmailLocal] = useState('')
  const [emailDomain, setEmailDomain] = useState('')
  const [dnsConfig, setDnsConfig] = useState<DnsConfig | null>(null)
  // 用户协议：agreed 由页面勾选框与弹窗共享，pendingRef 存「等同意后再提交」
  // 的那一份表单值，这样在弹窗里点同意能直接续上刚才的注册。
  const [agreed, setAgreed] = useState(false)
  const [termsOpen, setTermsOpen] = useState(false)
  const pendingRef = useRef<FormValues | null>(null)
  const {
    register,
    handleSubmit,
    watch,
    setValue,
    formState: { errors, isSubmitting },
  } = useForm<FormValues>({
    resolver: zodResolver(schema),
    defaultValues: { username: '', email: '', password: '', invite_code: inviteFromLink, email_code: '' },
  })

  // 公开配置决定表单要显示哪些字段：不要邀请码的站点不该摆一个空框
  const cfgQuery = useQuery({ queryKey: ['public', 'config'], queryFn: getPublicConfig, staleTime: 60000 })
  const cfg = cfgQuery.data
  const allowedDomains = cfg?.email_domains ?? []
  const gate = useCaptchaGate(cfg?.captcha, 'register')

  // 后缀列表拿到后默认选中第一个，用户只需要填用户名
  useEffect(() => {
    if (allowedDomains.length > 0 && !emailDomain) {
      setEmailDomain(allowedDomains[0])
    }
  }, [allowedDomains, emailDomain])
  const [sending, setSending] = useState(false)
  const [countdown, setCountdown] = useState(0)
  const emailValue = watch('email')

  // 倒计时：不加的话用户会连点发送，然后被后端限流报错
  useEffect(() => {
    if (countdown <= 0) return
    const t = setTimeout(() => setCountdown((c) => c - 1), 1000)
    return () => clearTimeout(t)
  }, [countdown])

  const sendCode = async () => {
    if (!emailValue || !/^\S+@\S+\.\S+$/.test(emailValue)) {
      toast.error('请先填写有效邮箱', '验证码会发到这个地址')
      return
    }
    setSending(true)
    try {
      // 人机验证在「发码」这一步做（与后端 handleSendEmailCode 一致）：
      // 这个接口能给任意邮箱发信，是垃圾邮件放大器，必须挡在这里。
      // 注册提交时不再验第二次 —— 验证码本身就是「已过验证」的凭证。
      await gate.run((captcha) => sendEmailCode(emailValue, 'register', captcha))
      toast.success('验证码已发出', `请查收 ${emailValue}`)
      setCountdown(60)
    } catch (err) {
      toast.error('发送失败', errorMessage(err))
    } finally {
      setSending(false)
    }
  }


  const onSubmit = async (values: FormValues) => {
    // 后台开了协议但还没勾选：不直接报错，把协议弹出来让他读完再决定。
    // 「注册时会弹出协议」就是这个时机 —— 用户已经填完表单、正要提交，
    // 此刻弹窗既不会一进页面就打扰，也保证他确实看到了内容。
    if (cfg?.terms_enabled && !agreed) {
      pendingRef.current = values
      setTermsOpen(true)
      return
    }
    await doRegister(values, agreed)
  }

  /**
   * 真正的注册请求。
   *
   * agreedOverride 是必需的：在「弹窗里点了同意」这条路径上，
   * setAgreed 还没生效（React 状态更新是异步的），闭包里的 agreed 仍是 false，
   * 直接用状态会把 agree_terms: false 发出去，然后被后端 422 打回来。
   */
  const doRegister = async (values: FormValues, agreedOverride: boolean) => {
    const payload = {
      username: values.username,
      email: values.email,
      password: values.password,
      invite_code: values.invite_code?.trim() || undefined,
      email_code: values.email_code?.trim() || undefined,
      agree_terms: cfg?.terms_enabled ? agreedOverride : undefined,
    }
    try {
      // 人机验证在这里分两种情况（与后端 handleRegister 保持一致）：
      //   · 开了邮箱验证 → 验证早在「获取验证码」时就做过了，这里直接提交，
      //     否则用户刚收完验证码还要再滑一次，很多人会放弃；
      //   · 没开邮箱验证 → 没有发码这一步，人机边界只能守在这里。
      // 两种配置下都恰好只有一道验证。
      const res = cfg?.require_email_verify
        ? await registerUser(payload)
        : await gate.run((captcha) => registerUser({ ...payload, captcha }))
      toast.success('注册成功', '你的专属 DNS 地址已生成')
      if (res.dns_config) {
        setDnsConfig(res.dns_config)
      } else {
        toast.info('注册成功', '请前往「我的 DNS」查看接入地址')
        navigate('/app/setup', { replace: true })
      }
    } catch (err) {
      // 后端也有一道协议校验：管理员可能在我们打开页面之后才开启协议。
      // 这时把弹窗打开，别只丢一句「请先同意协议」让用户找不着北。
      if (normalizeError(err).code === 'TERMS_REQUIRED') {
        pendingRef.current = values
        setTermsOpen(true)
        return
      }
      toast.error('注册失败', errorMessage(err))
    }
  }

  /** 弹窗里点了「同意并继续」：勾上、关窗，并接着把刚才那次提交做完 */
  const onAgreeTerms = () => {
    setAgreed(true)
    setTermsOpen(false)
    const pending = pendingRef.current
    pendingRef.current = null
    if (pending) void doRegister(pending, true)
  }

  if (dnsConfig) {
    return (
      <div className="mx-auto flex w-full max-w-2xl flex-col px-4 py-12 md:py-16">
        <div className="flex flex-col items-center text-center">
          <div className="flex size-16 items-center justify-center rounded-2xl bg-success/12 text-success">
            <PartyPopper className="size-8" />
          </div>
          <h1 className="mt-5 text-3xl font-bold tracking-tight">注册成功 🎉</h1>
          <p className="mt-2 max-w-md text-sm text-muted-foreground">
            你的专属 DNS 地址已生成。把它填入设备即可享受加密、无广告的解析体验。
          </p>
        </div>

        <div className="mt-8 rounded-2xl border border-border/50 bg-card p-6 shadow-sm">
          <div className="grid gap-6 md:grid-cols-[auto_1fr] md:items-center">
            <div className="mx-auto rounded-xl border border-border bg-white p-3">
              <QRCodeSVG value={dnsConfig.doh_url} size={132} level="M" />
            </div>
            <div className="min-w-0 space-y-4">
              <CopyField label="DoH 地址" value={dnsConfig.doh_url} />
              <CopyField label="DoT 主机" value={`${dnsConfig.dot_host}:${dnsConfig.dot_port}`} />
              {dnsConfig.plain_dns && <CopyField label="普通 DNS" value={dnsConfig.plain_dns} />}
            </div>
          </div>
        </div>

        <div className="mt-6 flex flex-col gap-3 sm:flex-row">
          <Button className="flex-1" size="lg" onClick={() => navigate('/app/setup')}>
            <CheckCircle2 />
            查看完整配置指引
          </Button>
          <Button variant="outline" size="lg" onClick={() => navigate('/app')}>
            进入控制台
            <ArrowRight />
          </Button>
        </div>
      </div>
    )
  }

  return (
    <div className="mx-auto flex w-full max-w-md flex-col justify-center px-5 py-4">
      <div className="text-center">
        <ForgeMark hero className="mx-auto w-44" />
        <h1 className="text-3xl font-bold tracking-tight">创建账号</h1>
        <p className="mt-2 text-sm text-muted-foreground">注册后自动分配专属 DNS 子域名</p>
      </div>

      <form onSubmit={handleSubmit(onSubmit)} className="m-surface mt-6 space-y-4 rounded-2xl p-5" noValidate>
        <div className="space-y-2">
          <Label htmlFor="username">用户名</Label>
          <Input id="username" autoComplete="username" placeholder="例如 alice" {...register('username')} />
          {errors.username && <p className="text-xs text-danger">{errors.username.message}</p>}
        </div>

        <div className="space-y-2">
          <Label htmlFor="email">邮箱</Label>
          {allowedDomains.length > 0 ? (
            <>
              {/* 后台配了允许的后缀：输入框只填 @ 前面那部分，后缀做成
                  输入框右侧的**可见**下拉。

                  这里踩过两个坑：
                  1. placeholder 原来写的是「用户名」，用户以为这个框要填用户名，
                     直接把账号名打进去，然后卡在「请输入有效的邮箱地址」。
                  2. 后缀选择器原来是 appearance-none + bg-transparent，视觉上
                     和普通文字没区别，没人知道它能点，于是所有人都用了默认后缀。
                  现在：placeholder 明说是邮箱前缀，后缀做成带边框和箭头的下拉。 */}
              <div className="flex items-stretch gap-2">
                <Input
                  id="email"
                  type="text"
                  autoComplete="email"
                  inputMode="email"
                  placeholder="邮箱前缀，如 alice"
                  className="min-w-0 flex-1"
                  value={emailLocal}
                  onChange={(e) => {
                    const v = e.target.value.replace(/@.*$/, '')
                    setEmailLocal(v)
                    setValue('email', v ? `${v}@${emailDomain}` : '', { shouldValidate: true })
                  }}
                />
                <div className="flex shrink-0 items-center rounded-lg border border-border bg-muted/60 px-1 text-sm">
                  <span className="pl-1.5 pr-0.5 text-muted-foreground">@</span>
                  {allowedDomains.length === 1 ? (
                    <span className="px-1.5 py-2 font-medium">{allowedDomains[0]}</span>
                  ) : (
                    <div className="relative">
                      <select
                        aria-label="选择邮箱后缀"
                        className="cursor-pointer appearance-none rounded-md bg-transparent py-2 pl-1.5 pr-7 text-sm font-medium text-foreground outline-none focus-visible:ring-2 focus-visible:ring-primary/40"
                        value={emailDomain}
                        onChange={(e) => {
                          setEmailDomain(e.target.value)
                          setValue('email', emailLocal ? `${emailLocal}@${e.target.value}` : '', {
                            shouldValidate: true,
                          })
                        }}
                      >
                        {allowedDomains.map((d) => (
                          <option key={d} value={d}>
                            {d}
                          </option>
                        ))}
                      </select>
                      {/* appearance-none 去掉了原生箭头，必须自己补一个，
                          否则下拉看起来就是一段静态文字。 */}
                      <ChevronDown className="pointer-events-none absolute right-1.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
                    </div>
                  )}
                </div>
              </div>
              <p className="text-xs text-muted-foreground">
                只需填 @ 前面那部分，后缀从右侧下拉选择。本站接受：
                {allowedDomains.map((d) => '@' + d).join('、')}
              </p>
            </>
          ) : (
            <Input
              id="email"
              type="email"
              autoComplete="email"
              placeholder="you@example.com"
              {...register('email')}
            />
          )}
          {errors.email && <p className="text-xs text-danger">{errors.email.message}</p>}
        </div>

        {/* 开启注册邮箱验证时才出现验证码字段 */}
        {cfg?.require_email_verify && (
          <div className="space-y-1.5">
            <Label htmlFor="email_code">邮箱验证码</Label>
            <div className="flex gap-2">
              <Input
                id="email_code"
                className="min-w-0 flex-1 font-mono tracking-widest"
                inputMode="numeric"
                maxLength={6}
                placeholder="6 位数字"
                autoComplete="one-time-code"
                {...register('email_code')}
              />
              <Button
                type="button"
                variant="secondary"
                disabled={sending || countdown > 0 || !cfg.email_available}
                onClick={sendCode}
              >
                {countdown > 0 ? `${countdown}s` : sending ? '发送中' : '获取验证码'}
              </Button>
            </div>
            {!cfg.email_available && (
              <p className="text-xs text-danger">本站未配置邮件服务，暂时无法注册</p>
            )}
          </div>
        )}

        {/* 需要邀请码时必须显示；链接里带了码也显示，让用户看到它已被自动填入 */}
        {(cfg?.require_invite || inviteFromLink) && (
          <div className="space-y-1.5">
            <Label htmlFor="invite_code">邀请码</Label>
            <Input
              id="invite_code"
              className="font-mono uppercase"
              placeholder="请输入邀请码"
              autoComplete="off"
              {...register('invite_code')}
            />
            <p className="text-xs text-muted-foreground">
              {/* 配置还没到时不显示天数：闪一下「0 天」看起来像坏了 */}
              {inviteFromLink
                ? cfg?.invite_reward_days
                  ? `已从邀请链接自动填入，注册后邀请人将获得 ${cfg.invite_reward_days} 天会员`
                  : '已从邀请链接自动填入'
                : '邀请码由管理员或已注册用户提供'}
            </p>
          </div>
        )}

        <div className="space-y-2">
          <Label htmlFor="password">密码</Label>
          <div className="relative">
            <Input
              id="password"
              type={showPassword ? 'text' : 'password'}
              autoComplete="new-password"
              placeholder="至少 8 位，含字母和数字"
              className="pr-11"
              {...register('password')}
            />
            <button
              type="button"
              onClick={() => setShowPassword((s) => !s)}
              className="absolute right-1 top-1/2 flex size-8 -translate-y-1/2 items-center justify-center rounded-lg text-muted-foreground transition-colors hover:bg-muted"
              aria-label={showPassword ? '隐藏密码' : '显示密码'}
            >
              {showPassword ? <EyeOff className="size-4" /> : <Eye className="size-4" />}
            </button>
          </div>
          {errors.password && <p className="text-xs text-danger">{errors.password.message}</p>}
        </div>

        {/* 用户协议勾选框。后台没开就整块不渲染，老站点行为不变。
            注册场景的「弹出」发生在点提交且未勾选时（见 onSubmit），
            这里的链接只是让想先看的人不用先点一次注册。 */}
        {cfg?.terms_enabled && (
          <label className="flex cursor-pointer items-start gap-2.5 text-sm">
            <Checkbox
              checked={agreed}
              onCheckedChange={(v) => setAgreed(v)}
              aria-label="我已阅读并同意"
            />
            <span className="min-w-0 leading-relaxed">
              我已阅读并同意{' '}
              <button
                type="button"
                onClick={(e) => {
                  e.preventDefault()
                  setTermsOpen(true)
                }}
                className="font-medium text-primary hover:underline"
              >
                《{cfg.terms_title || '用户协议'}》
              </button>
              {cfg.terms_version && (
                <span className="text-xs text-muted-foreground">（版本 {cfg.terms_version}）</span>
              )}
            </span>
          </label>
        )}

        <Button type="submit" className="w-full" size="lg" loading={isSubmitting}>
          注册
        </Button>
        <GeetestCaptcha
          config={cfg?.captcha}
          handleRef={gate.handleRef}
          onError={(m) => toast.error('验证组件异常', m)}
        />
      </form>

      <p className="mt-6 text-center text-sm text-muted-foreground">
        已有账号？{' '}
        <Link to="/login" className="font-medium text-primary hover:underline">
          去登录
        </Link>
      </p>

      {/* 注册场景的协议弹窗：点「注册」未勾选时弹出，读完勾选后自动续上注册 */}
      {cfg?.terms_enabled && (
        <TermsDialog
          open={termsOpen}
          onOpenChange={setTermsOpen}
          title={cfg.terms_title || '用户协议'}
          version={cfg.terms_version}
          content={cfg.terms_content}
          agreed={agreed}
          onAgreedChange={setAgreed}
          onAgree={onAgreeTerms}
          declineText="不同意，返回"
        />
      )}
    </div>
  )
}