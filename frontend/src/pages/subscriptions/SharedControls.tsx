import { ArrowDown, ArrowUp } from "lucide-react"
import { cn } from "@/lib/utils"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { DELIVERY_LABELS, moveOrderStep } from "./constants"
import type { PrepareSeasonSummary } from "./types"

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

export function DeliveryOrderEditor({
  order,
  onChange,
  label = "五级 Cloud-First 获取顺序",
}: {
  order: string[]
  onChange: (next: string[]) => void
  label?: string
}) {
  return (
    <div className="space-y-1.5">
      {label && <span className="text-xs font-medium text-foreground">{label}</span>}
      <div className="space-y-1">
        {order.map((step, idx) => (
          <div
            key={step}
            className="flex items-center justify-between gap-2 rounded-lg border border-border/70 bg-background/80 px-2.5 py-1.5 text-xs"
          >
            <span className="font-medium text-foreground">
              {idx + 1}. {DELIVERY_LABELS[step] || step}
            </span>
            <div className="flex items-center gap-1">
              <Button
                type="button"
                variant="ghost"
                size="icon-sm"
                className="h-6 w-6"
                disabled={idx === 0}
                onClick={() => onChange(moveOrderStep(order, idx, -1))}
                title="上移"
              >
                <ArrowUp className="h-3 w-3" />
              </Button>
              <Button
                type="button"
                variant="ghost"
                size="icon-sm"
                className="h-6 w-6"
                disabled={idx === order.length - 1}
                onClick={() => onChange(moveOrderStep(order, idx, 1))}
                title="下移"
              >
                <ArrowDown className="h-3 w-3" />
              </Button>
            </div>
          </div>
        ))}
      </div>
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
