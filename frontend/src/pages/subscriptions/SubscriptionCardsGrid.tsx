import {
  ArrowUpCircle,
  Calendar,
  Clock,
  Film,
  Pause,
  Play,
  Plus,
  Sparkles,
  Trash2,
  Tv,
  Zap,
} from "lucide-react"
import { cn } from "@/lib/utils"
import { TMDB_THUMB_BASE } from "@/lib/tmdbImage"
import { Button } from "@/components/ui/button"
import { EmptyState } from "@/components/ui/empty-state"
import {
  TMDB_IMAGE_BASE,
  formatCountdown,
  formatStorageCompactLabel,
  subscriptionStatusMeta,
} from "./constants"
import { formatEpisodeLabel, formatShortAirDate, getLocalTodayString } from "./scheduleUtils"
import type { StorageOption, SubscriptionSummary } from "./types"

type Props = {
  subscriptions: SubscriptionSummary[]
  totalCount: number
  loading: boolean
  viewMode: "poster" | "card"
  batchMode: boolean
  selectedIds: Set<number>
  searchingIds: Set<number>
  storages: StorageOption[]
  defaultStorageId: string
  onOpenDiscover: () => void
  onOpenDetail: (id: number) => void
  onToggleSelect: (id: number) => void
  onSearchNow: (sub: SubscriptionSummary) => void
  onTogglePause: (sub: SubscriptionSummary) => void
  onRequestDelete: (target: { id: number; title: string }) => void
}

export default function SubscriptionCardsGrid({
  subscriptions,
  totalCount,
  loading,
  viewMode,
  batchMode,
  selectedIds,
  searchingIds,
  storages,
  defaultStorageId,
  onOpenDiscover,
  onOpenDetail,
  onToggleSelect,
  onSearchNow,
  onTogglePause,
  onRequestDelete,
}: Props) {
  if (subscriptions.length === 0 && !loading) {
    return (
      <EmptyState
        icon={<Sparkles className="h-6 w-6" />}
        title={totalCount === 0 ? "暂无资源订阅" : "当前筛选下暂无订阅"}
        description={
          totalCount === 0
            ? "点击「+ 订阅」搜索任意电影或剧集（支持片名 / TMDB ID / 豆瓣链接），即可创建 Cloud-First 自动追更订阅。"
            : "尝试切换到「全部」或清空片名筛选词查看完整列表。"
        }
      >
        {totalCount === 0 && (
          <Button size="sm" className="rounded-full" onClick={onOpenDiscover}>
            <Plus className="h-3.5 w-3.5" />
            搜索并订阅影视
          </Button>
        )}
      </EmptyState>
    )
  }

  const todayStr = getLocalTodayString()

  if (viewMode === "poster") {
    return (
      <div className="grid grid-cols-2 gap-4 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-5 xl:grid-cols-6">
        {subscriptions.map(sub => {
          const total = sub.total_units || 0
          const donePct = total > 0 ? Math.min(100, Math.round((sub.fulfilled_units / total) * 100)) : 0
          const waitPct = total > 0 ? Math.min(100 - donePct, Math.round((sub.waiting_units / total) * 100)) : 0
          const stMeta = subscriptionStatusMeta(sub.status)
          const isWaitingLive = sub.waiting_units > 0 && Boolean(sub.next_expected_import_at)
          const isSelected = selectedIds.has(sub.id)
          const isSearching = searchingIds.has(sub.id)

          let liveHint = ""
          if (isSearching) {
            liveHint = "后台搜源中..."
          } else if (isWaitingLive) {
            liveHint = `预计 ${formatCountdown(sub.next_expected_import_at)}`
          } else if (sub.upgrading_units) {
            liveHint = `洗版 ${sub.upgrading_units} 集`
          } else if (sub.pending_hints && sub.pending_hints.length > 0) {
            liveHint = `站点已出 ${sub.pending_hints[0].suggested} 集`
          } else if (sub.next_episode) {
            const isTodayAir = sub.next_episode.air_date === todayStr
            const dateLabel = formatShortAirDate(sub.next_episode.air_date, todayStr)
            const epLabel = formatEpisodeLabel(sub.kind, sub.next_episode.season_number, sub.next_episode.episode_number)
            liveHint = isTodayAir ? `今日 ${epLabel}` : `${dateLabel} ${epLabel}`
          } else if (sub.missing_units > 0) {
            liveHint = `缺口 ${sub.missing_units} 单元`
          }

          return (
            <article
              key={sub.id}
              onClick={() => {
                if (batchMode) {
                  onToggleSelect(sub.id)
                  return
                }
                onOpenDetail(sub.id)
              }}
              className="group flex flex-col cursor-pointer"
            >
              {/* 2:3 Cinematic Poster Container */}
              <div
                className={cn(
                  "relative aspect-[2/3] w-full overflow-hidden rounded-[15px] border bg-muted shadow-[0_8px_22px_rgba(0,0,0,0.18)] transition-all duration-200 group-hover:-translate-y-1 group-hover:shadow-[0_14px_30px_rgba(0,0,0,0.28)]",
                  isSelected ? "border-primary ring-2 ring-primary/40" : "border-border group-hover:border-[var(--hg-hairline-strong)]",
                )}
              >
                {sub.poster_path ? (
                  <img
                    src={`${TMDB_IMAGE_BASE}${sub.poster_path}`}
                    alt={sub.title}
                    loading="lazy"
                    decoding="async"
                    className="h-full w-full object-cover transition-transform duration-300 group-hover:scale-[1.04]"
                  />
                ) : (
                  <div className="flex h-full w-full flex-col items-center justify-center gap-2 bg-gradient-to-br from-[var(--mdy-accent)]/25 to-[#6d5dfc]/25 p-4 text-center text-muted-foreground">
                    {sub.kind === "movie" ? <Film className="h-7 w-7 opacity-75" /> : <Tv className="h-7 w-7 opacity-75" />}
                    <span className="line-clamp-2 text-xs font-semibold text-foreground/85">{sub.title}</span>
                  </div>
                )}

                {/* Top Frosted Badges */}
                <span className="absolute left-2 top-2 inline-flex items-center gap-1 rounded-full border border-white/15 bg-black/55 px-2 py-0.5 text-[10px] font-semibold text-white backdrop-blur-md">
                  <span className={cn("h-1.5 w-1.5 rounded-full", stMeta.dotClass)} />
                  {stMeta.label}
                </span>

                {batchMode ? (
                  <input
                    type="checkbox"
                    checked={isSelected}
                    readOnly
                    className="pointer-events-none absolute right-2 top-2 h-4.5 w-4.5 accent-primary"
                  />
                ) : (
                  <span className="absolute right-2 top-2 rounded-full border border-white/15 bg-black/55 px-2 py-0.5 font-mono text-[10px] font-semibold text-white/95 tabular-nums backdrop-blur-md">
                    {sub.fulfilled_units}/{sub.total_units}
                  </span>
                )}

                {/* Hover Quick Actions Pill (Desktop) */}
                {!batchMode && (
                  <div
                    className="absolute inset-x-2 top-1/2 flex -translate-y-1/2 items-center justify-center gap-1.5 opacity-0 transition-opacity duration-150 group-hover:opacity-100"
                    onClick={e => e.stopPropagation()}
                  >
                    <button
                      type="button"
                      title={isSearching ? "后台搜源中..." : "立即搜源"}
                      disabled={isSearching}
                      onClick={() => onSearchNow(sub)}
                      className="flex h-8 w-8 items-center justify-center rounded-full border border-white/20 bg-black/65 text-white backdrop-blur-md transition-transform hover:scale-105 hover:bg-[var(--mdy-btn-primary)] cursor-pointer"
                    >
                      <Zap className={cn("h-3.5 w-3.5", isSearching && "animate-pulse")} />
                    </button>
                    <button
                      type="button"
                      title={sub.status === "paused" ? "恢复订阅" : "暂停订阅"}
                      onClick={() => onTogglePause(sub)}
                      className="flex h-8 w-8 items-center justify-center rounded-full border border-white/20 bg-black/65 text-white backdrop-blur-md transition-transform hover:scale-105 hover:bg-black/85 cursor-pointer"
                    >
                      {sub.status === "paused" ? <Play className="h-3.5 w-3.5" /> : <Pause className="h-3.5 w-3.5" />}
                    </button>
                    <button
                      type="button"
                      title="删除订阅"
                      onClick={() => onRequestDelete({ id: sub.id, title: sub.title })}
                      className="flex h-8 w-8 items-center justify-center rounded-full border border-white/20 bg-black/65 text-white backdrop-blur-md transition-transform hover:scale-105 hover:bg-destructive cursor-pointer"
                    >
                      <Trash2 className="h-3.5 w-3.5" />
                    </button>
                  </div>
                )}

                {/* Bottom Scrim + Live Hint + Progress Bar */}
                <div className="pointer-events-none absolute inset-x-0 bottom-0 bg-gradient-to-t from-black/85 via-black/45 to-transparent px-2.5 pb-2.5 pt-8">
                  {liveHint && (
                    <div className="mb-1.5 truncate text-[10.5px] font-medium text-white/95 drop-shadow-xs">
                      {liveHint}
                    </div>
                  )}
                  <div className="flex h-1 w-full gap-[1px] overflow-hidden rounded-full bg-white/25">
                    {donePct > 0 && (
                      <div
                        className="h-full rounded-full bg-gradient-to-r from-[var(--mdy-accent)] to-emerald-400 transition-all duration-300"
                        style={{ width: `${donePct}%` }}
                      />
                    )}
                    {waitPct > 0 && (
                      <div
                        className="hg-stripe-waiting h-full rounded-full transition-all duration-300"
                        style={{ width: `${waitPct}%` }}
                      />
                    )}
                  </div>
                </div>
              </div>

              {/* Poster Caption */}
              <div className="mt-2 min-w-0 px-0.5">
                <h3 className="truncate text-[13.5px] font-semibold tracking-[-0.015em] text-foreground" title={sub.title}>
                  {sub.title}
                </h3>
                <div className="mt-0.5 flex items-center justify-between gap-1.5 text-[11px] text-muted-foreground tabular-nums">
                  <span className="truncate" title={formatStorageCompactLabel(storages, sub.target_storage_id, defaultStorageId)}>
                    {sub.year > 0 ? `${sub.year} · ` : ""}
                    {formatStorageCompactLabel(storages, sub.target_storage_id, defaultStorageId)}
                  </span>
                  <span className="shrink-0 font-medium">{donePct}%</span>
                </div>
              </div>
            </article>
          )
        })}
      </div>
    )
  }

  return (
    <div className="grid gap-3.5 md:grid-cols-2 xl:grid-cols-3">
      {subscriptions.map(sub => {
        const total = sub.total_units || 0
        const donePct = total > 0 ? Math.min(100, Math.round((sub.fulfilled_units / total) * 100)) : 0
        const waitPct = total > 0 ? Math.min(100 - donePct, Math.round((sub.waiting_units / total) * 100)) : 0
        const stMeta = subscriptionStatusMeta(sub.status)
        const isWaitingLive = sub.waiting_units > 0 && Boolean(sub.next_expected_import_at)
        const isSelected = selectedIds.has(sub.id)
        const isSearching = searchingIds.has(sub.id)
        const ambientTint = isWaitingLive
          ? "from-sky-500/[0.08] via-transparent to-transparent"
          : sub.upgrading_units
            ? "from-violet-500/[0.08] via-transparent to-transparent"
            : stMeta.ambientClass

        return (
          <article
            key={sub.id}
            onClick={() => {
              if (batchMode) {
                onToggleSelect(sub.id)
                return
              }
              onOpenDetail(sub.id)
            }}
            className={cn(
              "group relative flex gap-2.5 sm:gap-3.5 overflow-hidden rounded-[18px] border bg-card p-2.5 sm:p-3.5 shadow-[var(--hg-shadow-card)] transition-all duration-200 cursor-pointer hover:-translate-y-0.5 hover:border-primary/35 hover:shadow-[0_10px_28px_rgba(0,0,0,0.08),0_2px_6px_rgba(0,0,0,0.04)] dark:hover:shadow-[0_14px_36px_rgba(0,0,0,0.55),0_0_0_1px_rgba(255,255,255,0.12)]",
              isSelected ? "border-primary ring-2 ring-primary/25" : "border-border",
            )}
          >
            <div className={cn("pointer-events-none absolute inset-0 bg-gradient-to-br opacity-90", ambientTint)} />

            {/* Poster with Frosted Status Pill */}
            <div className="relative h-[98px] w-[66px] sm:h-[118px] sm:w-[80px] shrink-0 overflow-hidden rounded-xl bg-muted shadow-[0_6px_16px_rgba(0,0,0,0.14)]">
              {sub.poster_path ? (
                <img
                  src={`${TMDB_THUMB_BASE}${sub.poster_path}`}
                  alt={sub.title}
                  loading="lazy"
                  decoding="async"
                  className="h-full w-full object-cover transition-transform duration-300 group-hover:scale-[1.04]"
                />
              ) : (
                <div className="flex h-full w-full items-center justify-center text-muted-foreground">
                  {sub.kind === "movie" ? <Film className="h-6 w-6" /> : <Tv className="h-6 w-6" />}
                </div>
              )}
              <span className="absolute left-1.5 top-1.5 inline-flex items-center gap-1 rounded-md border border-white/20 bg-slate-900/65 px-1.5 py-0.5 text-[9.5px] font-semibold text-white backdrop-blur-md">
                <span className={cn("h-1.5 w-1.5 rounded-full", stMeta.dotClass)} />
                {stMeta.label}
              </span>
              {batchMode && (
                <input
                  type="checkbox"
                  checked={isSelected}
                  readOnly
                  className="pointer-events-none absolute right-1.5 top-1.5 h-4 w-4 accent-primary"
                />
              )}
            </div>

            {/* Right Metadata + Progress Column */}
            <div className="relative z-10 flex min-w-0 flex-1 flex-col justify-between">
              <div className="min-w-0">
                <div className="flex items-center justify-between gap-2">
                  <div className="flex min-w-0 items-center gap-1.5 overflow-hidden">
                    <span
                      className={cn(
                        "inline-flex max-w-[92px] sm:max-w-[116px] shrink-0 items-center truncate rounded-full border px-2 py-0.5 text-[10.5px] font-medium",
                        sub.selection_mode === "rule"
                          ? "border-violet-500/25 bg-violet-500/10 text-violet-600 dark:text-violet-400"
                          : "border-border bg-background/80 text-muted-foreground",
                      )}
                    >
                      {sub.selection_mode === "smart" ? "智能模式" : sub.rule_set_name || "规则组"}
                    </span>
                    <span
                      className="inline-flex min-w-0 items-center truncate rounded-full border border-border bg-background/80 px-2 py-0.5 text-[10.5px] font-medium text-muted-foreground"
                      title={`目标云盘：${formatStorageCompactLabel(storages, sub.target_storage_id, defaultStorageId)}`}
                    >
                      {formatStorageCompactLabel(storages, sub.target_storage_id, defaultStorageId)}
                    </span>
                  </div>
                  {sub.year > 0 && (
                    <span className="shrink-0 text-[11px] font-medium text-muted-foreground tabular-nums">
                      {sub.year}
                    </span>
                  )}
                </div>

                <h3
                  className="mt-1.5 truncate text-[14.5px] font-semibold tracking-[-0.015em] text-foreground"
                  title={sub.title}
                >
                  {sub.title}
                </h3>

                {/* Actionable live hint */}
                <div className="mt-1.5 min-h-[22px] flex items-center">
                  {isSearching ? (
                    <span className="inline-flex max-w-full items-center gap-1 rounded-lg bg-primary/12 px-2 py-0.5 text-[11px] font-semibold text-primary">
                      <Zap className="h-3 w-3 shrink-0 animate-pulse" />
                      <span className="truncate">后台搜源中...</span>
                    </span>
                  ) : isWaitingLive ? (
                    <span className="inline-flex max-w-full items-center gap-1 rounded-lg bg-sky-500/12 px-2 py-0.5 text-[11px] font-semibold text-sky-600 dark:text-sky-400">
                      <Clock className="h-3 w-3 shrink-0" />
                      <span className="truncate">预计入库：{formatCountdown(sub.next_expected_import_at)}</span>
                    </span>
                  ) : sub.upgrading_units ? (
                    <span className="inline-flex max-w-full items-center gap-1 rounded-lg bg-violet-500/12 px-2 py-0.5 text-[11px] font-semibold text-violet-600 dark:text-violet-400">
                      <ArrowUpCircle className="h-3 w-3 shrink-0" />
                      <span className="truncate">正在无痛洗版 {sub.upgrading_units} 单元</span>
                    </span>
                  ) : sub.pending_hints && sub.pending_hints.length > 0 ? (
                    <span className="inline-flex max-w-full items-center gap-1 rounded-lg bg-amber-500/12 px-2 py-0.5 text-[11px] font-semibold text-amber-600 dark:text-amber-400">
                      <span className="truncate">站点已出 {sub.pending_hints[0].suggested} 集 · 点此扩展</span>
                    </span>
                  ) : sub.next_episode ? (
                    (() => {
                      const isTodayAir = sub.next_episode.air_date === todayStr
                      const dateLabel = formatShortAirDate(sub.next_episode.air_date, todayStr)
                      const epLabel = formatEpisodeLabel(sub.kind, sub.next_episode.season_number, sub.next_episode.episode_number)
                      return (
                        <span
                          className={cn(
                            "inline-flex max-w-full items-center gap-1 rounded-lg px-2 py-0.5 text-[11px] font-semibold",
                            isTodayAir
                              ? "bg-emerald-500/14 text-emerald-700 dark:text-emerald-300"
                              : "bg-secondary text-foreground",
                          )}
                          title={
                            sub.next_episode.name
                              ? `${sub.next_episode.air_date} ${epLabel} · ${sub.next_episode.name}`
                              : `${sub.next_episode.air_date} ${epLabel}`
                          }
                        >
                          <Calendar className="h-3 w-3 shrink-0" />
                          <span className="truncate tabular-nums">
                            {isTodayAir ? `今日更新 ${epLabel}` : `${dateLabel} 更新 ${epLabel}`}
                          </span>
                        </span>
                      )
                    })()
                  ) : sub.missing_units > 0 ? (
                    <span className="truncate text-[11.5px] text-muted-foreground">
                      自动补搜中 · 缺 {sub.missing_units} 单元
                    </span>
                  ) : (
                    <span className="truncate text-[11.5px] text-muted-foreground">
                      Cloud STRM 与 Emby 影子库就绪
                    </span>
                  )}
                </div>
              </div>

              <div className="mt-2 space-y-1.5">
                <div className="flex items-baseline justify-between text-[11.5px] tabular-nums">
                  <span className="font-semibold text-foreground">
                    {sub.fulfilled_units}/{sub.total_units}
                    <span className="ml-1 font-normal text-muted-foreground">已入库</span>
                  </span>
                  <span className="text-[11px] font-medium text-muted-foreground">{donePct}%</span>
                </div>

                <div
                  className="flex h-1.5 w-full gap-[1.5px] overflow-hidden rounded-full bg-muted"
                  title={`已入库 ${sub.fulfilled_units} · 等待 ${sub.waiting_units} · 缺口 ${sub.missing_units}`}
                >
                  {donePct > 0 && (
                    <div
                      className="h-full rounded-full bg-gradient-to-r from-emerald-500 to-green-500 transition-all duration-300"
                      style={{ width: `${donePct}%` }}
                    />
                  )}
                  {waitPct > 0 && (
                    <div
                      className="hg-stripe-waiting h-full rounded-full transition-all duration-300"
                      style={{ width: `${waitPct}%` }}
                    />
                  )}
                </div>

                <div className="flex flex-wrap items-center justify-between gap-x-2 gap-y-1 pt-0.5 text-[11px] text-muted-foreground">
                  <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-0.5 tabular-nums">
                    {sub.missing_units > 0 && (
                      <span className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap">
                        <span className="h-1.5 w-1.5 rounded-full bg-amber-500" />
                        缺口 {sub.missing_units}
                      </span>
                    )}
                    {sub.waiting_units > 0 && (
                      <span className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap">
                        <span className="h-1.5 w-1.5 rounded-full bg-sky-500" />
                        等待 {sub.waiting_units}
                      </span>
                    )}
                    {sub.missing_units === 0 && sub.waiting_units === 0 && (
                      <span className="whitespace-nowrap">目标已达标</span>
                    )}
                  </div>

                  <div
                    className="ml-auto flex shrink-0 items-center gap-0.5 opacity-85 transition-opacity sm:opacity-50 sm:group-hover:opacity-100"
                    onClick={e => e.stopPropagation()}
                  >
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      className="h-7 w-7 sm:h-6.5 sm:w-6.5"
                      title={isSearching ? "后台搜源中..." : "立即搜源"}
                      disabled={isSearching}
                      onClick={() => onSearchNow(sub)}
                    >
                      <Zap className={cn("h-3.5 w-3.5 sm:h-3 sm:w-3", isSearching && "animate-pulse text-primary")} />
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      className="h-7 w-7 sm:h-6.5 sm:w-6.5"
                      title={sub.status === "paused" ? "恢复订阅" : "暂停订阅"}
                      onClick={() => onTogglePause(sub)}
                    >
                      {sub.status === "paused" ? (
                        <Play className="h-3.5 w-3.5 sm:h-3 sm:w-3" />
                      ) : (
                        <Pause className="h-3.5 w-3.5 sm:h-3 sm:w-3" />
                      )}
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      className="h-7 w-7 sm:h-6.5 sm:w-6.5 text-muted-foreground hover:bg-destructive/12 hover:text-destructive"
                      title="删除订阅"
                      onClick={() => onRequestDelete({ id: sub.id, title: sub.title })}
                    >
                      <Trash2 className="h-3.5 w-3.5 sm:h-3 sm:w-3" />
                    </Button>
                  </div>
                </div>
              </div>
            </div>
          </article>
        )
      })}
    </div>
  )
}
