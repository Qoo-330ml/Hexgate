import { useState } from "react"
import { Loader2 } from "lucide-react"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { AdvancedSection } from "@/components/ui/advanced-section"
import { apiFetch } from "@/lib/utils"
import { type ConfigData, type ConfigValue, getErrorMessage } from "@/lib/config"
import { generateWebhookAPIKey, type ProxyTestResult } from "./configUtils"

type SystemConfigSectionProps = {
  config: ConfigData
  updateConfig: (path: string[], value: ConfigValue) => void
  showMsg: (type: "success" | "error", text: string) => void
}

export function SystemConfigSection({ config, updateConfig, showMsg }: SystemConfigSectionProps) {
  const [detectingHost, setDetectingHost] = useState(false)
  const [testingProxy, setTestingProxy] = useState(false)
  const [proxyTestResult, setProxyTestResult] = useState<ProxyTestResult | null>(null)

  const detectHost = async () => {
    setDetectingHost(true)
    try {
      const res = await apiFetch("/api/system/host")
      const data = await res.json()
      if (!res.ok) {
        showMsg("error", data.error ?? "未能探测到本机 IP，请手动填写")
        return
      }
      if (data.request_host) {
        updateConfig(["system", "host"], data.request_host)
        showMsg("success", `已获取本机地址: ${data.request_host}`)
      } else if (data.detected_host) {
        updateConfig(["system", "host"], data.detected_host)
        showMsg("success", `已自动探测到本机 IP: ${data.detected_host}`)
      } else if (data.host) {
        updateConfig(["system", "host"], data.host)
        showMsg("success", `已获取本机地址: ${data.host}`)
      } else {
        showMsg("error", "未能探测到本机 IP，请手动填写")
      }
    } catch (err: unknown) {
      showMsg("error", getErrorMessage(err, "探测失败，请手动填写"))
    } finally {
      setDetectingHost(false)
    }
  }

  const testProxyLatency = async () => {
    const proxy = config.system.proxy.trim()
    if (!proxy) {
      setProxyTestResult(null)
      showMsg("error", "请先填写代理地址")
      return
    }
    setTestingProxy(true)
    setProxyTestResult(null)
    try {
      const res = await apiFetch("/api/config/proxy/test", {
        method: "POST",
        body: JSON.stringify({ proxy }),
      })
      const data = await res.json()
      setProxyTestResult(data)
      if (!res.ok) throw new Error(data.error || "代理检测失败")
      showMsg("success", `代理延迟 ${data.latency} ms`)
    } catch (err: unknown) {
      showMsg("error", getErrorMessage(err, "代理检测失败"))
    } finally {
      setTestingProxy(false)
    }
  }

  return (
    <Card>
      <CardHeader>
        <CardTitle>网络与刮削接入</CardTitle>
        <CardDescription>配置本机 302 跳转地址、外网访问域名、代理与 TMDB API Key</CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
          <div className="space-y-1.5">
            <Label htmlFor="system_host">本机 IP 地址</Label>
            <div className="flex items-center gap-2">
              <Input
                id="system_host"
                value={config.system.host}
                onChange={e => updateConfig(["system", "host"], e.target.value)}
                placeholder="用于生成 302 跳转地址，如 192.168.1.50"
                className="min-w-0 flex-1"
              />
              <Button type="button" variant="outline" size="sm" className="h-9 shrink-0" onClick={detectHost} disabled={detectingHost}>
                {detectingHost ? <Loader2 className="mr-1 h-3.5 w-3.5 animate-spin" /> : null}
                自动探测
              </Button>
            </div>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="system_public_host">外网访问地址</Label>
            <Input
              id="system_public_host"
              value={config.system.public_host}
              onChange={e => updateConfig(["system", "public_host"], e.target.value)}
              placeholder="可选，如 https://example.com:2084"
            />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="tmdb_api_key_inline">TMDB API Key</Label>
            <Input
              id="tmdb_api_key_inline"
              value={config.organizer?.tmdb_api_key ?? ""}
              onChange={e => updateConfig(["organizer", "tmdb_api_key"], e.target.value)}
              placeholder="用于识别整理与订阅海报抓取"
            />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="system_proxy">出站 HTTP 代理</Label>
            <div className="flex items-center gap-2">
              <Input
                id="system_proxy"
                value={config.system.proxy}
                onChange={e => {
                  updateConfig(["system", "proxy"], e.target.value)
                  setProxyTestResult(null)
                }}
                placeholder="留空直连，如 http://127.0.0.1:7890"
                className="min-w-0 flex-1"
              />
              <Button type="button" variant="outline" size="sm" onClick={testProxyLatency} disabled={testingProxy} className="h-9 shrink-0">
                {testingProxy ? <Loader2 className="mr-1 h-3.5 w-3.5 animate-spin" /> : null}
                测速
              </Button>
            </div>
            {proxyTestResult && (
              <div className={`break-all rounded-xl border px-3 py-2 text-xs ${proxyTestResult.error ? "border-destructive/30 bg-destructive/10 text-destructive" : "border-success/30 bg-success/10 text-success"}`}>
                {proxyTestResult.error ? `检测失败：${proxyTestResult.error}` : `代理可用，延迟 ${proxyTestResult.latency} ms`}
                {proxyTestResult.status_code ? ` (HTTP ${proxyTestResult.status_code})` : ""}
              </div>
            )}
          </div>
        </div>

        <AdvancedSection
          title="高级参数"
          summary={`外部接口密钥${config.system.webhook_api_key ? "已配置" : "未配置"} · TMDB ${config.organizer?.language || "zh-CN"} / ${config.organizer?.region || "CN"}`}
        >
          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            <div className="space-y-1.5 sm:col-span-2">
              <Label htmlFor="system_webhook_key">外部接口 API Key</Label>
              <div className="flex items-center gap-2">
                <Input
                  id="system_webhook_key"
                  value={config.system.webhook_api_key}
                  onChange={e => updateConfig(["system", "webhook_api_key"], e.target.value)}
                  placeholder="Emby Webhook 与分享转存公开接口共用"
                  className="min-w-0 flex-1"
                />
                <Button type="button" variant="outline" size="sm" className="h-9 shrink-0" onClick={() => updateConfig(["system", "webhook_api_key"], generateWebhookAPIKey())}>生成</Button>
              </div>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="tmdb_language_inline">TMDB 语言</Label>
              <Input
                id="tmdb_language_inline"
                value={config.organizer?.language ?? "zh-CN"}
                onChange={e => updateConfig(["organizer", "language"], e.target.value)}
                placeholder="zh-CN"
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="tmdb_region_inline">TMDB 地区</Label>
              <Input
                id="tmdb_region_inline"
                value={config.organizer?.region ?? "CN"}
                onChange={e => updateConfig(["organizer", "region"], e.target.value)}
                placeholder="CN"
              />
            </div>
          </div>
        </AdvancedSection>
      </CardContent>
    </Card>
  )
}
