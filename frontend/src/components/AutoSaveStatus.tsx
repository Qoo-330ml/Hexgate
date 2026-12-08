import { AlertCircle, Check, Loader2 } from "lucide-react"
import { cn } from "@/lib/utils"
import type { AutoSaveStatus as AutoSaveState } from "@/lib/autoSave"

const statusText: Record<AutoSaveState, string> = {
  idle: "",
  pending: "等待保存",
  saving: "保存中",
  saved: "已自动保存",
  error: "保存失败，修改未保存",
}

export function AutoSaveStatus({ status, className }: { status: AutoSaveState; className?: string }) {
  if (status === "idle") return null

  const Icon = status === "saving" ? Loader2 : status === "error" ? AlertCircle : status === "saved" ? Check : null
  return (
    <span
      role="status"
      className={cn(
        "inline-flex items-center gap-1.5 text-xs text-muted-foreground",
        status === "error" && "text-destructive",
        status === "saved" && "text-success",
        className,
      )}
    >
      {Icon && <Icon className={cn("h-3.5 w-3.5", status === "saving" && "animate-spin")} />}
      {statusText[status]}
    </span>
  )
}
