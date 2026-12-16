/**
 * 账号页 cookie 相关的纯函数与工具（Emby 用户显示名、绑定归一化、缓存 key、
 * 115 UID 提取、单账号多端 Cookie 聚合与去重容量汇总）。
 */
import type { CookieEntry } from "@/lib/config"
import type { AccountInfoData } from "@/features/account/types"
import { humanUserName } from "../../lib/userDisplay.ts"
import type { CookieType, EmbyUserAccount } from "./types"

export const QR_APP_LABELS = [
  "QAndroid",
  "网页版",
  "115 iOS",
  "115 Android",
  "115 iPad",
  "TV",
  "微信小程序",
  "支付宝小程序",
  "iOS",
  "Android",
] as const

export interface IndexedCookieSlot {
  index: number
  entry: CookieEntry
}

export interface GuestAccountGroup {
  key: string
  uid: string
  primaryIndex: number
  indices: number[]
  slots: IndexedCookieSlot[]
}

export interface PoolCapacitySummary {
  totalBytes: number
  usedBytes: number
  freeBytes: number
  percent: number
  warningCount: number
  activeAccountCount: number
  onlineSlotCount: number
  totalSlotCount: number
  publicPoolCount: number
  boundEmbyUserCount: number
}

export function resolveEmbyUserName(users: EmbyUserAccount[], userID: string | undefined, ...values: Array<string | undefined>) {
  const user = users.find(item => item.emby_user_id === userID)
  return humanUserName(userID, ...values, user?.display_name, user?.emby_user_name)
}

export function getBoundEmbyUsers(entry: CookieEntry) {
  return (entry.bound_emby_users ?? []).filter(user => Boolean(user.id))
}

export function getCookieOwner(entry: CookieEntry) {
  const id = entry.owner_emby_user_id || ""
  if (!id) return null
  return {
    id,
    name: humanUserName(id, entry.owner_emby_user_name),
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

export function extract115UserID(cookie: string | undefined): string {
  if (!cookie) return ""
  const match = cookie.match(/(?:^|[;\s])UID=([0-9]+)(?:_|;|\s|$)/i)
  return match?.[1] ?? ""
}

export function inferCookieAppLabel(name: string | undefined, cookie?: string): string {
  const cleanName = (name || "").trim()
  if (cleanName) {
    const lower = cleanName.toLowerCase()
    for (const label of QR_APP_LABELS) {
      if (lower.includes(label.toLowerCase())) return label
    }
    if (lower.includes("web")) return "网页版"
    if (lower.includes("wechat")) return "微信小程序"
    if (lower.includes("alipay")) return "支付宝小程序"
    if (lower.includes("ipad")) return "115 iPad"
  }
  const uidSegment = cookie?.match(/(?:^|[;\s])UID=[0-9]+_([A-Za-z0-9]+)_/i)?.[1]?.toUpperCase()
  if (uidSegment) {
    if (uidSegment.startsWith("A1")) return "网页版"
    if (uidSegment.startsWith("D1")) return "115 iOS"
    if (uidSegment.startsWith("M1")) return "Android"
    if (uidSegment.startsWith("T1") || uidSegment.startsWith("H1")) return "TV"
  }
  return ""
}

export function maskCookiePreview(cookie: string | undefined): string {
  const trimmed = (cookie || "").trim()
  if (!trimmed) return "未填写 Cookie"
  const uidMatch = trimmed.match(/(?:^|[;\s])(UID=[^;\s]+)/i)
  if (uidMatch?.[1]) return `${uidMatch[1]} ···`
  return trimmed.length > 24 ? `${trimmed.slice(0, 24)}···` : trimmed
}

export function isSlotActive(entry: CookieEntry | undefined): boolean {
  return Boolean(entry && entry.enabled && entry.cookie?.trim())
}

/**
 * 将访客 Cookie 按 115 UID 聚合成「单账号多端 Cookie」分组。
 * - 拥有相同有效 115 UID 的条目合并为同一张小号卡（支持多端轮询）；
 * - 未填 Cookie 或无法解析 UID 的条目保留为独立卡片，避免误合并。
 */
export function groupGuestCookieEntries(entries: CookieEntry[]): GuestAccountGroup[] {
  const groups: GuestAccountGroup[] = []
  const byUID = new Map<string, GuestAccountGroup>()

  entries.forEach((entry, index) => {
    const uid = extract115UserID(entry.cookie)
    if (uid) {
      const existing = byUID.get(uid)
      if (existing) {
        existing.indices.push(index)
        existing.slots.push({ index, entry })
        return
      }
      const group: GuestAccountGroup = {
        key: `uid:${uid}`,
        uid,
        primaryIndex: index,
        indices: [index],
        slots: [{ index, entry }],
      }
      byUID.set(uid, group)
      groups.push(group)
      return
    }

    groups.push({
      key: `idx:${index}`,
      uid: "",
      primaryIndex: index,
      indices: [index],
      slots: [{ index, entry }],
    })
  })

  return groups
}

export function resolveAccountInfoForIndices(
  type: CookieType,
  indices: number[],
  cookieAccountInfos: Record<string, AccountInfoData>,
): AccountInfoData | null {
  for (const idx of indices) {
    const info = cookieAccountInfos[getCookieInfoKey(type, idx)]
    if (info) return info
  }
  return null
}

/**
 * 按独立 115 账号去重汇总号池容量，避免同账号多条 Cookie 重复计算 TB。
 */
export function summarize115PoolCapacity(
  mainCookies: CookieEntry[],
  guestGroups: GuestAccountGroup[],
  cookieAccountInfos: Record<string, AccountInfoData>,
): PoolCapacitySummary {
  let totalBytes = 0
  let usedBytes = 0
  let warningCount = 0
  let activeAccountCount = 0

  const mainOnline = mainCookies.filter(isSlotActive).length
  const mainIndices = mainCookies.map((_, i) => i)
  const mainInfo = resolveAccountInfoForIndices("main_cookies", mainIndices, cookieAccountInfos)
  if (mainOnline > 0) {
    activeAccountCount += 1
    if (mainInfo && mainInfo.total_size > 0) {
      totalBytes += mainInfo.total_size
      usedBytes += mainInfo.used_size
      if ((mainInfo.used_size / mainInfo.total_size) * 100 >= 85) warningCount += 1
    }
  }

  let guestOnlineSlots = 0
  let guestTotalSlots = 0
  let publicPoolCount = 0
  const boundUserIDs = new Set<string>()

  for (const group of guestGroups) {
    guestTotalSlots += group.slots.length
    const online = group.slots.filter(s => isSlotActive(s.entry)).length
    guestOnlineSlots += online

    const primary = group.slots[0]?.entry
    if (primary) {
      getBoundEmbyUsers(primary).forEach(u => boundUserIDs.add(u.id))
    }

    if (online > 0) {
      activeAccountCount += 1
      if (group.slots.some(s => Boolean(s.entry.load_balance_enabled))) {
        publicPoolCount += 1
      }
      const info = resolveAccountInfoForIndices("guest_cookies", group.indices, cookieAccountInfos)
      if (info && info.total_size > 0) {
        totalBytes += info.total_size
        usedBytes += info.used_size
        if ((info.used_size / info.total_size) * 100 >= 85) warningCount += 1
      }
    }
  }

  const freeBytes = Math.max(totalBytes - usedBytes, 0)
  const percent = totalBytes > 0 ? Math.min((usedBytes / totalBytes) * 100, 100) : 0

  return {
    totalBytes,
    usedBytes,
    freeBytes,
    percent,
    warningCount,
    activeAccountCount,
    onlineSlotCount: mainOnline + guestOnlineSlots,
    totalSlotCount: mainCookies.length + guestTotalSlots,
    publicPoolCount,
    boundEmbyUserCount: boundUserIDs.size,
  }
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

/** 该 Emby 用户是否已绑定在其它访客账号（排除同账号的多条 Cookie）上 */
export function isEmbyUserBoundElsewhere(
  guestCookies: CookieEntry[],
  embyUserID: string,
  excludedIndices: number | number[],
) {
  const excluded = new Set(Array.isArray(excludedIndices) ? excludedIndices : [excludedIndices])
  return guestCookies.some((entry, index) => (
    !excluded.has(index) && getBoundEmbyUsers(entry).some(user => user.id === embyUserID)
  ))
}
