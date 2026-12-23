import { api } from './client'

export interface AndroidAppUsage {
  total: number
  active_7d: number
  active_30d: number
  versions: Array<{ version: string; users: number }>
}

export interface AndroidAppRelease {
  version: string
  url: string
  notes: string
  bonus_days: number
  released_at: number
  usage: AndroidAppUsage
}

export async function getAndroidAppRelease(): Promise<AndroidAppRelease> {
  const { data } = await api.get<AndroidAppRelease>('/admin/android-app')
  return data
}

export async function saveAndroidAppRelease(input: Pick<AndroidAppRelease, 'version' | 'url' | 'notes' | 'bonus_days'>): Promise<AndroidAppRelease> {
  const { data } = await api.put<AndroidAppRelease>('/admin/android-app', input)
  return data
}

interface AndroidAppPreview {
  version: string
  url: string
  used: boolean
  bonus_days: number
}

// 仅预览，不上报 APP 使用，也不发送领奖请求。
export async function getAndroidAppPreview({ signal }: { signal: AbortSignal }) {
  const { data } = await api.get<AndroidAppPreview>('/me/android-app', { signal })
  if (!data || typeof data.version !== 'string' || !/^\d{1,9}(\.\d{1,9}){1,3}$/.test(data.version) ||
      data.version.length > 32 || typeof data.url !== 'string' || !/^https:\/\//i.test(data.url) ||
      /[\s\\#]/.test(data.url) || new TextEncoder().encode(data.url).length > 2048) return null
  try {
    const url = new URL(data.url)
    if (url.username || url.password || url.port === '0') return null
  } catch {
    return null
  }
  const days = data.bonus_days
  const eligible = typeof data.used === 'boolean' && Number.isInteger(days) && days > 0 && days <= 3650
  return { ...data, bonus_days: eligible ? days : 0 }
}
