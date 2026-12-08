/**
 * 播放监控页面的复用展示组件（头像 / 指标卡 / 空状态）。
 *
 * 拆分自 `PlaybackMonitor.tsx`：纯搬迁，标记与样式类名保持原样。
 */
import { useEffect, useState, type ElementType } from "react"
import { Card, CardContent, CardTitle } from "@/components/ui/card"
import { playbackAvatarLabel } from "./format"
import { playbackSessionCardClass } from "./constants"

export function PlaybackUserAvatar({ userName, avatarURL }: { userName: string; avatarURL?: string }) {
  const [failed, setFailed] = useState(false)
  useEffect(() => setFailed(false), [avatarURL])

  const className = "flex h-8 w-8 shrink-0 items-center justify-center rounded-full bg-primary/10 text-xs font-semibold text-primary"
  if (avatarURL && !failed) {
    return <img src={avatarURL} alt="" className={`${className} object-cover`} loading="lazy" decoding="async" onError={() => setFailed(true)} />
  }
  return <div aria-hidden="true" className={className}>{playbackAvatarLabel(userName)}</div>
}

export function StatCard({ icon: Icon, label, value, hint, variant = "primary" }: { icon: ElementType; label: string; value: number | string; hint?: string; variant?: "primary" | "success" | "warning" | "destructive" | "teal" }) {
  const accentClass = {
    primary: "bg-primary/10 text-primary",
    success: "bg-success/10 text-success",
    warning: "bg-warning/10 text-warning",
    destructive: "bg-destructive/10 text-destructive",
    teal: "bg-muted text-foreground",
  }[variant]
  return (
    <Card className={`${playbackSessionCardClass} h-[76px] overflow-hidden transition-transform hover:-translate-y-0.5`}>
      <CardContent className="flex h-full items-center justify-between gap-3 !px-4 !py-3">
        <div className="flex min-w-0 items-center gap-2">
          <div className={`flex h-8 w-8 shrink-0 items-center justify-center rounded-lg ${accentClass}`}>
            <Icon className="h-4 w-4" />
          </div>
          <CardTitle className="truncate text-sm font-medium text-muted-foreground">{label}</CardTitle>
        </div>
        <div className="shrink-0 text-right">
          <div className="text-xl font-semibold tracking-tight text-foreground">{value}</div>
          {hint && <p className="mt-0.5 truncate text-xs text-muted-foreground">{hint}</p>}
        </div>
      </CardContent>
    </Card>
  )
}

export function EmptyState({ icon: Icon, text }: { icon: ElementType; text: string }) {
  return (
    <div className="flex min-h-40 flex-col items-center justify-center gap-3 rounded-lg border border-dashed border-border/70 bg-background/35 text-muted-foreground">
      <Icon className="h-8 w-8" />
      <span className="text-sm">{text}</span>
    </div>
  )
}
