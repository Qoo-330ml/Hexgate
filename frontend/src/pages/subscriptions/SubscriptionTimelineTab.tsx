import { useMemo } from "react"
import { Badge } from "@/components/ui/badge"
import { formatFriendlyActivitySummary, formatFriendlyHexPoolReason } from "@/lib/hexpoolErrors"
import { DELIVERY_LABELS, formatActivityEventLabel } from "./constants"
import type { SubscriptionActivity, SubscriptionAttempt } from "./types"

type UnifiedTimelineItem =
  | {
      key: string
      kind: "attempt"
      ts: number
      timeText: string
      attempt: SubscriptionAttempt
    }
  | {
      key: string
      kind: "activity"
      ts: number
      timeText: string
      activity: SubscriptionActivity
    }

function formatAttemptUnits(unitsJson: string): string {
  if (!unitsJson) return ""
  try {
    const parsed: unknown = JSON.parse(unitsJson)
    if (Array.isArray(parsed)) {
      return parsed
        .map(u => {
          if (typeof u === "string") return u
          if (u && typeof u === "object") {
            const obj = u as Record<string, unknown>
            const s = Number(obj.season_number ?? obj.season ?? 0)
            const e = Number(obj.episode_number ?? obj.episode ?? 0)
            if (s > 0 && e > 0) return `S${String(s).padStart(2, "0")}E${String(e).padStart(2, "0")}`
            if (e > 0) return `E${String(e).padStart(2, "0")}`
          }
          return ""
        })
        .filter(Boolean)
        .join(", ")
    }
  } catch {
    // ignore malformed json
  }
  return ""
}

function attemptStatusMeta(status: string, blacklisted: boolean): { label: string; variant: "success" | "warning" | "blue" | "destructive" | "default" } {
  if (blacklisted) return { label: "已拉黑", variant: "destructive" }
  switch (status) {
    case "succeeded":
    case "completed":
    case "fulfilled":
      return { label: "已成功", variant: "success" }
    case "failed":
    case "error":
    case "stalled":
      return { label: status === "stalled" ? "卡死" : "失败", variant: "destructive" }
    case "submitting":
      return { label: "提交中", variant: "blue" }
    case "downloading":
      return { label: "下载中", variant: "blue" }
    case "uploading":
      return { label: "上传中", variant: "blue" }
    case "organizing":
      return { label: "整理中", variant: "blue" }
    case "trial":
      return { label: "试用测速", variant: "blue" }
    default:
      return { label: status || "处理中", variant: "default" }
  }
}

type SubscriptionTimelineTabProps = {
  attempts: SubscriptionAttempt[]
  activities: SubscriptionActivity[]
}

export function SubscriptionTimelineTab({ attempts, activities }: SubscriptionTimelineTabProps) {
  const unifiedTimeline = useMemo<UnifiedTimelineItem[]>(() => {
    const items: UnifiedTimelineItem[] = []
    for (const a of attempts) {
      const ts = new Date(a.updated_at || a.created_at).getTime() || 0
      items.push({
        key: `att-${a.id}`,
        kind: "attempt",
        ts,
        timeText: new Date(a.updated_at || a.created_at).toLocaleString(),
        attempt: a,
      })
    }
    for (const act of activities) {
      const ts = new Date(act.updated_at || act.created_at).getTime() || 0
      items.push({
        key: `act-${act.id}`,
        kind: "activity",
        ts,
        timeText: new Date(act.updated_at || act.created_at).toLocaleString(),
        activity: act,
      })
    }
    return items.sort((a, b) => b.ts - a.ts)
  }, [activities, attempts])

  return (
    <div className="space-y-4">
      <div className="space-y-2.5 rounded-xl border border-border bg-card p-3.5 shadow-[var(--hg-shadow-card)]">
        <div className="flex flex-wrap items-center justify-between gap-1.5">
          <h3 className="font-semibold text-foreground">统一投放与事件流水</h3>
          <span className="text-[11px] text-muted-foreground tabular-nums">
            投放尝试 {attempts.length} 条 · 事件 {activities.length} 条
          </span>
        </div>
        {unifiedTimeline.length === 0 ? (
          <p className="py-4 text-center text-muted-foreground">暂无投放尝试或活动记录</p>
        ) : (
          <div className="space-y-2">
            {unifiedTimeline.map(item => {
              if (item.kind === "attempt") {
                const a = item.attempt
                const units = formatAttemptUnits(a.units_json)
                const meta = attemptStatusMeta(a.status, a.blacklisted)
                return (
                  <div key={item.key} className="space-y-1 rounded-xl border border-border/70 bg-background/70 p-2.5">
                    <div className="flex flex-wrap items-center justify-between gap-1.5">
                      <div className="flex flex-wrap items-center gap-1.5">
                        {units && <strong className="text-foreground">{units}</strong>}
                        <Badge variant="outline" className="text-[10px]">
                          {DELIVERY_LABELS[a.delivery_method] || a.delivery_method}
                        </Badge>
                        <Badge variant={meta.variant} className="text-[10px]">{meta.label}</Badge>
                      </div>
                      <span className="text-[10px] text-muted-foreground">{item.timeText}</span>
                    </div>
                    {a.failure_reason && (
                      <p className="text-[11px] text-rose-600 dark:text-rose-400">
                        原因：{formatFriendlyHexPoolReason(a.failure_reason, "receive")}
                      </p>
                    )}
                    <div className="flex min-w-0 flex-wrap gap-x-3 gap-y-0.5 text-[10.5px] text-muted-foreground">
                      {a.target_storage_id && <span>目标云盘：{a.target_storage_id}</span>}
                      {a.remote_path && <span className="min-w-0 max-w-full break-all">远端：{a.remote_path}</span>}
                      {!a.remote_path && a.save_path && <span className="min-w-0 max-w-full break-all">路径：{a.save_path}</span>}
                      {a.info_hash && <span className="font-mono">Hash:{a.info_hash.slice(0, 10)}</span>}
                    </div>
                  </div>
                )
              }
              const act = item.activity
              return (
                <div key={item.key} className="rounded-xl border border-border/70 bg-background/70 p-2.5">
                  <div className="flex flex-wrap items-center justify-between gap-1.5">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <Badge variant="outline" className="text-[10px]">
                        {formatActivityEventLabel(act.event_type)}
                      </Badge>
                      {act.repeat_count > 1 && (
                        <Badge variant="default" className="text-[10px]">×{act.repeat_count}（24h 折叠）</Badge>
                      )}
                    </div>
                    <span className="text-[10px] text-muted-foreground">{item.timeText}</span>
                  </div>
                  <p className="mt-1 text-foreground">
                    {formatFriendlyActivitySummary(act.summary, act.event_type)}
                  </p>
                </div>
              )
            })}
          </div>
        )}
      </div>
    </div>
  )
}
