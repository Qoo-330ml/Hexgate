import { useCallback, useState, memo } from "react"
import { Link } from "react-router-dom"
import {
  ArrowRight,
  CalendarClock,
  ChevronRight,
  Cloud,
  CreditCard,
  Download,
  Film,
  Play,
  ScrollText,
  ShieldAlert,
  Tv,
  Workflow,
} from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { EmptyState } from "@/components/ui/empty-state"
import { Skeleton } from "@/components/ui/skeleton"
import { useToast } from "@/lib/toast"
import { apiFetch } from "@/lib/utils"
import { usePolling } from "@/lib/usePolling"
import { useServerEvent } from "@/lib/sse"
import { humanUserName } from "@/lib/userDisplay"
import { SystemResourceCards } from "@/components/dashboard/SystemResourceCards"
import {
  aggregatePlaybackCountsByDate,
  buildPlaybackHeatmapWeek,
  formatPlaybackHeatmapWeekLabel,
  takeRecentPlaybackHeatmapWeeks,
} from "./dashboardHeatmap"

interface Status {
  caddy: string
  strm_running: boolean
}

interface EmbyStats {
  available: boolean
  movies: number
  series: number
  users: number
  seven_days_added: number
}

interface EmbyMonitorSession {
  session_id: string
  user_id: string
  user_name: string
  ip: string
  ip_type: string
  network: string
  location: string
  device: string
  client: string
  media: string
  driver: string
  poster_url: string
  position_ticks: number
  runtime_ticks: number
  progress_percent: number
  started_at: string
}

interface EmbyMonitorStatus {
  enabled: boolean
  running: boolean
  emby_configured: boolean
  sessions: EmbyMonitorSession[]
}

interface ScheduledTask {
  id: number
  name: string
  next_at: string
}

interface PlaybackHeatmapPoint {
  date: string
  hour: number
  count: number
}

interface PlaybackHeatmapWeek {
  start_date: string
  end_date: string
}

interface PlaybackHeatmapData {
  points: PlaybackHeatmapPoint[]
  weeks: PlaybackHeatmapWeek[]
  total: number
  max_count: number
}

const overviewPollIntervalMs = 30000

function formatStartedAt(value: string) {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return "-"
  return date.toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit" })
}

function formatNextRunTime(value: string) {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return "-"
  return date.toLocaleString("zh-CN", {
    month: "2-digit",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
  })
}

function normalizePlaybackHeatmap(value: unknown): PlaybackHeatmapData {
  if (!value || typeof value !== "object") {
    return { points: [], weeks: [], total: 0, max_count: 0 }
  }
  const data = value as Partial<PlaybackHeatmapData>
  return {
    points: Array.isArray(data.points)
      ? data.points
          .map(point => ({
            date: String(point.date || ""),
            hour: Number(point.hour || 0),
            count: Number(point.count || 0),
          }))
          .filter(point => point.date)
      : [],
    weeks: Array.isArray(data.weeks)
      ? data.weeks
          .map(week => ({
            start_date: String(week.start_date || ""),
            end_date: String(week.end_date || ""),
          }))
          .filter(week => week.start_date && week.end_date)
      : [],
    total: Number(data.total || 0),
    max_count: Number(data.max_count || 0),
  }
}

const PlaybackHeatmapPanel = memo(function PlaybackHeatmapPanel({
  data,
  loading,
}: {
  data: PlaybackHeatmapData | null
  loading: boolean
}) {
  const weekdays = ["一", "二", "三", "四", "五", "六", "日"]
  const weeks = takeRecentPlaybackHeatmapWeeks(data?.weeks ?? [])
  const dailyCounts = aggregatePlaybackCountsByDate(data?.points ?? [])
  const weekColumns = weeks.map(week => buildPlaybackHeatmapWeek(week, dailyCounts))
  const cells = Array.from({ length: 7 }, (_, dayIndex) => weekColumns.flatMap(column => [column[dayIndex]]))
  const dailyTotal = weekColumns.flat().reduce((sum, day) => sum + day.count, 0)
  const maxCount = Math.max(0, ...weekColumns.flat().map(day => day.count))
  const todayKey = new Date().toLocaleDateString("sv-SE")
  const gridTemplateColumns = `repeat(${Math.max(weeks.length, 1)}, minmax(0, 1fr))`

  const heatBg = (count: number) => {
    if (count <= 0 || maxCount <= 0) return "var(--hg-heat-0)"
    const ratio = count / maxCount
    if (ratio >= 0.75) return "var(--hg-heat-4)"
    if (ratio >= 0.5) return "var(--hg-heat-3)"
    if (ratio >= 0.25) return "var(--hg-heat-2)"
    return "var(--hg-heat-1)"
  }

  return (
    <section className="space-y-3">
      <div className="flex items-baseline justify-between gap-3">
        <h2 className="hg-section-title">近 {weeks.length || 12} 周播放热力</h2>
        <span className="text-[12.5px] font-medium text-muted-foreground tabular-nums">
          {loading ? "读取中..." : `总计 ${dailyTotal} 次`}
        </span>
      </div>
      <div className="rounded-[14px] border border-border bg-card p-4 sm:p-5">
        {loading ? (
          <div className="space-y-2">
            {Array.from({ length: 5 }).map((_, i) => (
              <Skeleton key={i} className="h-3.5 w-full" />
            ))}
          </div>
        ) : weeks.length ? (
          <div className="space-y-3">
            <div className="overflow-x-auto no-scrollbar pb-1">
              <div
                className="grid min-w-[290px] grid-cols-[1.15rem_minmax(0,1fr)] grid-rows-[1rem_auto] gap-x-1.5 gap-y-1.5 sm:min-w-[360px] sm:grid-cols-[1.25rem_minmax(0,1fr)] sm:gap-x-2"
                role="img"
                aria-label="近十二周每日播放次数"
              >
                <div />
                <div className="grid gap-1 font-mono text-[10px] text-muted-foreground" style={{ gridTemplateColumns }}>
                  {weeks.map((week, idx) => (
                    <div key={week.start_date} className="overflow-visible whitespace-nowrap text-center">
                      <span className={idx % 2 === 0 ? "inline" : "hidden sm:inline"}>
                        {formatPlaybackHeatmapWeekLabel(week.start_date)}
                      </span>
                    </div>
                  ))}
                </div>
                <div className="grid grid-rows-7 gap-1 text-[10px] leading-3 text-muted-foreground">
                  {weekdays.map(day => (
                    <div key={day} className="flex h-3.5 items-center">
                      {day}
                    </div>
                  ))}
                </div>
                <div className="grid grid-rows-7 gap-1" style={{ gridTemplateColumns }}>
                  {cells.flatMap(row =>
                    row.map(day => (
                      <div
                        key={day.date}
                        style={{ backgroundColor: heatBg(day.count) }}
                        className={`h-3.5 w-full rounded-[3.5px] transition-transform hover:scale-110 ${
                          day.date === todayKey ? "ring-1.5 ring-primary ring-offset-1 ring-offset-card" : ""
                        }`}
                        title={`${day.date}：${day.count} 次播放`}
                      />
                    ))
                  )}
                </div>
              </div>
            </div>
            <div className="flex flex-wrap items-center justify-between gap-2 text-[11px] text-muted-foreground">
              <span className="font-mono">
                {weeks[0].start_date} → {weeks[weeks.length - 1].end_date}
              </span>
              <div className="flex items-center gap-1">
                <span>少</span>
                {["var(--hg-heat-0)", "var(--hg-heat-1)", "var(--hg-heat-2)", "var(--hg-heat-3)", "var(--hg-heat-4)"].map(color => (
                  <span key={color} style={{ backgroundColor: color }} className="h-2.5 w-2.5 rounded-[3px]" />
                ))}
                <span>多</span>
              </div>
            </div>
          </div>
        ) : (
          <EmptyState title="暂无播放热力数据" className="border-0 bg-transparent py-6" />
        )}
      </div>
    </section>
  )
})

export default function DashboardPage() {
  const { toast } = useToast()
  const [status, setStatus] = useState<Status | null>(null)
  const [embyStats, setEmbyStats] = useState<EmbyStats | null>(null)
  const [embyMonitor, setEmbyMonitor] = useState<EmbyMonitorStatus | null>(null)
  const [scheduledTasks, setScheduledTasks] = useState<ScheduledTask[]>([])
  const [playbackHeatmap, setPlaybackHeatmap] = useState<PlaybackHeatmapData | null>(null)
  const [embyLoading, setEmbyLoading] = useState(true)
  const [embyMonitorLoading, setEmbyMonitorLoading] = useState(true)
  const [scheduledTasksLoading, setScheduledTasksLoading] = useState(true)
  const [playbackHeatmapLoading, setPlaybackHeatmapLoading] = useState(true)
  const [runningScheduledTaskID, setRunningScheduledTaskID] = useState<number | null>(null)

  const fetchDashboardOverview = useCallback(() => {
    return apiFetch("/api/dashboard/overview?scope=panels")
      .then(async r => {
        if (!r.ok) return null
        return r.json()
      })
      .then(data => {
        if (!data) return
        setStatus(data.status || null)
        setEmbyStats(data.emby_stats || { available: false, movies: 0, series: 0, users: 0, seven_days_added: 0 })
        setEmbyMonitor(data.emby_monitor || { enabled: false, running: false, emby_configured: false, sessions: [] })
        setScheduledTasks(Array.isArray(data.scheduled_tasks) ? data.scheduled_tasks : [])
        setPlaybackHeatmap(normalizePlaybackHeatmap(data.playback_heatmap || {}))
      })
      .catch(() => undefined)
      .finally(() => {
        setEmbyLoading(false)
        setEmbyMonitorLoading(false)
        setScheduledTasksLoading(false)
        setPlaybackHeatmapLoading(false)
      })
  }, [])

  const fetchScheduledTasks = useCallback(() => {
    apiFetch("/api/tasks/scheduler")
      .then(async r => {
        if (!r.ok) throw new Error(`HTTP ${r.status}`)
        return r.json()
      })
      .then(data => setScheduledTasks(Array.isArray(data.tasks) ? data.tasks : []))
      .catch(err => {
        console.error("Failed to fetch scheduled tasks:", err)
      })
      .finally(() => setScheduledTasksLoading(false))
  }, [])

  const runScheduledTask = useCallback(async (task: ScheduledTask) => {
    setRunningScheduledTaskID(task.id)
    try {
      const res = await apiFetch(`/api/tasks/scheduler/${task.id}/run`, { method: "POST" })
      if (!res.ok) {
        const data = await res.json().catch(() => ({}))
        throw new Error(data.error || "任务触发失败")
      }
      toast({ text: `已触发：${task.name}`, variant: "success" })
      fetchScheduledTasks()
    } catch (error) {
      toast({ text: error instanceof Error ? error.message : "任务触发失败", variant: "error" })
    } finally {
      setRunningScheduledTaskID(null)
    }
  }, [fetchScheduledTasks, toast])

  usePolling(fetchDashboardOverview, overviewPollIntervalMs)
  useServerEvent(["dashboard", "playback", "emby", "strm", "config"], () => {
    void fetchDashboardOverview()
  })

  const caddyRunning = status?.caddy === "running" || status?.caddy === "ok"
  const sessions = embyMonitor?.sessions ?? []
  const userNetworks = new Map<string, Set<string>>()
  for (const session of sessions) {
    const key = session.user_id || session.user_name
    if (!key) continue
    if (!userNetworks.has(key)) userNetworks.set(key, new Set())
    if (session.network || session.ip) userNetworks.get(key)?.add(session.network || session.ip)
  }

  return (
    <div className="space-y-6">
      {/* Apple Podcasts Editorial Page Header */}
      <div className="flex flex-wrap items-end justify-between gap-x-4 gap-y-2">
        <h1 className="hg-page-title">主页</h1>
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-[12.5px] text-muted-foreground">
          <Link
            to="/settings/general"
            className="inline-flex items-center gap-1.5 transition-colors hover:text-foreground"
          >
            <span className={`h-2 w-2 shrink-0 rounded-full ${caddyRunning ? "bg-success" : "bg-destructive"}`} />
            <span>Caddy</span>
            <span className="font-medium text-foreground">{status?.caddy || "检测中"}</span>
          </Link>
          <Link
            to="/emby"
            className="inline-flex items-center gap-1.5 transition-colors hover:text-foreground"
          >
            <span className={`h-2 w-2 shrink-0 rounded-full ${embyStats?.available ? "bg-success" : "bg-muted-foreground/50"}`} />
            <span>Emby</span>
            <span className="font-medium text-foreground">{embyStats?.available ? "在线" : "未连接"}</span>
          </Link>
        </div>
      </div>

      {/* Editorial Media Library Summary Strip */}
      <div className="hg-grid-matrix grid-cols-2 lg:grid-cols-4">
        {[
          { label: "电影", value: embyStats?.available ? embyStats.movies.toLocaleString() : "-", unit: "部" },
          { label: "剧集", value: embyStats?.available ? embyStats.series.toLocaleString() : "-", unit: "部" },
          { label: "Emby 用户", value: embyStats?.available ? embyStats.users.toLocaleString() : "-", unit: "位" },
          { label: "近 7 日入库", value: embyStats ? String(embyStats.seven_days_added || 0) : "-", unit: "集" },
        ].map(item => (
          <div key={item.label} className="flex flex-col justify-between gap-1.5 px-4 py-3.5 sm:px-5 sm:py-4">
            <span className="text-[12px] font-medium text-muted-foreground">{item.label}</span>
            {embyLoading ? (
              <Skeleton className="h-7 w-16" />
            ) : (
              <div className="flex items-baseline gap-1 tabular-nums">
                <span className="text-[24px] sm:text-[28px] font-bold leading-none tracking-[-0.03em] text-foreground">
                  {item.value}
                </span>
                <span className="text-[12px] text-muted-foreground">{item.unit}</span>
              </div>
            )}
          </div>
        ))}
      </div>

      {/* Section 1: Now Playing — 2:3 Poster Spotlight Cards (Apple Podcasts Up Next) */}
      <section className="space-y-3.5">
        <div className="hg-section-head">
          <div className="flex items-center gap-2.5">
            <h2 className="hg-section-title">正在播放</h2>
            {sessions.length > 0 && (
              <span className="inline-flex items-center gap-1.5 rounded-full bg-primary/10 px-2.5 py-0.5 text-[11.5px] font-semibold text-primary tabular-nums">
                <span className="h-1.5 w-1.5 rounded-full bg-primary animate-pulse" />
                {sessions.length} 路活跃
              </span>
            )}
          </div>
          <Link to="/emby" className="inline-flex items-center gap-1 text-[13px] font-medium text-primary hover:underline">
            查看全部 <ArrowRight className="h-3.5 w-3.5" />
          </Link>
        </div>

        {embyMonitorLoading ? (
          <div className="grid grid-cols-1 gap-3.5 md:grid-cols-2">
            <Skeleton className="h-[118px] w-full rounded-[14px]" />
            <Skeleton className="h-[118px] w-full rounded-[14px]" />
          </div>
        ) : !embyMonitor?.emby_configured ? (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-[14px] border border-border bg-card px-4 py-3.5 text-[13px] text-muted-foreground">
            <span>尚未配置 Emby 服务器，接入后这里将展示实时播放海报与进度。</span>
            <Link to="/settings/emby" className="shrink-0 font-medium text-primary hover:underline">
              前往配置
            </Link>
          </div>
        ) : !embyMonitor.enabled ? (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-[14px] border border-border bg-card px-4 py-3.5 text-[13px] text-muted-foreground">
            <span>播放会话监控未启用</span>
            <Link to="/settings/emby" className="shrink-0 font-medium text-primary hover:underline">
              开启监控
            </Link>
          </div>
        ) : sessions.length === 0 ? (
          <div className="flex items-center gap-2.5 rounded-[14px] border border-border bg-card px-4 py-3.5 text-[13px] text-muted-foreground">
            <span className="h-2 w-2 shrink-0 rounded-full bg-muted-foreground/40" />
            <span>当前暂无活跃播放会话</span>
          </div>
        ) : (
          <div className="grid grid-cols-1 gap-3.5 md:grid-cols-2">
            {sessions.map(session => {
              const networkCount = userNetworks.get(session.user_id || session.user_name)?.size ?? 0
              const risky = networkCount > 1
              const progress = Math.max(0, Math.min(100, session.progress_percent || 0))
              const hasProgress = (session.runtime_ticks || 0) > 0
              const userName = humanUserName(session.user_id, session.user_name)
              return (
                <article
                  key={session.session_id}
                  className="flex items-stretch gap-3.5 rounded-[14px] border border-border bg-card p-3 sm:p-3.5 transition-colors hover:border-[var(--hg-hairline-strong)]"
                >
                  {/* 2:3 True Movie/TV Poster Frame — Never cropped to awkward square */}
                  <div className="hg-poster-frame aspect-[2/3] w-[62px] sm:w-[68px] shrink-0">
                    {session.poster_url ? (
                      <img
                        src={session.poster_url}
                        alt={session.media}
                        className="h-full w-full object-cover"
                        loading="lazy"
                        decoding="async"
                      />
                    ) : (
                      <div className="flex h-full w-full items-center justify-center bg-secondary text-muted-foreground/70">
                        <Film className="h-5 w-5" />
                      </div>
                    )}
                  </div>

                  {/* Metadata & Progress — min-w-0 + line-clamp-2 prevents truncation glitches */}
                  <div className="flex min-w-0 flex-1 flex-col justify-between gap-2 py-0.5">
                    <div className="space-y-1">
                      <div className="flex items-center gap-1.5">
                        <Badge variant="primary" className="font-mono text-[10.5px] px-2 py-0">
                          {session.driver || "302"}
                        </Badge>
                        {risky && (
                          <Badge variant="destructive" className="gap-0.5 px-1.5 py-0 text-[10.5px]">
                            <ShieldAlert className="h-2.5 w-2.5" />多 IP
                          </Badge>
                        )}
                        <span className="ml-auto shrink-0 text-[11px] text-muted-foreground tabular-nums">
                          {formatStartedAt(session.started_at)}
                        </span>
                      </div>

                      <h3
                        className="line-clamp-2 break-words text-[14px] sm:text-[14.5px] font-semibold leading-[1.32] tracking-[-0.015em] text-foreground"
                        title={session.media}
                      >
                        {session.media || "未知媒体"}
                      </h3>

                      <div className="truncate text-[12px] text-muted-foreground">
                        <span className="font-medium text-foreground/85">{userName}</span>
                        {" · "}
                        {session.client || session.device || "未知设备"}
                      </div>
                    </div>

                    <div className="space-y-1.5">
                      <div className="truncate font-mono text-[11px] text-muted-foreground/85 tabular-nums">
                        {session.ip || "-"}{session.location ? ` · ${session.location}` : ""}
                      </div>
                      <div className="flex items-center gap-2.5">
                        <div className="h-[3.5px] flex-1 overflow-hidden rounded-full bg-secondary">
                          <div
                            className="h-full rounded-full bg-primary transition-all"
                            style={{ width: hasProgress ? `${progress}%` : "0%" }}
                          />
                        </div>
                        <span className="w-8 shrink-0 text-right text-[11px] font-medium text-muted-foreground tabular-nums">
                          {hasProgress ? `${Math.round(progress)}%` : "-"}
                        </span>
                      </div>
                    </div>
                  </div>
                </article>
              )
            })}
          </div>
        )}
      </section>

      {/* Section 2: Heatmap + Scheduled Tasks (Editorial Split) */}
      <div className="hg-section-head !block">
        <div className="grid gap-6 lg:grid-cols-[minmax(0,1fr)_340px]">
          <div className="min-w-0">
            <PlaybackHeatmapPanel data={playbackHeatmap} loading={playbackHeatmapLoading} />
          </div>

          <aside className="min-w-0 space-y-3">
            <div className="flex items-baseline justify-between gap-3">
              <h2 className="hg-section-title flex items-center gap-2">
                <CalendarClock className="h-4.5 w-4.5 text-primary" />
                计划任务
              </h2>
              <span className="text-[12.5px] font-medium text-muted-foreground tabular-nums">
                {scheduledTasksLoading ? "..." : `${scheduledTasks.length} 项`}
              </span>
            </div>

            <div className="overflow-hidden rounded-[14px] border border-border bg-card">
              <div className="max-h-[340px] divide-y divide-border/75 overflow-y-auto">
                {scheduledTasksLoading ? (
                  <div className="space-y-2.5 p-3.5">
                    {Array.from({ length: 4 }).map((_, i) => (
                      <Skeleton key={i} className="h-10 w-full rounded-lg" />
                    ))}
                  </div>
                ) : scheduledTasks.length === 0 ? (
                  <EmptyState title="暂无计划任务" className="border-0 bg-transparent py-8" />
                ) : (
                  scheduledTasks.map((task, idx) => (
                    <div
                      key={`${task.name}-${task.next_at}-${idx}`}
                      className="flex items-center justify-between gap-3 px-4 py-3 transition-colors hover:bg-[var(--color-surface-hover)]"
                    >
                      <div className="min-w-0 flex-1">
                        <div className="truncate text-[13.5px] font-medium text-foreground" title={task.name}>
                          {task.name}
                        </div>
                        <div className="mt-0.5 text-[11.5px] text-muted-foreground tabular-nums">
                          下次 {formatNextRunTime(task.next_at)}
                        </div>
                      </div>
                      <Button
                        type="button"
                        variant="secondary"
                        size="xs"
                        className="shrink-0 rounded-full px-3"
                        disabled={runningScheduledTaskID === task.id}
                        onClick={() => runScheduledTask(task)}
                      >
                        <Play className="h-3 w-3 text-primary" />
                        执行
                      </Button>
                    </div>
                  ))
                )}
              </div>
            </div>
          </aside>
        </div>
      </div>

      {/* Section 3 (Mobile & Tablet < lg): Apple Inset Grouped Workspace Directory */}
      <section className="space-y-3 lg:hidden">
        <div className="hg-section-head">
          <h2 className="hg-section-title">资料库与运维</h2>
        </div>
        <div className="hg-inset-group divide-y divide-border/75">
          {[
            { to: "/emby", icon: Tv, label: "Emby", desc: "活跃审计 · 直链缓存 · 片头片尾 · 用户" },
            { to: "/storage", icon: Cloud, label: "存储与文件", desc: "115 号池扫码 · WebDAV · 云端文件管理" },
            { to: "/pipeline", icon: Workflow, label: "媒体管线", desc: "STRM 生成 · 识别整理 · 上传监控" },
            { to: "/downloaders", icon: Download, label: "下载器", desc: "qBittorrent / Transmission 任务管理" },
            { to: "/payments", icon: CreditCard, label: "支付与积分", desc: "套餐商品 · 订单流水 · 积分运营" },
            { to: "/logs", icon: ScrollText, label: "系统日志", desc: "实时日志追踪与异常排查" },
          ].map(entry => {
            const Icon = entry.icon
            return (
              <Link
                key={entry.to}
                to={entry.to}
                className="flex items-center justify-between gap-3 px-4 py-3 transition-colors active:bg-[var(--color-surface-hover)]"
              >
                <div className="flex min-w-0 items-center gap-3">
                  <span className="flex h-8 w-8 shrink-0 items-center justify-center rounded-[9px] bg-primary/10 text-primary">
                    <Icon className="h-4 w-4" />
                  </span>
                  <div className="min-w-0">
                    <div className="text-[14px] font-medium text-foreground">{entry.label}</div>
                    <div className="truncate text-[12px] text-muted-foreground">{entry.desc}</div>
                  </div>
                </div>
                <ChevronRight className="h-4 w-4 shrink-0 text-muted-foreground/70" />
              </Link>
            )
          })}
        </div>
      </section>

      {/* Section 4: Host Resource Telemetry */}
      <section className="space-y-3">
        <div className="hg-section-head">
          <h2 className="hg-section-title">主机资源</h2>
        </div>
        <SystemResourceCards />
      </section>
    </div>
  )
}
