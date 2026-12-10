export interface LogEntry {
  id?: number
  time: string
  level: string
  category: string
  message: string
  metadata?: string
}

export interface LogResponse {
  entries: LogEntry[]
  total: number
  page: number
  total_pages: number
  latest_id?: number
  truncated?: boolean
  level_counts?: Record<string, number>
}

export type LogSortOrder = "newest" | "oldest"
export type LogDensity = "compact" | "comfortable"

export interface StructuredField {
  key: string
  label: string
  value: string
}

export interface ParsedLogMessage {
  summary: string
  fields: StructuredField[]
  inlineFields: StructuredField[]
  raw: string
}

export const LOG_PAGE_SIZE = 50
export const DEFAULT_LOG_SEARCH_DAYS = "7"

export const LOG_SEARCH_WINDOWS = [
  { value: "1", label: "近 1 天" },
  { value: "7", label: "近 7 天" },
  { value: "30", label: "近 30 天" },
] as const

export const categoryConfig: Record<string, { label: string; color: string }> = {
  system: { label: "系统", color: "bg-info/12 text-info border-info/20" },
  "115": { label: "115", color: "bg-rose-500/12 text-rose-500 border-rose-500/20" },
  playback: { label: "播放", color: "bg-purple-500/12 text-purple-500 border-purple-500/20" },
  strm: { label: "STRM", color: "bg-slate-500/12 text-foreground/85 border-border" },
  organizer: { label: "整理", color: "bg-violet-500/12 text-violet-500 border-violet-500/20" },
  subscription: { label: "订阅", color: "bg-teal-500/12 text-teal-500 border-teal-500/20" },
  emby: { label: "Emby", color: "bg-emerald-500/12 text-emerald-500 border-emerald-500/20" },
  upload: { label: "上传", color: "bg-cyan-500/12 text-cyan-500 border-cyan-500/20" },
  download: { label: "下载", color: "bg-green-500/12 text-green-500 border-green-500/20" },
  file: { label: "文件", color: "bg-amber-500/12 text-amber-500 border-amber-500/20" },
  ban: { label: "风控", color: "bg-red-500/12 text-red-500 border-red-500/20" },
  user: { label: "用户", color: "bg-sky-500/12 text-sky-500 border-sky-500/20" },
  wechatwork: { label: "企微", color: "bg-blue-500/12 text-blue-500 border-blue-500/20" },
  hexpool: { label: "HexPool", color: "bg-indigo-500/12 text-indigo-500 border-indigo-500/20" },
  caddy: { label: "Caddy", color: "bg-lime-500/12 text-lime-600 dark:text-lime-400 border-lime-500/20" },
  cron: { label: "定时", color: "bg-pink-500/12 text-pink-500 border-pink-500/20" },
  proxy: { label: "代理", color: "bg-fuchsia-500/12 text-fuchsia-500 border-fuchsia-500/20" },
  other: { label: "其他", color: "bg-muted/70 text-muted-foreground border-border" },
}

const fallbackCategoryColors = [
  "bg-violet-500/12 text-violet-500 border-violet-500/20",
  "bg-sky-500/12 text-sky-500 border-sky-500/20",
  "bg-teal-500/12 text-teal-500 border-teal-500/20",
  "bg-amber-500/12 text-amber-500 border-amber-500/20",
  "bg-rose-500/12 text-rose-500 border-rose-500/20",
  "bg-indigo-500/12 text-indigo-500 border-indigo-500/20",
]

export function normalizeLogLevel(level: string): "info" | "success" | "warn" | "error" {
  switch ((level || "").trim().toLowerCase()) {
    case "warning":
    case "warn":
      return "warn"
    case "error":
    case "err":
      return "error"
    case "success":
    case "ok":
      return "success"
    default:
      return "info"
  }
}

export function normalizeCategory(cat: string): string {
  const key = (cat || "").trim().toLowerCase()
  return key || "other"
}

export function getCategoryStyle(cat: string): { key: string; label: string; color: string } {
  const normalized = normalizeCategory(cat)
  if (categoryConfig[normalized]) {
    return { key: normalized, ...categoryConfig[normalized] }
  }
  let hash = 0
  for (let i = 0; i < normalized.length; i++) {
    hash = ((hash << 5) - hash + normalized.charCodeAt(i)) | 0
  }
  return {
    key: normalized,
    label: normalized,
    color: fallbackCategoryColors[Math.abs(hash) % fallbackCategoryColors.length],
  }
}

const hiddenStructuredKeys = new Set(["用户ID"])

const fieldPriority: Record<string, number> = {
  "错误": 1,
  "原因": 1,
  "问题": 1,
  "资源": 2,
  "文件": 2,
  "目录": 2,
  "用户": 3,
  "Emby用户": 3,
  "用户组": 3,
  "企微用户": 3,
  "账号": 4,
  "115账号": 4,
  "存储账号": 4,
  "用户名": 4,
  "驱动": 5,
  "应用": 5,
  "任务": 6,
  "整理任务": 6,
  "STRM任务": 6,
  "记录": 6,
  "流水线": 6,
  "阶段": 7,
  "方向": 7,
  "方式": 7,
  "模式": 7,
  "结果": 8,
  "进度": 8,
  "时长": 9,
  "耗时": 9,
  "会话": 10,
  "计划": 10,
  "数量": 11,
  "IP": 11,
  "位置": 12,
  "设备": 13,
  "客户端": 14,
  "成功": 15,
  "失败": 16,
  "路径": 30,
  "原路径": 30,
  "新路径": 31,
  "源文件": 30,
  "目标文件": 31,
  "来源": 31,
  "目标": 32,
  "保存目录": 32,
  "本地": 32,
  "远程": 33,
  "输出": 34,
  "STRM": 35,
}

const fieldLabelMap: Record<string, string> = {
  "Emby用户": "用户",
  "115账号": "账号",
  "存储账号": "账号",
  "file_id": "文件ID",
  "item": "媒体ID",
  "Session": "会话ID",
}

function fieldOrderRank(key: string): number {
  return fieldPriority[key] ?? 20
}

export function parseLogMessage(message: string): ParsedLogMessage {
  const raw = (message || "").trim()
  if (!raw.includes(" | ")) {
    return { summary: raw, fields: [], inlineFields: [], raw }
  }

  const parts = raw.split(" | ").map(p => p.trim()).filter(Boolean)
  if (parts.length < 2) {
    return { summary: raw, fields: [], inlineFields: [], raw }
  }

  const summary = parts[0]
  const fields: StructuredField[] = []
  let extraIdx = 0

  for (let i = 1; i < parts.length; i++) {
    const seg = parts[i]
    const eqIdx = seg.indexOf("=")
    if (eqIdx > 0) {
      const key = seg.slice(0, eqIdx).trim()
      const value = seg.slice(eqIdx + 1).trim()
      if (!key || !value) continue
      if (hiddenStructuredKeys.has(key)) continue
      fields.push({
        key,
        label: fieldLabelMap[key] || key,
        value,
      })
    } else {
      // 兼容历史上缺少 key= 的片段，避免整条结构化解析失败
      extraIdx += 1
      fields.push({
        key: extraIdx === 1 ? "详情" : `详情${extraIdx}`,
        label: extraIdx === 1 ? "详情" : `详情${extraIdx}`,
        value: seg,
      })
    }
  }

  const ordered = [...fields].sort((a, b) => fieldOrderRank(a.key) - fieldOrderRank(b.key))
  // 行内最多显示 3 个高优关键字段，避免单行变成一堆杂乱气泡；完整字段在展开详情里查看
  const inlineFields = ordered.slice(0, 3)

  return {
    summary,
    fields: ordered,
    inlineFields,
    raw,
  }
}

function pad2(n: number): string {
  return n < 10 ? `0${n}` : String(n)
}

export function formatLogTimestamp(timeStr: string, now: Date = new Date()): string {
  const t = new Date(timeStr)
  if (Number.isNaN(t.getTime())) return timeStr
  const hhmmss = `${pad2(t.getHours())}:${pad2(t.getMinutes())}:${pad2(t.getSeconds())}`
  const sameYear = t.getFullYear() === now.getFullYear()
  const sameDay = sameYear && t.getMonth() === now.getMonth() && t.getDate() === now.getDate()
  if (sameDay) {
    return hhmmss
  }
  const mmdd = `${pad2(t.getMonth() + 1)}-${pad2(t.getDate())}`
  if (sameYear) {
    return `${mmdd} ${hhmmss}`
  }
  return `${t.getFullYear()}-${mmdd} ${hhmmss}`
}

export function formatFullTimestamp(timeStr: string): string {
  const t = new Date(timeStr)
  if (Number.isNaN(t.getTime())) return timeStr
  return `${t.getFullYear()}-${pad2(t.getMonth() + 1)}-${pad2(t.getDate())} ${pad2(t.getHours())}:${pad2(t.getMinutes())}:${pad2(t.getSeconds())}`
}

export function formatRelativeTime(timeStr: string, now: Date = new Date()): string {
  const t = new Date(timeStr)
  if (Number.isNaN(t.getTime())) return ""
  const diff = Math.floor((now.getTime() - t.getTime()) / 1000)
  if (diff < 0) return "刚刚"
  if (diff < 5) return "刚刚"
  if (diff < 60) return `${diff} 秒前`
  if (diff < 3600) return `${Math.floor(diff / 60)} 分钟前`
  if (diff < 86400) return `${Math.floor(diff / 3600)} 小时前`
  const days = Math.floor(diff / 86400)
  if (days < 30) return `${days} 天前`
  return `${t.getFullYear()}-${pad2(t.getMonth() + 1)}-${pad2(t.getDate())}`
}

export function formatEntryForCopy(entry: LogEntry): string {
  const ts = formatFullTimestamp(entry.time)
  const lvl = normalizeLogLevel(entry.level).toUpperCase()
  const cat = entry.category || "system"
  let text = `[${ts}] [${lvl}] [${cat}] ${entry.message}`
  const prettyMeta = formatLogMetadata(entry.metadata)
  if (prettyMeta) {
    text += `\n${prettyMeta}`
  }
  return text
}

export function formatLogMetadata(metadata?: string): string {
  const raw = (metadata || "").trim()
  if (!raw || raw === "{}" || raw === "null") return ""
  try {
    const parsed = JSON.parse(raw)
    return JSON.stringify(parsed, null, 2)
  } catch {
    return raw
  }
}

export interface HighlightSegment {
  text: string
  match: boolean
}

export function splitHighlightSegments(text: string, query: string): HighlightSegment[] {
  const needle = (query || "").trim()
  if (!needle || !text) {
    return [{ text, match: false }]
  }
  const lowerText = text.toLowerCase()
  const lowerNeedle = needle.toLowerCase()
  const segments: HighlightSegment[] = []
  let cursor = 0
  while (cursor < text.length) {
    const idx = lowerText.indexOf(lowerNeedle, cursor)
    if (idx === -1) {
      segments.push({ text: text.slice(cursor), match: false })
      break
    }
    if (idx > cursor) {
      segments.push({ text: text.slice(cursor, idx), match: false })
    }
    segments.push({ text: text.slice(idx, idx + needle.length), match: true })
    cursor = idx + needle.length
  }
  return segments.length > 0 ? segments : [{ text, match: false }]
}

export function orderEntriesForDisplay(entries: LogEntry[], order: LogSortOrder): LogEntry[] {
  if (order === "oldest") {
    return [...entries].reverse()
  }
  return entries
}

export function sameLogEntries(a: LogEntry[], b: LogEntry[]): boolean {
  if (a.length !== b.length) return false
  for (let i = 0; i < a.length; i++) {
    if (
      a[i].id !== b[i].id ||
      a[i].time !== b[i].time ||
      a[i].level !== b[i].level ||
      a[i].category !== b[i].category ||
      a[i].message !== b[i].message ||
      a[i].metadata !== b[i].metadata
    ) {
      return false
    }
  }
  return true
}

export function logFilterKey(
  level: string,
  category: string,
  search: string,
  page: number,
  paused: boolean,
  searchDays: string,
): string {
  return [level, category, search, String(page), paused ? "1" : "0", searchDays].join("\u0000")
}
