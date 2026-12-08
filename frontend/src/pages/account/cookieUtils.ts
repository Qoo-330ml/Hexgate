/**
 * 账号页 cookie 相关的纯函数与工具（Emby 用户显示名、绑定归一化、缓存 key、扫码命名等）。
 */
import type { CookieEntry } from "@/lib/config"
import { humanUserName } from "@/lib/userDisplay"
import type { CookieType, EmbyUserAccount } from "./types"

export function resolveEmbyUserName(users: EmbyUserAccount[], userID: string | undefined, ...values: Array<string | undefined>) {
  const user = users.find(item => item.emby_user_id === userID)
  return humanUserName(userID, ...values, user?.display_name, user?.emby_user_name)
}

export function getBoundEmbyUsers(entry: CookieEntry) {
  if (entry.bound_emby_users?.length) {
    return entry.bound_emby_users.filter(user => user.id)
  }
  if (entry.emby_user_id) {
    return [{ id: entry.emby_user_id, name: humanUserName(entry.emby_user_id, entry.emby_user_name) }]
  }
  return []
}

export function getCookieOwner(entry: CookieEntry) {
  const id = entry.owner_emby_user_id || entry.emby_user_id || ""
  if (!id) return null
  return {
    id,
    name: humanUserName(id, entry.owner_emby_user_name, entry.emby_user_name),
  }
}

export function normalizeCookieBindings(entry: CookieEntry) {
  const seen = new Set<string>()
  const users = getBoundEmbyUsers(entry).filter(user => {
    if (!user.id || seen.has(user.id)) return false
    seen.add(user.id)
    return true
  })
  entry.bound_emby_users = users
  entry.emby_user_id = users[0]?.id || ""
  entry.emby_user_name = users[0]?.name || ""
  if (!entry.owner_emby_user_id && entry.emby_user_id) {
    entry.owner_emby_user_id = entry.emby_user_id
    entry.owner_emby_user_name = entry.emby_user_name
  }
  if (users.length === 0) {
    entry.personal_transfer_enabled = false
  }
}

export function getCookieInfoKey(type: CookieType, index: number) {
  return `${type}:${index}`
}

export function getCookieLabel(type: CookieType, index: number, entry: CookieEntry) {
  if (entry.name) return entry.name
  return type === "guest_cookies" ? `访客 #${index + 1}` : `Cookie #${index + 1}`
}

export function formatScannedCookieName(accountName: string | undefined, appName: string) {
  const cleanAccountName = accountName?.trim()
  const cleanAppName = appName.trim()
  if (cleanAccountName && cleanAppName) return `${cleanAccountName} ${cleanAppName}`
  return cleanAccountName || cleanAppName
}

export function removeCookieIndexedState<T>(state: Record<string, T>, type: CookieType, removedIndex: number): Record<string, T> {
  const next: Record<string, T> = {}
  const prefix = `${type}:`

  Object.entries(state).forEach(([key, value]) => {
    if (!key.startsWith(prefix)) {
      next[key] = value
      return
    }

    const index = Number(key.slice(prefix.length))
    if (!Number.isInteger(index)) {
      next[key] = value
      return
    }
    if (index < removedIndex) {
      next[key] = value
    } else if (index > removedIndex) {
      next[getCookieInfoKey(type, index - 1)] = value
    }
  })

  return next
}

/** 该 Emby 用户是否已绑定在其它访客 cookie 上 */
export function isEmbyUserBoundElsewhere(guestCookies: CookieEntry[], embyUserID: string, cookieIndex: number) {
  return guestCookies.some((entry, index) => (
    index !== cookieIndex && getBoundEmbyUsers(entry).some(user => user.id === embyUserID)
  ))
}
