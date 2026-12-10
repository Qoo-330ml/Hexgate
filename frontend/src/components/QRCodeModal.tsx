import { useState, useEffect, useRef, useCallback } from "react"
import { apiFetch } from "@/lib/utils"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { X } from "lucide-react"

const APPS = [
  { value: "web", label: "网页版" },
  { value: "ios", label: "iOS" },
  { value: "115ios", label: "115 iOS" },
  { value: "android", label: "Android" },
  { value: "115android", label: "115 Android" },
  { value: "115ipad", label: "115 iPad" },
  { value: "tv", label: "TV" },
  { value: "qandroid", label: "QAndroid" },
  { value: "wechatmini", label: "微信小程序" },
  { value: "alipaymini", label: "支付宝小程序" },
]

type ScanStatus = "loading" | "waiting" | "scanned" | "success" | "expired" | "error"

interface QRCodeModalProps {
  open: boolean
  onClose: () => void
  onCookieReady: (cookie: string, appName: string, accountName?: string) => void
}

export default function QRCodeModal({ open, onClose, onCookieReady }: QRCodeModalProps) {
  const [app, setApp] = useState("qandroid")
  const appRef = useRef(app)
  useEffect(() => { appRef.current = app }, [app])
  const [status, setStatus] = useState<ScanStatus>("loading")
  const [qrcodeUrl, setQrcodeUrl] = useState("")
  const [errorMsg, setErrorMsg] = useState("")
  const scanRef = useRef(false)
  const abortRef = useRef<AbortController | null>(null)

  const stopScan = useCallback(() => {
    scanRef.current = false
    if (abortRef.current) {
      abortRef.current.abort()
      abortRef.current = null
    }
  }, [])

  useEffect(() => {
    if (!open) {
      stopScan()
      queueMicrotask(() => {
        setStatus("loading")
        setQrcodeUrl("")
        setErrorMsg("")
      })
      return
    }

    scanRef.current = true
    startScan()

    return () => {
      stopScan()
    }
  }, [open])

  async function startScan() {
    if (!scanRef.current) return

    try {
      const ac = new AbortController()
      abortRef.current = ac

      const res = await apiFetch("/api/plugins/115/auth/cookie_qrcode/start", {
        method: "POST",
        body: JSON.stringify({ params: { auto_complete: false } }),
        signal: ac.signal,
      })
      if (!res.ok) throw new Error("获取二维码token失败")
      const json = await res.json()

      const uid = String(json.result?.uid || json.session_id || "")
      if (!uid) throw new Error(json.error || "115 插件认证会话为空")
      setQrcodeUrl(json.qrcode_url || `https://qrcodeapi.115.com/api/1.0/mac/1.0/qrcode?uid=${encodeURIComponent(uid)}`)
      setStatus("waiting")

      pollStatus(uid)
    } catch (e: unknown) {
      if (e instanceof DOMException && e.name === "AbortError") return
      setStatus("error")
      setErrorMsg(e instanceof Error ? e.message : "获取二维码失败")
    }
  }

  async function pollStatus(uid: string) {
    while (scanRef.current) {
      try {
        const ac = new AbortController()
        abortRef.current = ac

        const res = await apiFetch(
          `/api/plugins/115/auth/cookie_qrcode/status?session_id=${encodeURIComponent(uid)}`,
          { signal: ac.signal }
        )
        if (!res.ok) throw new Error("请求状态失败")
        const json = await res.json()

        if (json.status === "pending") {
          setStatus("waiting")
        } else if (json.status === "scanned") {
          setStatus("scanned")
        } else if (json.status === "completed") {
          setStatus("success")
          await fetchResult(uid)
          return
        } else if (json.status === "expired") {
          setStatus("expired")
          if (json.message) setErrorMsg(String(json.message))
          return
        } else {
          setStatus("error")
          setErrorMsg(String(json.error || json.message || "状态异常"))
          return
        }
      } catch (e: unknown) {
        if (e instanceof DOMException && e.name === "AbortError") return
        setStatus("error")
        setErrorMsg(e instanceof Error ? e.message : "轮询扫码状态失败")
        return
      }

      await new Promise(r => setTimeout(r, 2000))
    }
  }

  async function fetchResult(uid: string) {
    try {
      const currentApp = appRef.current
      const res = await apiFetch("/api/plugins/115/actions/cookie_qrcode_result", {
        method: "POST",
        body: JSON.stringify({ params: { app: currentApp, uid } }),
      })
      if (!res.ok) throw new Error("获取登录结果失败")
      const json = await res.json()

      const cookieObj = json.data?.cookie
      if (!cookieObj) {
        const errMsg = json.error || json.message || "115 登录失败"
        throw new Error(errMsg)
      }

      const cookieStr = Object.entries(cookieObj as Record<string, string>)
        .map(([k, v]) => `${k}=${v}`)
        .join("; ")

      const appLabel = APPS.find(a => a.value === currentApp)?.label || currentApp
      onCookieReady(cookieStr, appLabel, json.data?.account_name || json.data?.user_name)
      onClose()
    } catch (e: unknown) {
      setStatus("error")
      setErrorMsg(e instanceof Error ? e.message : "获取Cookie失败")
    }
  }

  function handleRetry() {
    setStatus("loading")
    setQrcodeUrl("")
    setErrorMsg("")
    scanRef.current = true
    startScan()
  }

  if (!open) return null

  const statusConfig: Record<ScanStatus, { text: string; className: string }> = {
    loading: { text: "⏳ 正在生成二维码...", className: "bg-muted text-muted-foreground" },
    waiting: { text: "⏳ 等待扫码", className: "bg-warning/10 text-warning border border-warning/30" },
    scanned: { text: "👀 已扫码，请在手机上确认", className: "bg-info/10 text-info border border-info/25" },
    success: { text: "✅ 登录成功", className: "bg-success/10 text-success border border-success/30" },
    expired: { text: errorMsg ? `❌ ${errorMsg}` : "⏰ 二维码已过期", className: "bg-destructive/10 text-destructive border border-destructive/30" },
    error: { text: `⚠️ ${errorMsg || "出错了"}`, className: "bg-destructive/10 text-destructive border border-destructive/30" },
  }

  const currentStatus = statusConfig[status]

  return (
    <div className="fixed inset-0 z-[1030] flex items-center justify-center">
      <div data-ui-slot="dialog-overlay" className="absolute inset-0 bg-slate-950/42" onClick={onClose} />
      <div data-ui-slot="dialog" className="relative mx-3 w-full max-w-md max-h-[90dvh] overflow-y-auto rounded-xl border border-border/70 bg-card shadow-xl">
        <div className="flex items-center justify-between p-4 border-b">
          <h3 className="text-base font-semibold">115 扫码登录</h3>
          <Button
            variant="ghost"
            size="icon-sm"
            onClick={onClose}
            aria-label="关闭"
          >
            <X className="h-5 w-5 text-muted-foreground" />
          </Button>
        </div>

        <div className="p-4 sm:p-6 space-y-4 sm:space-y-5">
          <div className="text-center">
            <Badge className={currentStatus.className}>
              {currentStatus.text}
            </Badge>
          </div>

          <div className="flex justify-center">
            {qrcodeUrl ? (
              <img
                src={qrcodeUrl}
                alt="QR Code"
                className="w-[min(240px,100%)] aspect-square h-auto rounded-xl shadow-md bg-muted"
              />
            ) : (
              <div className="w-[min(240px,100%)] aspect-square rounded-xl bg-muted animate-pulse flex items-center justify-center">
                <span className="text-muted-foreground text-sm">加载中...</span>
              </div>
            )}
          </div>

          <div className="flex justify-center">
            <select
              value={app}
              onChange={e => setApp(e.target.value)}
              className="w-full max-w-48 rounded-lg border border-input bg-card px-3 py-2 text-sm shadow-sm focus:outline-none focus:ring-2 focus:ring-ring focus:border-transparent"
            >
              {APPS.map(a => (
                <option key={a.value} value={a.value}>{a.label}</option>
              ))}
            </select>
          </div>

          {(status === "expired" || status === "error") && (
            <div className="flex justify-center">
              <Button onClick={handleRetry}>
                重新扫码
              </Button>
            </div>
          )}

          <p className="text-center text-xs text-muted-foreground">
            请使用 115 手机 App 扫描二维码登录
          </p>
        </div>
      </div>
    </div>
  )
}
