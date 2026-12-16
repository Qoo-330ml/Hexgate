import { useCallback, useEffect, useMemo, useState } from "react"
import {
  Calendar as CalendarIcon,
  ChevronLeft,
  ChevronRight,
  Clock,
  Film,
  ListFilter,
  RefreshCw,
  Tv,
} from "lucide-react"
import { apiFetch, cn } from "@/lib/utils"
import { getErrorMessage } from "@/lib/config"
import { useToast } from "@/lib/toast"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { EmptyState } from "@/components/ui/empty-state"
import { SegmentedControl } from "@/components/ui/segmented-control"
import { TMDB_IMAGE_BASE, wantedStatusMeta } from "./constants"
import {
  addDaysToISODate,
  buildMonthCalendarCells,
  formatEpisodeLabel,
  formatScheduleDayLabel,
  getLocalTodayString,
  groupScheduleEntriesByDate,
  parseISODateParts,
} from "./scheduleUtils"
import type { ScheduleEntry } from "./types"
import ScheduleReschedulesCard from "./ScheduleReschedulesCard"

type ScheduleViewMode = "agenda" | "calendar"

type Props = {
  onOpenSubscription: (subscriptionId: number) => void
  onMetadataRefreshed?: () => void
  refreshSignal?: number
}

const WEEKDAY_HEADERS = ["周一", "周二", "周三", "周四", "周五", "周六", "周日"]

function statusPillClass(status: string): string {
  switch (status) {
    case "fulfilled":
      return "border-emerald-500/35 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300"
    case "waiting":
    case "awaiting_subtitles":
      return "border-amber-500/35 bg-amber-500/12 text-amber-700 dark:text-amber-300"
    case "grabbed":
    case "downloading":
    case "uploading":
    case "organizing":
      return "border-sky-500/35 bg-sky-500/12 text-sky-700 dark:text-sky-300"
    case "failed":
      return "border-rose-500/35 bg-rose-500/12 text-rose-700 dark:text-rose-300"
    default:
      return "border-border bg-secondary/70 text-foreground"
  }
}

export default function SchedulePanel({
  onOpenSubscription,
  onMetadataRefreshed,
  refreshSignal = 0,
}: Props) {
  const { toast } = useToast()
  const [items, setItems] = useState<ScheduleEntry[]>([])
  const [todayStr, setTodayStr] = useState<string>(() => getLocalTodayString())
  const [loading, setLoading] = useState(true)
  const [syncing, setSyncing] = useState(false)

  const [viewMode, setViewMode] = useState<ScheduleViewMode>("agenda")
  const [onlyPending, setOnlyPending] = useState(false)
  const [onlyActiveSubs, setOnlyActiveSubs] = useState(false)
  const [showPast, setShowPast] = useState(false)

  const initialParts = parseISODateParts(todayStr) || { year: new Date().getFullYear(), month: new Date().getMonth() + 1, day: new Date().getDate() }
  const [calYear, setCalYear] = useState(initialParts.year)
  const [calMonth, setCalMonth] = useState(initialParts.month)
  const [selectedDate, setSelectedDate] = useState<string>(todayStr)

  const loadSchedule = useCallback(async (silent = false) => {
    if (!silent) setLoading(true)
    try {
      const res = await apiFetch("/api/subscriptions/schedule?status=all")
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "加载更新排期失败")
      const nextItems = Array.isArray(data.items) ? (data.items as ScheduleEntry[]) : []
      setItems(nextItems)
      const localToday = getLocalTodayString()
      const effectiveToday = typeof data.today === "string" && parseISODateParts(data.today) ? data.today : localToday
      setTodayStr(effectiveToday)
      setSelectedDate(prev => prev || effectiveToday)
    } catch (err) {
      if (!silent) toast({ variant: "error", text: getErrorMessage(err, "加载更新排期失败") })
    } finally {
      if (!silent) setLoading(false)
    }
  }, [toast])

  useEffect(() => {
    void loadSchedule()
  }, [loadSchedule, refreshSignal])

  const handleSyncMetadata = async () => {
    setSyncing(true)
    try {
      const res = await apiFetch("/api/subscriptions/refresh-metadata", { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "同步 TMDB 排期失败")
      toast({
        variant: "success",
        text: data.warning
          ? `已同步 ${data.refreshed || 0} 部订阅排期（部分提示：${data.warning}）`
          : `已同步 ${data.refreshed || 0} 部订阅的最新 TMDB 播出排期`,
      })
      await loadSchedule(true)
      onMetadataRefreshed?.()
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "同步 TMDB 排期失败") })
    } finally {
      setSyncing(false)
    }
  }

  const filteredItems = useMemo(() => {
    return items.filter(it => {
      if (onlyPending && it.status === "fulfilled") return false
      if (onlyActiveSubs && it.subscription_status !== "active") return false
      return true
    })
  }, [items, onlyPending, onlyActiveSubs])

  const stats = useMemo(() => {
    const weekEnd = addDaysToISODate(todayStr, 7)
    let todayCount = 0
    let weekCount = 0
    let upcomingCount = 0
    for (const it of items) {
      if (it.air_date === todayStr) todayCount++
      if (it.air_date >= todayStr) {
        upcomingCount++
        if (weekEnd && it.air_date <= weekEnd) weekCount++
      }
    }
    return { todayCount, weekCount, upcomingCount }
  }, [items, todayStr])

  const { todayGroups, upcomingGroups, pastGroups } = useMemo(() => {
    const todayList: ScheduleEntry[] = []
    const upcomingList: ScheduleEntry[] = []
    const pastList: ScheduleEntry[] = []
    const pastCutoff = addDaysToISODate(todayStr, -30)

    for (const it of filteredItems) {
      if (it.air_date === todayStr) {
        todayList.push(it)
      } else if (it.air_date > todayStr) {
        upcomingList.push(it)
      } else if (!pastCutoff || it.air_date >= pastCutoff) {
        pastList.push(it)
      }
    }

    return {
      todayGroups: groupScheduleEntriesByDate(todayList),
      upcomingGroups: groupScheduleEntriesByDate(upcomingList),
      pastGroups: groupScheduleEntriesByDate(pastList).reverse(),
    }
  }, [filteredItems, todayStr])

  const itemsByDate = useMemo(() => {
    const map = new Map<string, ScheduleEntry[]>()
    for (const it of filteredItems) {
      const list = map.get(it.air_date) || []
      list.push(it)
      map.set(it.air_date, list)
    }
    return map
  }, [filteredItems])

  const calendarCells = useMemo(
    () => buildMonthCalendarCells(calYear, calMonth),
    [calYear, calMonth],
  )

  const selectedDayItems = useMemo(
    () => itemsByDate.get(selectedDate) || [],
    [itemsByDate, selectedDate],
  )

  const shiftMonth = (delta: number) => {
    let nextMonth = calMonth + delta
    let nextYear = calYear
    if (nextMonth < 1) {
      nextMonth = 12
      nextYear -= 1
    } else if (nextMonth > 12) {
      nextMonth = 1
      nextYear += 1
    }
    setCalYear(nextYear)
    setCalMonth(nextMonth)
  }

  const jumpToToday = () => {
    const parts = parseISODateParts(todayStr)
    if (parts) {
      setCalYear(parts.year)
      setCalMonth(parts.month)
    }
    setSelectedDate(todayStr)
  }

  const renderEntryRow = (entry: ScheduleEntry) => {
    const stMeta = wantedStatusMeta(entry.status, entry.in_scope)
    const epCode = formatEpisodeLabel(entry.kind, entry.season_number, entry.episode_number)
    return (
      <button
        key={`${entry.subscription_id}-${entry.wanted_id}`}
        type="button"
        onClick={() => onOpenSubscription(entry.subscription_id)}
        className="group flex w-full items-center gap-3 rounded-xl border border-border/80 bg-card/90 p-2.5 text-left transition-all hover:border-primary/40 hover:bg-card hover:shadow-xs cursor-pointer"
      >
        <div className="h-12 w-8.5 shrink-0 overflow-hidden rounded-lg bg-muted">
          {entry.poster_path ? (
            <img
              src={`${TMDB_IMAGE_BASE}${entry.poster_path}`}
              alt={entry.title}
              className="h-full w-full object-cover"
            />
          ) : (
            <div className="flex h-full w-full items-center justify-center text-muted-foreground">
              {entry.kind === "movie" ? <Film className="h-3.5 w-3.5" /> : <Tv className="h-3.5 w-3.5" />}
            </div>
          )}
        </div>

        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-1.5">
            <span className="truncate text-[13px] font-semibold text-foreground group-hover:text-primary transition-colors">
              {entry.title}
            </span>
            <span className="rounded-md bg-primary/10 px-1.5 py-0.5 font-mono text-[10.5px] font-semibold text-primary tabular-nums">
              {epCode}
            </span>
            {entry.subscription_status === "paused" && (
              <Badge variant="outline" className="text-[10px]">已暂停</Badge>
            )}
          </div>
          <div className="mt-0.5 flex flex-wrap items-center gap-2 text-[11px] text-muted-foreground">
            {entry.episode_name ? (
              <span className="truncate max-w-[320px]" title={entry.episode_name}>
                {entry.episode_name}
              </span>
            ) : (
              <span>{entry.kind === "movie" ? "电影上映 / 发行日" : `第 ${entry.season_number} 季 · 第 ${entry.episode_number} 集`}</span>
            )}
            {entry.selection_state?.expected_import_at && entry.status !== "fulfilled" && (
              <span className="inline-flex items-center gap-1 text-sky-600 dark:text-sky-400">
                <Clock className="h-3 w-3" />
                等待目标画质中
              </span>
            )}
          </div>
        </div>

        <div className="flex shrink-0 items-center gap-1.5">
          {entry.emby_synced && (
            <Badge variant="success" className="hidden sm:inline-flex text-[10px]">Emby 已同步</Badge>
          )}
          <Badge variant={stMeta.variant} className="text-[10.5px]">
            {stMeta.label}
          </Badge>
        </div>
      </button>
    )
  }

  return (
    <div className="space-y-3">
      {/* Top Toolbar + Quick Stats */}
      <div className="flex flex-wrap items-center justify-between gap-2.5 rounded-2xl border border-border bg-card p-3 shadow-[var(--hg-shadow-card)]">
        <div className="flex flex-wrap items-center gap-2">
          <SegmentedControl<ScheduleViewMode>
            value={viewMode}
            onChange={setViewMode}
            options={[
              { value: "agenda", label: "更新列表" },
              { value: "calendar", label: "月历视图" },
            ]}
          />

          <div className="flex flex-wrap items-center gap-1.5 text-[11px] text-muted-foreground pl-1">
            <span className="inline-flex items-center gap-1 rounded-full bg-emerald-500/10 px-2.5 py-1 font-medium text-emerald-700 dark:text-emerald-300 tabular-nums">
              今日 {stats.todayCount} 集
            </span>
            <span className="inline-flex items-center gap-1 rounded-full bg-sky-500/10 px-2.5 py-1 font-medium text-sky-700 dark:text-sky-300 tabular-nums">
              未来 7 天 {stats.weekCount} 集
            </span>
            <span className="hidden sm:inline-flex items-center gap-1 rounded-full bg-secondary px-2.5 py-1 font-medium text-muted-foreground tabular-nums">
              待播合计 {stats.upcomingCount} 集
            </span>
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          <Button
            size="xs"
            variant={onlyPending ? "default" : "outline"}
            onClick={() => setOnlyPending(v => !v)}
          >
            <ListFilter className="h-3 w-3" />
            仅看未入库
          </Button>
          <Button
            size="xs"
            variant={onlyActiveSubs ? "default" : "outline"}
            onClick={() => setOnlyActiveSubs(v => !v)}
          >
            仅追更中
          </Button>
          <Button
            size="xs"
            variant="outline"
            disabled={syncing}
            onClick={() => void handleSyncMetadata()}
            title="从 TMDB 拉取最新分集播出日期"
          >
            <RefreshCw className={cn("h-3 w-3", syncing && "animate-spin")} />
            {syncing ? "同步中..." : "同步 TMDB 排期"}
          </Button>
        </div>
      </div>

      {loading ? (
        <div className="rounded-2xl border border-border bg-card p-10 text-center text-xs text-muted-foreground">
          正在加载订阅更新排期...
        </div>
      ) : filteredItems.length === 0 ? (
        <EmptyState
          icon={<CalendarIcon className="h-6 w-6" />}
          title="暂无可展示的更新排期"
          description={
            items.length === 0
              ? "当前订阅的分集暂未包含 TMDB 播出日期。可先新建剧集订阅，或点击右上角「同步 TMDB 排期」更新分集日期。"
              : "当前筛选条件下没有匹配的分集，可取消「仅看未入库」或「仅追更中」查看完整排期。"
          }
        />
      ) : viewMode === "agenda" ? (
        <div className="space-y-3">
          {/* Today Section */}
          {todayGroups.length > 0 && (
            <div className="space-y-2 rounded-2xl border border-primary/35 bg-primary/[0.04] p-3.5 shadow-[var(--hg-shadow-card)]">
              <div className="flex items-center justify-between gap-2">
                <div className="flex items-center gap-2 text-xs font-semibold text-primary">
                  <span className="h-2 w-2 rounded-full bg-primary" />
                  {formatScheduleDayLabel(todayStr, todayStr)}
                </div>
                <Badge variant="default" className="text-[10.5px] tabular-nums">
                  今日更新 {todayGroups[0].items.length} 集
                </Badge>
              </div>
              <div className="grid gap-2 md:grid-cols-2">
                {todayGroups[0].items.map(renderEntryRow)}
              </div>
            </div>
          )}

          {/* Upcoming Days */}
          {upcomingGroups.length > 0 ? (
            <div className="space-y-2.5">
              {upcomingGroups.map(group => (
                <div
                  key={group.date}
                  className="space-y-2 rounded-2xl border border-border bg-card p-3.5 shadow-[var(--hg-shadow-card)]"
                >
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-xs font-semibold text-foreground">
                      {formatScheduleDayLabel(group.date, todayStr)}
                    </span>
                    <span className="text-[11px] text-muted-foreground tabular-nums">
                      {group.items.length} 集更新
                    </span>
                  </div>
                  <div className="grid gap-2 md:grid-cols-2">
                    {group.items.map(renderEntryRow)}
                  </div>
                </div>
              ))}
            </div>
          ) : todayGroups.length === 0 ? (
            <div className="rounded-2xl border border-border bg-card p-6 text-center text-xs text-muted-foreground">
              近期暂无待播新集（已播剧集可在下方展开最近 30 天记录）
            </div>
          ) : null}

          {/* Past 30 Days (Collapsible) */}
          {pastGroups.length > 0 && (
            <div className="space-y-2 rounded-2xl border border-border/80 bg-card/70 p-3.5">
              <div className="flex items-center justify-between gap-2">
                <span className="text-xs font-semibold text-muted-foreground">
                  近期已播（近 30 天 · {pastGroups.reduce((acc, g) => acc + g.items.length, 0)} 集）
                </span>
                <Button size="xs" variant="ghost" onClick={() => setShowPast(v => !v)}>
                  {showPast ? "收起已播记录" : "展开查看"}
                </Button>
              </div>
              {showPast && (
                <div className="space-y-3 pt-1">
                  {pastGroups.map(group => (
                    <div key={group.date} className="space-y-1.5">
                      <div className="flex items-center justify-between text-[11.5px] font-medium text-muted-foreground">
                        <span>{formatScheduleDayLabel(group.date, todayStr)}</span>
                        <span className="tabular-nums">{group.items.length} 集</span>
                      </div>
                      <div className="grid gap-2 md:grid-cols-2">
                        {group.items.map(renderEntryRow)}
                      </div>
                    </div>
                  ))}
                </div>
              )}
            </div>
          )}
        </div>
      ) : (
        /* Monthly Calendar View */
        <div className="space-y-3">
          <div className="rounded-2xl border border-border bg-card p-3.5 shadow-[var(--hg-shadow-card)] space-y-3">
            {/* Month Header */}
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex items-center gap-1.5">
                <Button size="icon-sm" variant="outline" onClick={() => shiftMonth(-1)} aria-label="上一月">
                  <ChevronLeft className="h-4 w-4" />
                </Button>
                <span className="min-w-[108px] text-center text-sm font-semibold text-foreground tabular-nums">
                  {calYear} 年 {calMonth} 月
                </span>
                <Button size="icon-sm" variant="outline" onClick={() => shiftMonth(1)} aria-label="下一月">
                  <ChevronRight className="h-4 w-4" />
                </Button>
              </div>
              <Button size="xs" variant="outline" onClick={jumpToToday}>
                回到今天
              </Button>
            </div>

            {/* Weekday Header */}
            <div className="grid grid-cols-7 gap-1.5 text-center text-[11px] font-medium text-muted-foreground">
              {WEEKDAY_HEADERS.map(w => (
                <div key={w} className="py-1">{w}</div>
              ))}
            </div>

            {/* Day Grid */}
            <div className="grid grid-cols-7 gap-1.5">
              {calendarCells.map(cell => {
                const dayItems = itemsByDate.get(cell.dateStr) || []
                const isToday = cell.dateStr === todayStr
                const isSelected = cell.dateStr === selectedDate

                return (
                  <button
                    key={cell.dateStr}
                    type="button"
                    onClick={() => setSelectedDate(cell.dateStr)}
                    className={cn(
                      "flex min-h-[76px] sm:min-h-[96px] flex-col rounded-xl border p-1.5 text-left transition-all cursor-pointer",
                      cell.inCurrentMonth ? "bg-background/80" : "bg-muted/25 opacity-55",
                      isSelected
                        ? "border-primary ring-2 ring-primary/25 bg-primary/[0.04]"
                        : isToday
                          ? "border-primary/50"
                          : "border-border/70 hover:border-primary/35"
                    )}
                  >
                    <div className="flex items-center justify-between gap-1">
                      <span
                        className={cn(
                          "inline-flex h-5 min-w-5 items-center justify-center rounded-full px-1 text-[11px] font-semibold tabular-nums",
                          isToday ? "bg-[var(--mdy-btn-primary)] text-[var(--mdy-btn-on-primary)]" : "text-foreground"
                        )}
                      >
                        {cell.day}
                      </span>
                      {dayItems.length > 0 && (
                        <span className="text-[10px] font-medium text-muted-foreground tabular-nums sm:hidden">
                          {dayItems.length}
                        </span>
                      )}
                    </div>

                    <div className="mt-1 hidden sm:flex flex-col gap-1 overflow-hidden">
                      {dayItems.slice(0, 3).map(ep => (
                        <div
                          key={`${ep.subscription_id}-${ep.wanted_id}`}
                          className={cn(
                            "truncate rounded-md border px-1.5 py-0.5 text-[10px] font-medium",
                            statusPillClass(ep.status)
                          )}
                          title={`${ep.title} ${formatEpisodeLabel(ep.kind, ep.season_number, ep.episode_number)}${ep.episode_name ? ` · ${ep.episode_name}` : ""}`}
                        >
                          <span className="font-mono font-semibold mr-1">
                            {formatEpisodeLabel(ep.kind, ep.season_number, ep.episode_number)}
                          </span>
                          {ep.title}
                        </div>
                      ))}
                      {dayItems.length > 3 && (
                        <span className="px-1 text-[10px] font-medium text-muted-foreground">
                          +{dayItems.length - 3} 集
                        </span>
                      )}
                    </div>

                    {/* Mobile status dots */}
                    {dayItems.length > 0 && (
                      <div className="mt-auto flex flex-wrap gap-1 pt-1 sm:hidden">
                        {dayItems.slice(0, 4).map(ep => (
                          <span
                            key={`${ep.subscription_id}-${ep.wanted_id}`}
                            className={cn(
                              "h-1.5 w-1.5 rounded-full",
                              ep.status === "fulfilled"
                                ? "bg-emerald-500"
                                : ep.status === "failed"
                                  ? "bg-rose-500"
                                  : ep.status === "waiting" || ep.status === "awaiting_subtitles"
                                    ? "bg-amber-500"
                                    : "bg-primary"
                            )}
                          />
                        ))}
                      </div>
                    )}
                  </button>
                )
              })}
            </div>
          </div>

          {/* Selected Day Detail Strip */}
          <div className="rounded-2xl border border-border bg-card p-3.5 shadow-[var(--hg-shadow-card)] space-y-2.5">
            <div className="flex items-center justify-between gap-2">
              <span className="text-xs font-semibold text-foreground">
                {formatScheduleDayLabel(selectedDate, todayStr)}
              </span>
              <span className="text-[11px] text-muted-foreground tabular-nums">
                {selectedDayItems.length > 0 ? `${selectedDayItems.length} 集更新` : "当日无更新"}
              </span>
            </div>
            {selectedDayItems.length > 0 ? (
              <div className="grid gap-2 md:grid-cols-2">
                {selectedDayItems.map(renderEntryRow)}
              </div>
            ) : (
              <p className="py-2 text-xs text-muted-foreground">
                点击上方有角标/剧集的日期，即可查看当天更新的具体剧集与集数。
              </p>
            )}
          </div>
        </div>
      )}

      {/* Phase 5: Schedule Reschedules, Phased Movie Search & Single-Episode Claim Locks */}
      <ScheduleReschedulesCard />
    </div>
  )
}
