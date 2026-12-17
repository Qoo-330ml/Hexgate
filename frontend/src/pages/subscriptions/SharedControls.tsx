import { Check, Zap } from "lucide-react"
import { cn } from "@/lib/utils"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  sortSubscriptionSources,
  subscriptionSourceTypeMeta,
} from "./constants"
import type { PrepareSeasonSummary, PrepareSourceOption } from "./types"

export function SubscriptionStatusBadge({ status }: { status: string }) {
  switch (status) {
    case "active":
      return <Badge className="bg-emerald-500/15 text-emerald-600 dark:text-emerald-400 border-emerald-500/30">追更中</Badge>
    case "paused":
      return <Badge variant="default">已暂停</Badge>
    case "completed":
      return <Badge className="bg-sky-500/15 text-sky-600 dark:text-sky-400 border-sky-500/30">已收齐</Badge>
    default:
      return <Badge variant="outline">{status}</Badge>
  }
}

export function SeasonChipsPicker({
  seasons,
  selected,
  onChange,
  label = "追踪季数",
}: {
  seasons: PrepareSeasonSummary[]
  selected: number[]
  onChange: (next: number[]) => void
  label?: string
}) {
  if (seasons.length === 0) return null
  const allNums = seasons.map(s => s.season_number)
  const latestNum = allNums[allNums.length - 1]
  return (
    <div className="space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span className="text-xs font-medium text-foreground">{label}</span>
        <div className="flex items-center gap-1.5">
          <Button type="button" size="xs" variant="outline" onClick={() => onChange([...allNums].sort((a, b) => a - b))}>
            全选
          </Button>
          <Button type="button" size="xs" variant="outline" onClick={() => onChange(latestNum ? [latestNum] : [])}>
            仅最新季
          </Button>
          <Button type="button" size="xs" variant="ghost" onClick={() => onChange([])}>
            清空
          </Button>
        </div>
      </div>
      <div className="flex flex-wrap gap-2">
        {seasons.map(s => {
          const active = selected.includes(s.season_number)
          return (
            <button
              key={s.season_number}
              type="button"
              onClick={() =>
                onChange(
                  active
                    ? selected.filter(n => n !== s.season_number)
                    : [...selected, s.season_number].sort((a, b) => a - b)
                )
              }
              className={cn(
                "rounded-xl border px-2.5 py-1.5 text-left text-xs transition-colors cursor-pointer",
                active
                  ? "border-primary bg-primary/10 text-foreground"
                  : "border-border bg-background text-muted-foreground hover:border-primary/40"
              )}
            >
              <div className="font-medium">
                S{String(s.season_number).padStart(2, "0")} · {s.name || `第 ${s.season_number} 季`}
              </div>
              <div className="text-[10px] text-muted-foreground">
                共 {s.episode_count} 集 · Emby 已有 {s.emby_owned} 集
              </div>
            </button>
          )
        })}
      </div>
    </div>
  )
}

export function SourceChipsPicker({
  sources,
  selected,
  onChange,
  label = "订阅源",
  emptyHint = "当前未启用任何订阅源，可先创建订阅并在「源插件」或 HexPool 中启用",
}: {
  sources: PrepareSourceOption[]
  selected: string[]
  onChange: (next: string[]) => void
  label?: string
  emptyHint?: string
}) {
  const ordered = sortSubscriptionSources(sources)
  const selectedSet = new Set(selected)
  const allIds = ordered.map(s => s.id)
  const selectedCount = ordered.filter(s => selectedSet.has(s.id)).length
  const allSelected = ordered.length > 0 && selectedCount === ordered.length

  // Group counts for quick category toggles when a category has multiple instances (e.g. multiple PT sites)
  const multiGroups = (() => {
    const map = new Map<string, { type: string; label: string; ids: string[] }>()
    for (const src of ordered) {
      const ptype = (src.plugin_type || "other").trim().toLowerCase()
      const meta = subscriptionSourceTypeMeta(ptype)
      const existing = map.get(ptype)
      if (existing) {
        existing.ids.push(src.id)
      } else {
        map.set(ptype, { type: ptype, label: meta.short, ids: [src.id] })
      }
    }
    return Array.from(map.values()).filter(g => g.ids.length > 1)
  })()

  const toggleOne = (id: string) => {
    if (selectedSet.has(id)) {
      onChange(selected.filter(item => item !== id))
    } else {
      onChange([...selected, id])
    }
  }

  const toggleGroup = (ids: string[]) => {
    const allInGroupSelected = ids.every(id => selectedSet.has(id))
    if (allInGroupSelected) {
      const drop = new Set(ids)
      onChange(selected.filter(id => !drop.has(id)))
    } else {
      const merged = new Set(selected)
      for (const id of ids) merged.add(id)
      onChange(allIds.filter(id => merged.has(id)))
    }
  }

  return (
    <div className="space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <span className="text-xs font-medium text-foreground">{label}</span>
          {ordered.length > 0 && (
            <span
              className={cn(
                "rounded-full px-2 py-0.5 text-[10px] font-medium tabular-nums",
                selectedCount === 0
                  ? "bg-amber-500/15 text-amber-700 dark:text-amber-300"
                  : allSelected
                    ? "bg-primary/10 text-primary"
                    : "bg-secondary text-muted-foreground"
              )}
            >
              {selectedCount === 0
                ? "未选择"
                : allSelected
                  ? `全选 ${ordered.length}/${ordered.length}`
                  : `已选 ${selectedCount}/${ordered.length}`}
            </span>
          )}
        </div>
        {ordered.length > 0 && (
          <div className="flex flex-wrap items-center gap-1.5">
            {multiGroups.map(group => {
              const count = group.ids.filter(id => selectedSet.has(id)).length
              const active = count === group.ids.length
              return (
                <Button
                  key={group.type}
                  type="button"
                  size="xs"
                  variant={active ? "secondary" : "outline"}
                  onClick={() => toggleGroup(group.ids)}
                  title={active ? `点击取消全部 ${group.label}` : `点击全选 ${group.label}`}
                >
                  {group.label} {count}/{group.ids.length}
                </Button>
              )
            })}
            <Button
              type="button"
              size="xs"
              variant="outline"
              disabled={allSelected}
              onClick={() => onChange(allIds)}
            >
              全选
            </Button>
            <Button
              type="button"
              size="xs"
              variant="ghost"
              disabled={selectedCount === 0}
              onClick={() => onChange([])}
            >
              清空
            </Button>
          </div>
        )}
      </div>

      {ordered.length === 0 ? (
        <div className="rounded-xl border border-dashed border-border/80 bg-muted/20 px-3 py-2 text-[11px] text-muted-foreground">
          {emptyHint}
        </div>
      ) : (
        <>
          <div className="flex flex-wrap gap-1.5">
            {ordered.map(src => {
              const active = selectedSet.has(src.id)
              const meta = subscriptionSourceTypeMeta(src.plugin_type)
              const isHexPool = src.id.toLowerCase() === "hexpool" || src.plugin_type.toLowerCase() === "hexpool"
              const showTypeTag = !isHexPool && !src.name.toLowerCase().includes(meta.short.toLowerCase())
              return (
                <button
                  key={src.id}
                  type="button"
                  onClick={() => toggleOne(src.id)}
                  title={`${meta.groupLabel} · ${src.name}（点击${active ? "取消" : "勾选"}）`}
                  className={cn(
                    "inline-flex items-center gap-1.5 rounded-xl border px-2.5 py-1 text-[11px] font-medium transition-colors cursor-pointer",
                    active
                      ? isHexPool
                        ? "border-emerald-500/45 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300"
                        : "border-primary/45 bg-primary/10 text-foreground"
                      : "border-border bg-background text-muted-foreground opacity-70 hover:border-primary/40 hover:opacity-100"
                  )}
                >
                  {isHexPool ? (
                    <Zap className="h-3 w-3 shrink-0" />
                  ) : (
                    <span
                      className={cn(
                        "flex h-3.5 w-3.5 shrink-0 items-center justify-center rounded-full border",
                        active
                          ? "border-primary bg-primary text-primary-foreground"
                          : "border-muted-foreground/40 bg-transparent"
                      )}
                    >
                      {active && <Check className="h-2.5 w-2.5" />}
                    </span>
                  )}
                  {showTypeTag && (
                    <span className={cn("rounded border px-1 py-0 text-[9.5px] leading-4", meta.badgeClass)}>
                      {meta.short}
                    </span>
                  )}
                  <span className="max-w-[140px] truncate">{src.name}</span>
                </button>
              )
            })}
          </div>
          {selectedCount === 0 && (
            <p className="text-[11px] text-amber-600 dark:text-amber-400">
              请至少选择一个订阅源后再提交
            </p>
          )}
        </>
      )}
    </div>
  )
}

export function ChipToggleGroup<T extends string | number>({
  options,
  selected,
  onToggle,
}: {
  options: Array<{ value: T; label: string }>
  selected: T[]
  onToggle: (value: T) => void
}) {
  return (
    <div className="flex flex-wrap gap-1.5">
      {options.map(opt => {
        const active = selected.includes(opt.value)
        return (
          <button
            key={String(opt.value)}
            type="button"
            onClick={() => onToggle(opt.value)}
            className={cn(
              "rounded-full border px-2.5 py-1 text-[11px] font-medium transition-colors cursor-pointer",
              active
                ? "border-primary bg-primary/12 text-primary"
                : "border-border bg-card text-muted-foreground hover:border-primary/40 hover:text-foreground"
            )}
          >
            {opt.label}
          </button>
        )
      })}
    </div>
  )
}
