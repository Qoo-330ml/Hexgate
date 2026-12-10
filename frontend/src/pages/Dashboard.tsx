import { useCallback, useState, memo } from "react"
import { Link } from "react-router-dom"
import { ArrowRight, CalendarClock, CalendarPlus, Film, Play, ShieldAlert, Tv, Users } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { EmptyState } from "@/components/ui/empty-state"
import { Skeleton } from "@/components/ui/skeleton"
import { useToast } from "@/lib/toast"
import { apiFetch } from "@/lib/utils"
import { usePolling } from "@/lib/usePolling"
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
    <section className="overflow-hidden rounded-2xl border border-border bg-card shadow-[var(--hg-shadow-card)]">
      <div className="flex h-11 items-center justify-between border-b border-border/70 px-4 sm:px-5">
        <span className="text-[13.5px] font-semibold tracking-[-0.01em] text-foreground">近 {weeks.length || 12} 周播放热力</span>
        <span className="text-xs text-muted-foreground tabular-nums">
          {loading ? "读取中..." : `总计 ${dailyTotal} 次`}
        </span>
      </div>
      <div className="p-3.5 sm:p-5">
        {loading ? (
          <div className="space-y-2">
            {Array.from({ length: 5 }).map((_, i) => (
              <Skeleton key={i} className="h-3.5 w-full" />
            ))}
          </div>
        ) : weeks.length ? (
          <div className="space-y-3">
            <div className="overflow-x-auto no-scrollbar">
              <div
                className="grid min-w-[330px] grid-cols-[1.25rem_minmax(0,1fr)] grid-rows-[1rem_auto] gap-x-2 gap-y-1.5"
                role="img"
                aria-label="近十二周每日播放次数"
              >
                <div />
                <div className="grid gap-1 font-mono text-[10px] text-muted-foreground" style={{ gridTemplateColumns }}>
                  {weeks.map(week => (
                    <div key={week.start_date} className="truncate text-center">
                      {formatPlaybackHeatmapWeekLabel(week.start_date)}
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
                        className={`h-3.5 w-full rounded-[4px] ${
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
          <EmptyState title="暂无播放热力数据" className="border-0 py-6" />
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
      {/* Page Header */}
      <div className="flex flex-wrap items-end justify-between gap-3 sm:gap-4">
        <div>
          <h1 className="text-[22px] sm:text-[26px] font-bold tracking-[-0.03em] text-foreground">总览</h1>
          <p className="mt-0.5 sm:mt-1 text-[12.5px] sm:text-[13px] text-muted-foreground">
            多存储直连播放与 Emby 媒体管线实时状态
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-1.5 sm:gap-2">
          <span className="inline-flex items-center gap-1.5 rounded-full border border-border bg-card px-2.5 sm:px-3 py-1 sm:py-1.5 text-xs text-muted-foreground shadow-xs">
            <span className={`h-2 w-2 rounded-full ${caddyRunning ? "bg-success" : "bg-destructive"}`} />
            Caddy <span className="font-mono font-medium text-foreground">{status?.caddy || "检测中"}</span>
          </span>
          <span className="inline-flex items-center gap-1.5 rounded-full border border-border bg-card px-2.5 sm:px-3 py-1 sm:py-1.5 text-xs text-muted-foreground shadow-xs">
            <span className={`h-2 w-2 rounded-full ${embyStats?.available ? "bg-success" : "bg-muted-foreground"}`} />
            Emby <span className="font-mono font-medium text-foreground">{embyStats?.available ? "在线" : "未连接"}</span>
          </span>
          <Button asChild size="sm" variant="outline" className="hidden sm:inline-flex">
            <Link to="/pipeline?tab=strm">媒体管线</Link>
          </Button>
          <Button asChild size="sm" className="hidden sm:inline-flex">
            <Link to="/settings">设置中心</Link>
          </Button>
        </div>
      </div>

      {/* Apple Elevated KPI Grid */}
      <div className="hg-grid-matrix grid-cols-2 lg:grid-cols-4">
        {[
          { label: "电影总数", icon: Film, value: embyStats?.available ? embyStats.movies.toLocaleString() : "-", unit: "部", tone: "bg-[#007aff]/12 text-[#007aff]" },
          { label: "剧集总数", icon: Tv, value: embyStats?.available ? embyStats.series.toLocaleString() : "-", unit: "部", tone: "bg-[#5856d6]/12 text-[#5856d6]" },
          { label: "Emby 用户", icon: Users, value: embyStats?.available ? embyStats.users.toLocaleString() : "-", unit: "位", tone: "bg-[#34c759]/12 text-[#34c759]" },
          { label: "近 7 日入库", icon: CalendarPlus, value: embyStats ? String(embyStats.seven_days_added || 0) : "-", unit: "集", tone: "bg-[#ff9500]/12 text-[#ff9500]" },
        ].map(item => {
          const Icon = item.icon
          return (
            <div key={item.label} className="flex flex-col justify-between gap-2.5 sm:gap-3 p-3.5 sm:p-4.5 transition-colors hover:bg-[var(--color-surface-hover)]">
              <div className="flex items-center justify-between text-xs font-medium text-muted-foreground">
                <span>{item.label}</span>
                <span className={`flex h-6.5 w-6.5 sm:h-7 sm:w-7 items-center justify-center rounded-lg ${item.tone}`}>
                  <Icon className="h-3.5 w-3.5" />
                </span>
              </div>
              {embyLoading ? (
                <Skeleton className="h-7 w-20" />
              ) : (
                <div className="flex items-baseline gap-1.5">
                  <span className="text-[22px] sm:text-[28px] font-bold leading-none tracking-[-0.03em] text-foreground tabular-nums">
                    {item.value}
                  </span>
                  <span className="text-xs text-muted-foreground">{item.unit}</span>
                </div>
              )}
            </div>
          )
        })}
      </div>

      {/* Host Telemetry */}
      <SystemResourceCards />

      {/* Main Workbench: Left (Active Sessions + Heatmap) | Right StatusRail (Scheduled Tasks) */}
      <div className="grid gap-5 lg:grid-cols-[minmax(0,1fr)_320px]">
        <div className="min-w-0 space-y-5">
          {/* Active Playback Table / Mobile Cards */}
          <section className="overflow-hidden rounded-2xl border border-border bg-card shadow-[var(--hg-shadow-card)]">
            <div className="flex h-11 items-center justify-between border-b border-border/70 px-4 sm:px-5">
              <div className="flex items-center gap-2 text-[13.5px] font-semibold tracking-[-0.01em] text-foreground">
                <span className={`h-2 w-2 rounded-full ${sessions.length > 0 ? "bg-success" : "bg-muted-foreground/50"}`} />
                当前活跃播放
                <span className="rounded-full bg-secondary px-2 py-0.5 text-[11px] font-medium text-muted-foreground tabular-nums">{sessions.length}</span>
              </div>
              <Link to="/emby" className="inline-flex items-center gap-1 text-xs font-medium text-primary hover:underline">
                进入 Emby 媒体 <ArrowRight className="h-3 w-3" />
              </Link>
            </div>

            {embyMonitorLoading ? (
              <div className="space-y-2 p-4 sm:p-5">
                <Skeleton className="h-10 w-full" />
                <Skeleton className="h-10 w-full" />
              </div>
            ) : !embyMonitor?.emby_configured ? (
              <EmptyState title="尚未配置 Emby 服务器" className="border-0" />
            ) : !embyMonitor.enabled ? (
              <EmptyState title="播放会话监控未启用" className="border-0" />
            ) : sessions.length === 0 ? (
              <EmptyState title="当前暂无活跃播放会话" className="border-0" />
            ) : (
              <>
                <div className="divide-y divide-border/70 md:hidden">
                  {sessions.map(session => {
                    const networkCount = userNetworks.get(session.user_id || session.user_name)?.size ?? 0
                    const risky = networkCount > 1
                    const progress = Math.max(0, Math.min(100, session.progress_percent || 0))
                    const hasProgress = (session.runtime_ticks || 0) > 0
                    const userName = humanUserName(session.user_id, session.user_name)
                    return (
                      <div key={session.session_id} className="space-y-2 px-4 py-3 text-xs">
                        <div className="flex items-center justify-between gap-2">
                          <div className="flex min-w-0 items-center gap-1.5 font-medium text-foreground">
                            <span className="truncate">{userName}</span>
                            {risky && (
                              <Badge variant="destructive" className="shrink-0 gap-0.5 px-1.5">
                                <ShieldAlert className="h-2.5 w-2.5" />多 IP
                              </Badge>
                            )}
                          </div>
                          <Badge variant="outline" className="shrink-0 font-mono text-[10.5px]">
                            {session.driver || "-"}
                          </Badge>
                        </div>
                        <div className="truncate text-[13px] font-medium text-foreground" title={session.media}>
                          {session.media || "未知媒体"}
                        </div>
                        <div className="flex items-center gap-2">
                          <div className="h-1.5 flex-1 overflow-hidden rounded-full bg-secondary">
                            <div className="h-full rounded-full bg-primary" style={{ width: hasProgress ? `${progress}%` : "0%" }} />
                          </div>
                          <span className="w-8 text-right text-[11px] text-muted-foreground tabular-nums">
                            {hasProgress ? `${Math.round(progress)}%` : "-"}
                          </span>
                        </div>
                        <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-0.5 text-[11px] text-muted-foreground">
                          <span className="truncate">
                            {session.client || session.device || "未知设备"} · {formatStartedAt(session.started_at)}
                          </span>
                          <span className="truncate font-mono tabular-nums">
                            {session.ip || "-"}{session.location ? ` · ${session.location}` : ""}
                          </span>
                        </div>
                      </div>
                    )
                  })}
                </div>
                <div className="hidden overflow-x-auto md:block">
                  <table className="w-full text-left text-xs">
                    <thead>
                      <tr className="border-b border-border/70 bg-secondary/40 text-[11px] text-muted-foreground">
                        <th className="px-5 py-2.5 font-medium">用户 / 设备</th>
                        <th className="px-3 py-2.5 font-medium">播放内容</th>
                        <th className="w-28 px-3 py-2.5 font-medium">进度</th>
                        <th className="px-3 py-2.5 font-medium">存储 / 驱动</th>
                        <th className="px-5 py-2.5 font-medium">IP / 归属地</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-border/70">
                      {sessions.map(session => {
                        const networkCount = userNetworks.get(session.user_id || session.user_name)?.size ?? 0
                        const risky = networkCount > 1
                        const progress = Math.max(0, Math.min(100, session.progress_percent || 0))
                        const hasProgress = (session.runtime_ticks || 0) > 0
                        const userName = humanUserName(session.user_id, session.user_name)
                        return (
                          <tr key={session.session_id} className="transition-colors hover:bg-[var(--color-surface-hover)]">
                            <td className="px-5 py-3">
                              <div className="flex items-center gap-1.5 font-medium text-foreground">
                                <span className="truncate">{userName}</span>
                                {risky && (
                                  <Badge variant="destructive" className="gap-0.5 px-1.5">
                                    <ShieldAlert className="h-2.5 w-2.5" />多 IP
                                  </Badge>
                                )}
                              </div>
                              <div className="mt-0.5 truncate text-[11px] text-muted-foreground">
                                {session.client || session.device || "未知设备"} · {formatStartedAt(session.started_at)}
                              </div>
                            </td>
                            <td className="max-w-[260px] px-3 py-3">
                              <div className="truncate font-medium text-foreground" title={session.media}>
                                {session.media || "未知媒体"}
                              </div>
                            </td>
                            <td className="px-3 py-3">
                              <div className="flex items-center gap-2">
                                <div className="h-1.5 flex-1 overflow-hidden rounded-full bg-secondary">
                                  <div className="h-full rounded-full bg-primary" style={{ width: hasProgress ? `${progress}%` : "0%" }} />
                                </div>
                                <span className="w-8 text-right text-[11px] text-muted-foreground tabular-nums">
                                  {hasProgress ? `${Math.round(progress)}%` : "-"}
                                </span>
                              </div>
                            </td>
                            <td className="px-3 py-3">
                              <Badge variant="outline" className="font-mono">
                                {session.driver || "-"}
                              </Badge>
                            </td>
                            <td className="px-5 py-3">
                              <div className="font-mono text-[11px] text-foreground tabular-nums">{session.ip || "-"}</div>
                              <div className="truncate text-[11px] text-muted-foreground">{session.location || "未知位置"}</div>
                            </td>
                          </tr>
                        )
                      })}
                    </tbody>
                  </table>
                </div>
              </>
            )}
          </section>

          {/* 12-week Playback Heatmap */}
          <PlaybackHeatmapPanel data={playbackHeatmap} loading={playbackHeatmapLoading} />
        </div>

        {/* Right StatusRail: Scheduled Tasks */}
        <aside className="min-w-0">
          <section className="overflow-hidden rounded-2xl border border-border bg-card shadow-[var(--hg-shadow-card)]">
            <div className="flex h-11 items-center justify-between border-b border-border/70 px-4 sm:px-5">
              <span className="flex items-center gap-1.5 text-[13.5px] font-semibold tracking-[-0.01em] text-foreground">
                <CalendarClock className="h-4 w-4 text-muted-foreground" />
                计划任务队列
              </span>
              <span className="rounded-full bg-secondary px-2 py-0.5 text-[11px] font-medium text-muted-foreground tabular-nums">
                {scheduledTasksLoading ? "..." : `${scheduledTasks.length} 项`}
              </span>
            </div>
            <div className="max-h-[460px] overflow-y-auto">
              {scheduledTasksLoading ? (
                <div className="space-y-2 p-4">
                  {Array.from({ length: 4 }).map((_, i) => (
                    <Skeleton key={i} className="h-10 w-full" />
                  ))}
                </div>
              ) : scheduledTasks.length === 0 ? (
                <EmptyState title="暂无计划任务" className="border-0 bg-transparent" />
              ) : (
                <div className="divide-y divide-border/70">
                  {scheduledTasks.map((task, idx) => (
                    <div key={`${task.name}-${task.next_at}-${idx}`} className="flex items-center justify-between gap-2 px-4 sm:px-5 py-3 transition-colors hover:bg-[var(--color-surface-hover)]">
                      <div className="min-w-0">
                        <div className="truncate text-[13px] font-medium text-foreground" title={task.name}>
                          {task.name}
                        </div>
                        <div className="mt-0.5 text-[11.5px] text-muted-foreground tabular-nums">
                          下次 {formatNextRunTime(task.next_at)}
                        </div>
                      </div>
                      <Button
                        type="button"
                        variant="outline"
                        size="xs"
                        className="shrink-0"
                        disabled={runningScheduledTaskID === task.id}
                        onClick={() => runScheduledTask(task)}
                      >
                        <Play className="h-3 w-3" />
                        执行
                      </Button>
                    </div>
                  ))}
                </div>
              )}
            </div>
          </section>
        </aside>
      </div>
    </div>
  )
}
