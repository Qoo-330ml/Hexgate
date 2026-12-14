import type { QualitySnapshot, SmartPolicy } from "./types"

export const DEFAULT_DELIVERY_ORDER = [
  "pinned_share",
  "cloud_share",
  "hexpool_rapid",
  "cloud_offline",
  "pt_upload",
]

export const DEFAULT_SMART_POLICY: SmartPolicy = {
  target_resolution: "2160p",
  target_source: "web-dl",
  strict_resolution: false,
  allow_upgrade: true,
  watchable_languages: ["zh"],
  movie_wait_hours: 12,
  episode_wait_hours: 4,
  exclude_dv_p5: true,
}

export const DELIVERY_LABELS: Record<string, string> = {
  pinned_share: "L1 分享追更",
  cloud_share: "L2 云分享直存",
  hexpool_rapid: "L3 HexPool 秒传",
  cloud_offline: "L4 云离线",
  pt_upload: "L5 PT 暂存入云",
}

export const TMDB_IMAGE_BASE = "https://image.tmdb.org/t/p/w342"

export const COUNTRY_PRESETS = [
  { value: "CN", label: "中国大陆 (CN)" },
  { value: "HK", label: "中国香港 (HK)" },
  { value: "TW", label: "中国台湾 (TW)" },
  { value: "JP", label: "日本 (JP)" },
  { value: "KR", label: "韩国 (KR)" },
  { value: "US", label: "美国 (US)" },
  { value: "GB", label: "英国 (GB)" },
]

export const GENRE_PRESETS = [
  { value: 16, label: "动画" },
  { value: 18, label: "剧情" },
  { value: 10765, label: "科幻奇幻" },
  { value: 878, label: "科幻(影)" },
  { value: 9648, label: "悬疑" },
  { value: 35, label: "喜剧" },
  { value: 28, label: "动作" },
  { value: 99, label: "纪录片" },
]

export const RESOLUTION_PRESETS = ["2160p", "1080p", "720p"]
export const HDR_PRESETS = ["HDR10", "DV", "HDR10+", "HLG", "SDR"]
export const LANGUAGE_PRESETS = [
  { value: "zh", label: "中文 (zh)" },
  { value: "en", label: "英文 (en)" },
  { value: "ja", label: "日语 (ja)" },
  { value: "ko", label: "韩语 (ko)" },
]

export function parseWaitHoursInput(raw: string): number {
  if (raw.trim() === "") return 0
  const n = Math.floor(Number(raw))
  return Number.isFinite(n) && n >= 0 ? n : 0
}

export function formatCountdown(iso?: string): string {
  if (!iso) return ""
  const target = new Date(iso).getTime()
  if (Number.isNaN(target)) return ""
  const diffMin = Math.round((target - Date.now()) / 60000)
  const clock = new Date(target).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })
  if (diffMin <= 0) return `即将触发 (${clock})`
  if (diffMin < 60) return `约 ${diffMin} 分钟后 (${clock})`
  const h = Math.floor(diffMin / 60)
  const m = diffMin % 60
  return `约 ${h}h${m > 0 ? `${m}m` : ""} 后 (${clock})`
}

export function formatQualitySummary(q?: QualitySnapshot): string {
  if (!q) return ""
  const parts = [
    q.resolution,
    q.source_tier?.toUpperCase(),
    q.hdr && q.hdr.length > 0 ? q.hdr.join("/") : undefined,
    q.video_codec,
    q.release_group ? `-${q.release_group}` : undefined,
  ].filter(Boolean)
  return parts.join(" · ")
}

export function subscriptionStatusMeta(status: string): { label: string; dotClass: string; ambientClass: string } {
  switch (status) {
    case "active":
      return {
        label: "追更中",
        dotClass: "bg-emerald-400",
        ambientClass: "from-emerald-500/[0.06] via-transparent to-transparent",
      }
    case "paused":
      return {
        label: "已暂停",
        dotClass: "bg-zinc-400",
        ambientClass: "from-zinc-500/[0.06] via-transparent to-transparent",
      }
    case "completed":
      return {
        label: "已收齐",
        dotClass: "bg-sky-400",
        ambientClass: "from-sky-500/[0.07] via-transparent to-transparent",
      }
    default:
      return {
        label: status,
        dotClass: "bg-primary",
        ambientClass: "from-primary/[0.06] via-transparent to-transparent",
      }
  }
}

export function wantedCellClass(status: string, inScope: boolean): string {
  if (!inScope) return "bg-muted/40 text-muted-foreground/60 border-border/50"
  switch (status) {
    case "fulfilled":
      return "bg-emerald-500/20 text-emerald-700 dark:text-emerald-300 border-emerald-500/40"
    case "waiting":
    case "awaiting_subtitles":
      return "bg-amber-500/20 text-amber-700 dark:text-amber-300 border-amber-500/40"
    case "grabbed":
    case "downloading":
    case "uploading":
    case "organizing":
      return "bg-sky-500/20 text-sky-700 dark:text-sky-300 border-sky-500/40"
    case "failed":
      return "bg-rose-500/20 text-rose-700 dark:text-rose-300 border-rose-500/40"
    default:
      return "bg-secondary/60 text-foreground border-border"
  }
}

export function wantedStatusMeta(status: string, inScope: boolean): {
  label: string
  variant: "success" | "warning" | "blue" | "destructive" | "default" | "outline"
} {
  if (!inScope) return { label: "未追踪范围", variant: "outline" }
  switch (status) {
    case "fulfilled":
      return { label: "已入库", variant: "success" }
    case "waiting":
      return { label: "等待最优源", variant: "warning" }
    case "awaiting_subtitles":
      return { label: "防生肉等字幕", variant: "warning" }
    case "grabbed":
      return { label: "已命中待调度", variant: "blue" }
    case "downloading":
      return { label: "下载中", variant: "blue" }
    case "uploading":
      return { label: "上传入云中", variant: "blue" }
    case "organizing":
      return { label: "整理生成 STRM", variant: "blue" }
    case "failed":
      return { label: "抓取失败", variant: "destructive" }
    case "wanted":
      return { label: "缺集待抓", variant: "default" }
    default:
      return { label: status, variant: "outline" }
  }
}

export function moveOrderStep(order: string[], index: number, delta: -1 | 1): string[] {
  const nextIdx = index + delta
  if (nextIdx < 0 || nextIdx >= order.length) return order
  const copy = [...order]
  const [item] = copy.splice(index, 1)
  copy.splice(nextIdx, 0, item)
  return copy
}
