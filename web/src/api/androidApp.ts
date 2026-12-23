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
