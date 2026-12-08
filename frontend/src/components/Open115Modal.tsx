import { useState, useEffect, useRef, useCallback } from "react"
import QRCode from "qrcode"
import { apiFetch } from "@/lib/utils"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { uiStyles } from "@/lib/ui-style"
import { X } from "lucide-react"

type ScanStatus = "loading" | "waiting" | "success" | "expired" | "error"

interface Open115ModalProps {
  open: boolean
  onClose: () => void
  onTokenReady: (accessToken: string, refreshToken: string, expiresIn?: number) => void
}

export default function Open115Modal({ open, onClose, onTokenReady }: Open115ModalProps) {
  const [status, setStatus] = useState<ScanStatus>("loading")
  const [qrcodeUrl, setQrcodeUrl] = useState("")
  const [errorMsg, setErrorMsg] = useState("")
  const scanRef = useRef(false)
  const abortRef = useRef<AbortController | null>(null)
  const sessionRef = useRef<{ uid: string; codeVerifier: string }>({ uid: "", codeVerifier: "" })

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
      sessionRef.current = { uid: "", codeVerifier: "" }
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

      const res = await apiFetch("/api/115/open/qrcode/token", { signal: ac.signal })
      if (!res.ok) throw new Error("获取 115 开放平台二维码 token 失败")
      const json = await res.json()
      if (!json.state) throw new Error(json.error || "115 开放平台 API 错误")

      const { uid, qrcode, code_verifier } = json.data
      sessionRef.current = { uid, codeVerifier: code_verifier || "" }

      let imgSrc = ""
      if (qrcode) {
        if (qrcode.startsWith("http://") || qrcode.startsWith("https://")) {
          try {
            imgSrc = await QRCode.toDataURL(qrcode, { width: 300, margin: 2 })
          } catch {
            imgSrc = qrcode
          }
        } else if (qrcode.startsWith("data:")) {
          imgSrc = qrcode
        } else {
          try {
            imgSrc = await QRCode.toDataURL(qrcode, { width: 300, margin: 2 })
          } catch {
            imgSrc = "data:image/png;base64," + qrcode
          }
        }
      }
      setQrcodeUrl(imgSrc)
      setStatus("waiting")

      pollStatus()
    } catch (e: unknown) {
      if (e instanceof DOMException && e.name === "AbortError") return
      setStatus("error")
      setErrorMsg(e instanceof Error ? e.message : "获取二维码失败")
    }
  }

  async function pollStatus() {
    while (scanRef.current) {
      try {
        const ac = new AbortController()
        abortRef.current = ac

        const { uid, codeVerifier } = sessionRef.current
        const res = await apiFetch("/api/115/open/qrcode/status", {
          method: "POST",
          body: JSON.stringify({ uid, code_verifier: codeVerifier }),
          signal: ac.signal,
        })
        if (!res.ok) throw new Error("请求状态失败")
        const json = await res.json()

        if (!json.state) {
          setStatus("error")
          setErrorMsg(json.error || "115 开放平台 API 错误")
          return
        }

        if (json.status === "success") {
          setStatus("success")
          const { access_token, refresh_token, expires_in } = json.data
          if (!access_token || !refresh_token) {
            setStatus("error")
            setErrorMsg("登录结果中无 Token 数据")
            return
          }
          onTokenReady(access_token, refresh_token, expires_in)
          onClose()
          return
        } else if (json.status === "pending") {
          setStatus("waiting")
        } else {
          setStatus("error")
          setErrorMsg(json.message || json.error || "出错了")
          return
        }
      } catch (e: unknown) {
        if (e instanceof DOMException && e.name === "AbortError") return
      }

      await new Promise(r => setTimeout(r, 2000))
    }
  }

  function handleRetry() {
    setStatus("loading")
    setQrcodeUrl("")
    setErrorMsg("")
    sessionRef.current = { uid: "", codeVerifier: "" }
    scanRef.current = true
    startScan()
  }

  if (!open) return null

  const statusConfig: Record<ScanStatus, { text: string; className: string }> = {
    loading: { text: "正在生成二维码...", className: "bg-muted text-muted-foreground" },
    waiting: { text: "等待扫码授权", className: "bg-warning/10 text-warning border border-warning/30" },
    success: { text: "登录成功", className: "bg-success/10 text-success border border-success/30" },
    expired: { text: errorMsg ? `${errorMsg}` : "二维码已过期", className: "bg-destructive/10 text-destructive border border-destructive/30" },
    error: { text: `${errorMsg || "出错了"}`, className: "bg-destructive/10 text-destructive border border-destructive/30" },
  }

  const currentStatus = statusConfig[status]

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center">
      <div data-ui-slot="dialog-overlay" className="absolute inset-0 bg-slate-950/42" onClick={onClose} />
      <div data-ui-slot="dialog" className={`relative mx-4 w-full max-w-md overflow-hidden ${uiStyles.glassPanel} shadow-xl`}>
        <div className="flex items-center justify-between p-4 border-b">
          <h3 className="text-base font-semibold">115 开放平台扫码登录</h3>
          <Button
            variant="ghost"
            size="icon-sm"
            onClick={onClose}
            aria-label="关闭"
          >
            <X className="h-5 w-5 text-muted-foreground" />
          </Button>
        </div>

        <div className="p-6 space-y-5">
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
                className="w-[240px] h-[240px] rounded-xl shadow-md bg-muted/50"
              />
            ) : (
              <div className="w-[240px] h-[240px] rounded-xl bg-muted animate-pulse flex items-center justify-center">
                <span className="text-muted-foreground text-sm">加载中...</span>
              </div>
            )}
          </div>

          {(status === "expired" || status === "error") && (
            <div className="flex justify-center">
              <Button onClick={handleRetry}>
                重新扫码
              </Button>
            </div>
          )}

          <p className="text-center text-xs text-muted-foreground">
            请使用 115 手机 App 扫描二维码，通过 115 开放平台授权登录
          </p>
        </div>
      </div>
    </div>
  )
}
