import { useCallback, useEffect, useRef, useState } from "react"
import { AlertTriangle, Loader2, RefreshCw, Shield, X } from "lucide-react"
import { apiQuery } from "@/lib/query"
import { useToast } from "@/lib/toast"
import { getErrorMessage, type PluginManifest, type PluginUIEntry } from "@/lib/config"
import {
  collectHexgateThemeTokens,
  PLUGIN_BRIDGE_CHANNEL,
  PLUGIN_SANDBOX_ATTR,
  validateBridgeSaveConfigPayload,
  type BridgeMessageEnvelope,
} from "@/lib/pluginBridge"
import { cn } from "@/lib/utils"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"

export interface PluginSandboxFrameProps {
  pluginId: string
  instanceId?: string
  manifest?: Pick<PluginManifest, "id" | "display_name" | "version" | "ui_entry" | "actions"> | null
  title?: string
  initialHeight?: number
  onClose?: () => void
  onConfigSaved?: () => void
  className?: string
}

interface UITicketResponse {
  ticket: string
  plugin_id: string
  instance_id?: string
  entry_path: string
  entry_url: string
  ttl_seconds: number
  expires_at: string
  ui_entry?: PluginUIEntry
}

export default function PluginSandboxFrame({
  pluginId,
  instanceId,
  manifest,
  title,
  initialHeight,
  onClose,
  onConfigSaved,
  className,
}: PluginSandboxFrameProps) {
  const { toast } = useToast()
  const iframeRef = useRef<HTMLIFrameElement | null>(null)

  const [loading, setLoading] = useState(true)
  const [error, setError] = useState("")
  const [ticketInfo, setTicketInfo] = useState<UITicketResponse | null>(null)
  const [frameHeight, setFrameHeight] = useState<number>(
    initialHeight || manifest?.ui_entry?.height || 540,
  )
  const [frameNonce, setFrameNonce] = useState(0)

  const postToFrame = useCallback((type: string, payload?: unknown, id?: string) => {
    const targetWindow = iframeRef.current?.contentWindow
    if (!targetWindow) return
    const envelope: BridgeMessageEnvelope = {
      channel: PLUGIN_BRIDGE_CHANNEL,
      type,
      payload,
      ...(id ? { id } : {}),
    }
    // Sandboxed iframe without allow-same-origin has an opaque "null" origin,
    // so targetOrigin must be "*" while inbound messages strictly verify event.source === iframe.contentWindow.
    targetWindow.postMessage(envelope, "*")
  }, [])

  const pushThemeSync = useCallback(() => {
    postToFrame("theme", collectHexgateThemeTokens())
  }, [postToFrame])

  const pushInitPayload = useCallback(() => {
    const theme = collectHexgateThemeTokens()
    postToFrame("init", {
      plugin_id: pluginId,
      instance_id: instanceId || "",
      display_name: manifest?.display_name || pluginId,
      version: manifest?.version || "",
      ui_entry: ticketInfo?.ui_entry || manifest?.ui_entry || null,
      theme,
    })
  }, [instanceId, manifest, pluginId, postToFrame, ticketInfo])

  const mintTicket = useCallback(async () => {
    setLoading(true)
    setError("")
    try {
      const resp = await apiQuery<UITicketResponse>(
        `/api/plugins/${encodeURIComponent(pluginId)}/ui-ticket`,
        {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ instance_id: instanceId || "" }),
        },
      )
      setTicketInfo(resp)
      if (resp.ui_entry?.height && resp.ui_entry.height >= 240) {
        setFrameHeight(Math.min(1400, resp.ui_entry.height))
      }
      setFrameNonce(n => n + 1)
    } catch (err) {
      setTicketInfo(null)
      setError(getErrorMessage(err, "签发插件沙箱一次性票据失败"))
    } finally {
      setLoading(false)
    }
  }, [instanceId, pluginId])

  useEffect(() => {
    void mintTicket()
  }, [mintTicket])

  // Real-time MutationObserver syncing data-theme / .dark CSS tokens into the sandboxed iframe
  useEffect(() => {
    if (typeof document === "undefined" || typeof MutationObserver === "undefined") {
      return
    }
    const observer = new MutationObserver(() => {
      pushThemeSync()
    })
    observer.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ["class", "data-theme", "style"],
    })
    return () => observer.disconnect()
  }, [pushThemeSync])

  // Bidirectional postMessage Bridge handler
  useEffect(() => {
    const allowedActionIds = new Set<string>(
      (manifest?.actions ?? []).map(a => a.id).concat(["form_options"]),
    )

    const onMessage = async (event: MessageEvent) => {
      const frameWin = iframeRef.current?.contentWindow
      if (!frameWin || event.source !== frameWin) {
        return
      }
      const msg = event.data as Partial<BridgeMessageEnvelope> | null
      if (!msg || typeof msg !== "object" || msg.channel !== PLUGIN_BRIDGE_CHANNEL || typeof msg.type !== "string") {
        return
      }

      const reply = (ok: boolean, data?: unknown, errMsg?: string) => {
        if (!msg.id) return
        postToFrame("response", { ok, data, error: errMsg }, msg.id)
      }

      switch (msg.type) {
        case "ready": {
          pushInitPayload()
          pushThemeSync()
          reply(true, { ready: true })
          return
        }

        case "notify": {
          const p = (msg.payload || {}) as { text?: string; message?: string; variant?: string }
          const text = String(p.text || p.message || "").trim()
          if (text) {
            const variant = p.variant === "error" || p.variant === "success" ? p.variant : "info"
            toast({ text, variant })
          }
          reply(true)
          return
        }

        case "resize": {
          const p = (msg.payload || {}) as { height?: number }
          if (typeof p.height === "number" && Number.isFinite(p.height)) {
            setFrameHeight(Math.max(240, Math.min(1400, Math.round(p.height))))
          }
          reply(true)
          return
        }

        case "close": {
          reply(true)
          onClose?.()
          return
        }

        case "get_config": {
          if (!instanceId) {
            reply(false, undefined, "当前沙箱未绑定具体插件实例")
            return
          }
          try {
            const data = await apiQuery<Record<string, unknown>>(
              `/api/plugins/${encodeURIComponent(pluginId)}/instances/${encodeURIComponent(instanceId)}/ui-config`,
            )
            reply(true, data)
          } catch (err) {
            reply(false, undefined, getErrorMessage(err, "读取插件配置失败"))
          }
          return
        }

        case "save_config": {
          if (!instanceId) {
            reply(false, undefined, "当前沙箱未绑定具体插件实例")
            return
          }
          const validation = validateBridgeSaveConfigPayload(msg.payload)
          if (!validation.ok) {
            reply(false, undefined, validation.error)
            return
          }
          try {
            const data = await apiQuery<Record<string, unknown>>(
              `/api/plugins/${encodeURIComponent(pluginId)}/instances/${encodeURIComponent(instanceId)}/ui-config`,
              {
                method: "PATCH",
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify(validation.sanitized),
              },
            )
            onConfigSaved?.()
            reply(true, data)
          } catch (err) {
            reply(false, undefined, getErrorMessage(err, "保存插件配置失败"))
          }
          return
        }

        case "action": {
          const p = (msg.payload || {}) as { action?: string; params?: Record<string, unknown> }
          const actionId = String(p.action || "").trim()
          if (!actionId) {
            reply(false, undefined, "缺少 action 标识")
            return
          }
          if (manifest?.actions && manifest.actions.length > 0 && !allowedActionIds.has(actionId)) {
            reply(false, undefined, `动作 "${actionId}" 未在插件清单中声明，禁止执行`)
            return
          }
          try {
            const url = instanceId
              ? `/api/plugins/${encodeURIComponent(pluginId)}/instances/${encodeURIComponent(instanceId)}/actions/${encodeURIComponent(actionId)}`
              : `/api/plugins/${encodeURIComponent(pluginId)}/actions/${encodeURIComponent(actionId)}`
            const data = await apiQuery<Record<string, unknown>>(url, {
              method: "POST",
              headers: { "Content-Type": "application/json" },
              body: JSON.stringify({ params: p.params || {} }),
            })
            reply(true, data)
          } catch (err) {
            reply(false, undefined, getErrorMessage(err, `执行动作 ${actionId} 失败`))
          }
          return
        }

        default:
          reply(false, undefined, `不支持的 Bridge 消息类型: ${msg.type}`)
      }
    }

    window.addEventListener("message", onMessage)
    return () => window.removeEventListener("message", onMessage)
  }, [instanceId, manifest, onClose, onConfigSaved, pluginId, postToFrame, pushInitPayload, pushThemeSync, toast])

  const headerTitle = title || ticketInfo?.ui_entry?.title || manifest?.ui_entry?.title || manifest?.display_name || pluginId

  return (
    <div
      className={cn(
        "rounded-2xl border border-border/70 bg-card/70 backdrop-blur-xl overflow-hidden shadow-sm flex flex-col",
        className,
      )}
    >
      <div className="flex items-center justify-between gap-2 border-b border-border/60 bg-background/55 px-4 py-2.5">
        <div className="flex items-center gap-2 min-w-0">
          <span className="text-xs font-semibold text-foreground truncate">{headerTitle}</span>
          <Badge variant="success" className="h-5 px-2 text-[10px] font-normal gap-1 shrink-0">
            <Shield className="h-3 w-3" />
            沙箱隔离 · 无同源权限
          </Badge>
        </div>
        <div className="flex items-center gap-1 shrink-0">
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-7 px-2 text-xs text-muted-foreground"
            disabled={loading}
            title="重新签发 60s 一次性票据并重载"
            onClick={() => void mintTicket()}
          >
            {loading ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <RefreshCw className="h-3.5 w-3.5" />}
          </Button>
          {onClose && (
            <Button
              type="button"
              variant="ghost"
              size="icon"
              className="h-7 w-7 text-muted-foreground"
              onClick={onClose}
            >
              <X className="h-3.5 w-3.5" />
            </Button>
          )}
        </div>
      </div>

      {loading && !ticketInfo && (
        <div className="flex items-center justify-center gap-2 py-16 text-xs text-muted-foreground">
          <Loader2 className="h-4 w-4 animate-spin" />
          正在签发一次性安全票据并加载插件界面...
        </div>
      )}

      {error && (
        <div className="p-6 flex flex-col items-center justify-center gap-3 text-center">
          <AlertTriangle className="h-6 w-6 text-amber-500" />
          <p className="text-xs text-muted-foreground max-w-md">{error}</p>
          <Button type="button" size="sm" variant="outline" onClick={() => void mintTicket()}>
            重试加载
          </Button>
        </div>
      )}

      {ticketInfo && !error && (
        <iframe
          key={`${pluginId}-${frameNonce}`}
          ref={iframeRef}
          title={headerTitle}
          src={ticketInfo.entry_url}
          sandbox={PLUGIN_SANDBOX_ATTR}
          referrerPolicy="no-referrer"
          onLoad={() => {
            pushInitPayload()
            pushThemeSync()
          }}
          style={{ height: `${frameHeight}px` }}
          className="w-full border-0 bg-transparent transition-[height] duration-200"
        />
      )}
    </div>
  )
}
