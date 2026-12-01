import { api } from './client'
import type {
  AdminSettings,
  AdminUserDetail,
  AdminUserListResponse,
  SystemInfo,
  UpdateApplyResult,
  UpdateInfo,
  User,
} from './types'

export interface AdminUserQuery {
  page?: number
  page_size?: number
  q?: string
}

export async function listUsers(params: AdminUserQuery = {}): Promise<AdminUserListResponse> {
  const { data } = await api.get<AdminUserListResponse>('/admin/users', { params })
  return data
}

export async function updateUser(
  id: string,
  patch: {
    enabled?: boolean
    role?: 'admin' | 'user'
    rules_enabled?: boolean
    subs_enabled?: boolean
  },
): Promise<User> {
  const { data } = await api.put<User>(`/admin/users/${id}`, patch)
  return data
}

export async function deleteUser(id: string): Promise<void> {
  await api.delete(`/admin/users/${id}`)
}

export async function getSettings(): Promise<AdminSettings> {
  const { data } = await api.get<AdminSettings>('/admin/settings')
  return data
}

/** 分流规则预览结果 */
export interface SplitRulePreview {
  ok: boolean
  format: string
  total: number
  inverse: boolean
  size_bytes: number
  sample: string[]
  truncated: boolean
  fetched_url: string
}

/**
 * 预览分流规则的解析结果。
 *
 * 只读、不落库：管理员填了地址后先确认「能不能拉到、解析出多少条」，
 * 比直接保存再发现是空的要好排查。
 */
export async function previewSplitRule(url: string, preset: string): Promise<SplitRulePreview> {
  const { data } = await api.get<SplitRulePreview>('/admin/split-rule/preview', {
    params: { url, preset },
  })
  return data
}

/** 立即拉取并应用分流规则 */
export async function refreshSplitRule(): Promise<{ ok: boolean; count: number; message: string }> {
  const { data } = await api.post('/admin/split-rule/refresh')
  return data
}

export async function updateSettings(patch: Partial<AdminSettings>): Promise<AdminSettings> {
  const { data } = await api.put<AdminSettings>('/admin/settings', patch)
  return data
}

export async function rebuildSnapshot(): Promise<{ version: number }> {
  const { data } = await api.post<{ version: number }>('/admin/snapshot/rebuild')
  return data
}

export async function getSystem(): Promise<SystemInfo> {
  const { data } = await api.get<SystemInfo>('/admin/system')
  return data
}

export async function checkUpdate(): Promise<UpdateInfo> {
  const { data } = await api.get<UpdateInfo>('/update/check')
  return data
}

export async function applyUpdate(
  component: 'apid' | 'dnsd' | 'all',
): Promise<UpdateApplyResult> {
  const { data } = await api.post<UpdateApplyResult>('/admin/update/apply', { component }, { timeout: 360000 })
  return data
}

/* ---------------- 用户批量与运维 ---------------- */

export interface BulkDeleteResult {
  deleted: number
  skipped: number
}

export async function bulkDeleteUsers(ids: string[]): Promise<BulkDeleteResult> {
  const { data } = await api.post<BulkDeleteResult>('/admin/users/bulk-delete', { ids })
  return data
}

export async function resetUserClientID(
  id: string,
): Promise<{ id: string; username: string; client_id: string; old_client_id: string }> {
  const { data } = await api.post(`/admin/users/${id}/reset-client-id`)
  return data
}

/**
 * 管理员直接指定某个用户的接入 ID。
 *
 * 不消耗该用户「自定义一次」的机会 —— 用户填错字或机会用完之后想再改都靠这里。
 */
export async function setUserClientID(id: string, clientID: string): Promise<{ client_id: string }> {
  const { data } = await api.post(`/admin/users/${id}/client-id`, { client_id: clientID })
  return data
}

export async function setUserPassword(id: string, password: string): Promise<void> {
  await api.post(`/admin/users/${id}/password`, { password })
}

export interface UserUsage {
  user_id: string
  rules: number
  subs: number
}

export interface UsersUsageResponse {
  items: UserUsage[]
  /** 两档配额：前端按每个用户自己的 tier 取对应上限 */
  limits: {
    free: { max_rules: number; max_subs: number; daily_queries: number }
    vip: { max_rules: number; max_subs: number; daily_queries: number }
    member_reward_days: number
  }
}

export async function getUsersUsage(): Promise<UsersUsageResponse> {
  const { data } = await api.get<UsersUsageResponse>('/admin/users/usage')
  return data
}

export interface CleanupResult {
  deleted: Record<string, number>
  total: number
  stats_retention_days: number
  log_retention_min: number
  duration_ms: number
}

export async function runCleanup(): Promise<CleanupResult> {
  const { data } = await api.post<CleanupResult>('/admin/maintenance/cleanup', {})
  return data
}

/** 上游连通性自测结果 */
export interface UpstreamTestResult {
  ok: boolean
  upstream: string
  domain?: string
  elapsed_ms?: number
  answers?: string[]
  bootstrap_dns?: string[]
  error?: string
}

export interface ProxyProbe {
  ok: boolean
  status: number
  latency_ms: number
  error?: string
  via: string
}

export interface ProxyTestResult {
  ok: boolean
  reason?: string
  proxy_url?: string
  enabled?: boolean
  proxy_ok?: boolean
  direct_ok?: boolean
  probes?: Record<string, ProxyProbe>
  advice?: string
  tested_at?: string
  proxy_used?: boolean
}

/**
 * 试解析一次，验证上游（含引导 DNS）能不能用。
 *
 * DoH/DoT 上游配错、或引导 DNS 没配时，现象是「所有查询都超时」，
 * 而保存设置本身是成功的 —— 没有这个接口只能靠猜。
 */
export async function testUpstream(
  upstream: string,
  bootstrapDNS: string[],
  domain?: string,
): Promise<UpstreamTestResult> {
  const { data } = await api.post<UpstreamTestResult>('/admin/settings/test-upstream', {
    upstream,
    bootstrap_dns: bootstrapDNS,
    domain,
  })
  return data
}

/**
 * 实测出口代理，同时返回直连的对照结果。
 *
 * 订阅失败时管理员无法判断是代理写错、代理不通、还是源站的事 —— 单独测代理
 * 只能得到一半结论。两条路一起测，「代理不通但直连能通」和「两条都不通」
 * 的处置方式完全不同。
 */
export async function testProxy(
  proxyURL: string,
  proxyEnabled: boolean,
): Promise<ProxyTestResult> {
  const { data } = await api.post<ProxyTestResult>('/admin/settings/test-proxy', {
    proxy_url: proxyURL,
    proxy_enabled: proxyEnabled,
  })
  return data
}

/**
 * 下载系统备份（数据库 + 配置 + 证书）。
 *
 * 走 blob：这是管理员手动触发的运维动作，不是可缓存的接口。
 */
export async function downloadBackup(): Promise<void> {
  const { data } = await api.get('/admin/backup', { responseType: 'blob' })
  const url = URL.createObjectURL(data as Blob)
  const a = document.createElement('a')
  a.href = url
  a.download = `aegis-backup-${new Date().toISOString().slice(0, 19).replace(/[:T]/g, '')}.tar.gz`
  document.body.appendChild(a)
  a.click()
  a.remove()
  URL.revokeObjectURL(url)
}

/** 单个用户详情：会员状态、生效配额、使用量 */
export async function getAdminUser(id: string): Promise<AdminUserDetail> {
  const { data } = await api.get<AdminUserDetail>(`/admin/users/${id}`)
  return data
}

/**
 * 设置单用户配额覆盖。
 * 0 = 跟随档位默认，-1 = 不限，正数 = 手填上限。
 */
export async function setAdminUserQuota(
  id: string,
  patch: { max_rules?: number; max_subs?: number; daily_queries?: number },
): Promise<void> {
  await api.put(`/admin/users/${id}/quota`, patch)
}
