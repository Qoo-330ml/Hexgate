import { useCallback, useEffect, useMemo, useState } from "react"
import {
  Check,
  Cloud,
  Copy,
  FlaskConical,
  Globe,
  KeyRound,
  Plus,
  Puzzle,
  RefreshCw,
  Rss,
  Search,
  ShieldCheck,
  Trash2,
} from "lucide-react"
import { apiFetch } from "@/lib/utils"
import { getErrorMessage } from "@/lib/config"
import { useToast } from "@/lib/toast"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Badge } from "@/components/ui/badge"
import { Switch } from "@/components/ui/switch"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import type {
  PTCookieSyncConfigView,
  PTCookieSyncReport,
  PTSiteCatalogItem,
} from "./types"

type Props = {
  refreshKey?: number
  onSelectSitePreset: (site: PTSiteCatalogItem) => void
  onSynced?: () => void
}

export default function PTManagementPanel({ refreshKey = 0, onSelectSitePreset, onSynced }: Props) {
  const { toast } = useToast()

  const [catalogLoading, setCatalogLoading] = useState(true)
  const [sites, setSites] = useState<PTSiteCatalogItem[]>([])
  const [siteConfigDir, setSiteConfigDir] = useState("data/site-configs")
  const [search, setSearch] = useState("")
  const [filterMode, setFilterMode] = useState<"all" | "configured" | "unconfigured">("all")
  const [catalogExpanded, setCatalogExpanded] = useState(false)

  const [syncLoading, setSyncLoading] = useState(true)
  const [syncConfig, setSyncConfig] = useState<PTCookieSyncConfigView | null>(null)
  const [syncTab, setSyncTab] = useState<"policy" | "cookiecloud" | "extension">("policy")

  const [ccEnabled, setCcEnabled] = useState(false)
  const [ccURL, setCcURL] = useState("")
  const [ccUUID, setCcUUID] = useState("")
  const [ccPassword, setCcPassword] = useState("")
  const [ccInterval, setCcInterval] = useState("60")
  const [ccAutoCreate, setCcAutoCreate] = useState(true)
  const [ccUserAgent, setCcUserAgent] = useState("")
  const [extAutoCreate, setExtAutoCreate] = useState(true)
  const [ptSearchMode, setPtSearchMode] = useState<"initial_then_rss" | "rss_only" | "always_active">("initial_then_rss")
  const [ptFallback24h, setPtFallback24h] = useState(false)
  const [ptVerifyRSS, setPtVerifyRSS] = useState(true)
  const [feedPollInterval, setFeedPollInterval] = useState("5")

  const [savingSync, setSavingSync] = useState(false)
  const [runningSync, setRunningSync] = useState(false)
  const [rotatingToken, setRotatingToken] = useState(false)
  const [freshExtToken, setFreshExtToken] = useState("")
  const [copiedKey, setCopiedKey] = useState("")
  const [lastReport, setLastReport] = useState<PTCookieSyncReport | null>(null)

  const loadCatalog = useCallback(async () => {
    setCatalogLoading(true)
    try {
      const res = await apiFetch("/api/pt/sites/catalog")
      const json = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(json.error || `加载 PT 站点目录失败 (HTTP ${res.status})`)
      }
      setSites(json.sites || [])
      if (json.site_config_dir) {
        setSiteConfigDir(json.site_config_dir)
      }
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "加载 PT 站点目录失败") })
    } finally {
      setCatalogLoading(false)
    }
  }, [toast])

  const loadSyncConfig = useCallback(async () => {
    setSyncLoading(true)
    try {
      const res = await apiFetch("/api/pt/cookie-sync/config")
      const json = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(json.error || `加载 Cookie 同步配置失败 (HTTP ${res.status})`)
      }
      const data = json.data as PTCookieSyncConfigView
      setSyncConfig(data)
      setCcEnabled(Boolean(data.cookiecloud_enabled))
      setCcURL(data.cookiecloud_url || "")
      setCcUUID(data.cookiecloud_uuid || "")
      setCcPassword("")
      setCcInterval(String(data.cookiecloud_interval_min || 60))
      setCcAutoCreate(Boolean(data.cookiecloud_auto_create))
      setCcUserAgent(data.cookiecloud_user_agent || "")
      setExtAutoCreate(Boolean(data.extension_auto_create))
      const mode = data.pt_search_mode
      if (mode === "rss_only" || mode === "always_active" || mode === "initial_then_rss") {
        setPtSearchMode(mode)
      } else {
        setPtSearchMode("initial_then_rss")
      }
      setPtFallback24h(Boolean(data.pt_fallback_24h_enabled))
      setPtVerifyRSS(data.pt_verify_rss_metadata !== false)
      setFeedPollInterval(String(data.feed_poll_interval_minutes || 5))
      if (data.last_sync) {
        setLastReport(data.last_sync)
      }
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "加载 Cookie 同步配置失败") })
    } finally {
      setSyncLoading(false)
    }
  }, [toast])

  useEffect(() => {
    void loadCatalog()
    void loadSyncConfig()
  }, [loadCatalog, loadSyncConfig, refreshKey])

  const filteredSites = useMemo(() => {
    const q = search.trim().toLowerCase()
    return sites.filter(s => {
      if (filterMode === "configured" && !s.configured) return false
      if (filterMode === "unconfigured" && s.configured) return false
      if (!q) return true
      const hay = [s.id, s.name, s.base_url || "", ...(s.domains || [])].join(" ").toLowerCase()
      return hay.includes(q)
    })
  }, [sites, search, filterMode])

  const configuredCount = useMemo(() => sites.filter(s => s.configured).length, [sites])
  const visibleSites = catalogExpanded || search.trim() !== "" || filterMode !== "all"
    ? filteredSites
    : filteredSites.slice(0, 12)

  const saveSyncSettings = async () => {
    setSavingSync(true)
    try {
      const res = await apiFetch("/api/pt/cookie-sync/config", {
        method: "PUT",
        body: JSON.stringify({
          cookiecloud_enabled: ccEnabled,
          cookiecloud_url: ccURL.trim(),
          cookiecloud_uuid: ccUUID.trim(),
          cookiecloud_password: ccPassword.trim(),
          cookiecloud_interval_min: Number(ccInterval) || 60,
          cookiecloud_auto_create: ccAutoCreate,
          cookiecloud_user_agent: ccUserAgent.trim(),
          extension_auto_create: extAutoCreate,
          pt_search_mode: ptSearchMode,
          pt_fallback_24h_enabled: ptFallback24h,
          pt_verify_rss_metadata: ptVerifyRSS,
          feed_poll_interval_minutes: Math.max(1, Number(feedPollInterval) || 5),
        }),
      })
      const json = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(json.error || "保存 Cookie 同步配置失败")
      }
      toast({ variant: "success", text: json.message || "Cookie 同步配置已保存" })
      setCcPassword("")
      await loadSyncConfig()
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "保存失败") })
    } finally {
      setSavingSync(false)
    }
  }

  const runCookieCloudNow = async (dryRun: boolean) => {
    setRunningSync(true)
    try {
      const res = await apiFetch("/api/pt/cookie-sync/run", {
        method: "POST",
        body: JSON.stringify({
          dry_run: dryRun,
          auto_create: ccAutoCreate,
          cookiecloud_url: ccURL.trim(),
          cookiecloud_uuid: ccUUID.trim(),
          cookiecloud_password: ccPassword.trim(),
          cookiecloud_user_agent: ccUserAgent.trim(),
        }),
      })
      const json = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(json.error || "CookieCloud 同步失败")
      }
      const rep = json.data as PTCookieSyncReport
      setLastReport(rep)
      toast({
        variant: "success",
        text: `${dryRun ? "试运行完成" : "CookieCloud 同步完成"}：${rep.summary}`,
      })
      if (!dryRun && (rep.updated > 0 || rep.created > 0)) {
        await loadCatalog()
        onSynced?.()
      }
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "CookieCloud 同步失败") })
    } finally {
      setRunningSync(false)
    }
  }

  const rotateExtensionToken = async () => {
    setRotatingToken(true)
    try {
      const res = await apiFetch("/api/pt/cookie-sync/extension-token/rotate", { method: "POST" })
      const json = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(json.error || "生成扩展同步令牌失败")
      }
      setFreshExtToken(String(json.token || ""))
      toast({ variant: "success", text: "已生成新的浏览器扩展同步令牌，请立即复制保存" })
      await loadSyncConfig()
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "生成令牌失败") })
    } finally {
      setRotatingToken(false)
    }
  }

  const revokeExtensionToken = async () => {
    if (!window.confirm("确定吊销浏览器扩展同步令牌吗？已连接的浏览器扩展将无法继续推送 Cookie。")) return
    setRotatingToken(true)
    try {
      const res = await apiFetch("/api/pt/cookie-sync/extension-token", { method: "DELETE" })
      const json = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(json.error || "吊销令牌失败")
      }
      setFreshExtToken("")
      toast({ variant: "success", text: json.message || "扩展同步令牌已吊销" })
      await loadSyncConfig()
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "吊销令牌失败") })
    } finally {
      setRotatingToken(false)
    }
  }

  const copyText = async (key: string, text: string) => {
    try {
      await navigator.clipboard.writeText(text)
      setCopiedKey(key)
      setTimeout(() => setCopiedKey(prev => (prev === key ? "" : prev)), 1500)
      toast({ variant: "success", text: "已复制到剪贴板" })
    } catch {
      toast({ variant: "error", text: "复制失败，请手动复制" })
    }
  }

  const origin = typeof window !== "undefined" ? window.location.origin : "http://your-hexgate"
  const pushCurlExample = `curl -X POST "${origin}/api/pt/extension/cookies" \\
  -H "X-Sync-Token: ${freshExtToken || "<你的扩展同步令牌>"}" \\
  -H "Content-Type: application/json" \\
  -d '{"url":"https://hdsky.me","cookie":"c_secure_uid=...; c_secure_pass=...","auto_create":true}'`

  return (
    <div className="space-y-4">
      {/* Built-in PT Site Catalog */}
      <Card>
        <CardHeader className="pb-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <CardTitle className="flex items-center gap-2 text-sm font-semibold">
                <Globe className="h-4 w-4 text-primary" />
                PT 站点预设目录 ({configuredCount}/{sites.length} 已接入)
              </CardTitle>
              <CardDescription className="text-xs">
                内置主流中文 PT 站点域名、驱动与限流默认参数，点选即可快速接入（仅需填写 Cookie 或 API Key）；自定义站可放 YAML 到{" "}
                <code className="rounded bg-muted px-1">{siteConfigDir}</code>
              </CardDescription>
            </div>
            <Button variant="ghost" size="sm" onClick={() => void loadCatalog()} disabled={catalogLoading}>
              <RefreshCw className={`h-3.5 w-3.5 ${catalogLoading ? "animate-spin" : ""}`} />
            </Button>
          </div>
        </CardHeader>
        <CardContent className="space-y-3">
          <div className="flex flex-wrap items-center gap-2">
            <div className="relative min-w-[200px] flex-1">
              <Search className="pointer-events-none absolute left-2.5 top-2.5 h-3.5 w-3.5 text-muted-foreground" />
              <Input
                className="h-8 pl-8 text-xs"
                placeholder="搜索站点名称、ID 或域名（如 hdsky / mteam / audiences）..."
                value={search}
                onChange={e => setSearch(e.target.value)}
              />
            </div>
            <div className="flex items-center gap-1">
              {(["all", "unconfigured", "configured"] as const).map(mode => (
                <Button
                  key={mode}
                  type="button"
                  size="sm"
                  variant={filterMode === mode ? "default" : "outline"}
                  className="h-8 px-2.5 text-xs"
                  onClick={() => setFilterMode(mode)}
                >
                  {mode === "all" ? "全部" : mode === "configured" ? `已接入 (${configuredCount})` : "未接入"}
                </Button>
              ))}
            </div>
          </div>

          {visibleSites.length === 0 ? (
            <p className="py-4 text-center text-xs text-muted-foreground">未找到匹配的 PT 站点预设</p>
          ) : (
            <div className="grid gap-2.5 sm:grid-cols-2 lg:grid-cols-4">
              {visibleSites.map(site => {
                const isApiKey = site.auth_type === "apikey" || site.driver === "mteam_api"
                return (
                  <div
                    key={site.id}
                    className={`flex flex-col justify-between rounded-lg border p-2.5 text-xs transition-colors ${
                      site.configured
                        ? "border-emerald-500/35 bg-emerald-500/5"
                        : "border-border bg-card/50 hover:border-primary/40"
                    }`}
                  >
                    <div className="space-y-1">
                      <div className="flex items-center justify-between gap-1.5">
                        <span className="truncate font-semibold text-foreground" title={site.name}>
                          {site.name}
                        </span>
                        <Badge variant={isApiKey ? "warning" : "outline"} className="shrink-0 text-[10px]">
                          {isApiKey ? "API Key" : "Cookie"}
                        </Badge>
                      </div>
                      <p className="truncate text-[11px] text-muted-foreground" title={site.base_url}>
                        {site.base_url || site.id}
                      </p>
                      <div className="flex flex-wrap items-center gap-1 pt-0.5">
                        {site.configured && (
                          <Badge variant={site.enabled ? "success" : "default"} className="text-[10px]">
                            {site.enabled ? "已接入" : "已停用"}
                          </Badge>
                        )}
                        {site.configured && site.has_custom_rss && (
                          <Badge variant="success" className="text-[10px]">自定义 RSS</Badge>
                        )}
                        {site.configured && !site.has_custom_rss && (site.has_auto_rss || site.has_passkey) && (
                          <Badge variant="success" className="text-[10px]">自动 RSS</Badge>
                        )}
                        {site.configured && !isApiKey && site.has_token && !site.has_custom_rss && !site.has_auto_rss && !site.has_passkey && (
                          <Badge variant="warning" className="text-[10px]">待提取 RSS</Badge>
                        )}
                        {site.source === "custom" && (
                          <Badge variant="outline" className="text-[10px]">自定义 YAML</Badge>
                        )}
                        {site.hr_seed_hours ? (
                          <Badge variant="outline" className="text-[10px]">H&amp;R {site.hr_seed_hours}h</Badge>
                        ) : null}
                      </div>
                    </div>
                    <Button
                      type="button"
                      size="sm"
                      variant={site.configured ? "outline" : "default"}
                      className="mt-2.5 h-7 w-full text-xs"
                      onClick={() => onSelectSitePreset(site)}
                    >
                      {site.configured ? (
                        <>编辑站点</>
                      ) : (
                        <>
                          <Plus className="mr-1 h-3 w-3" />
                          一键接入
                        </>
                      )}
                    </Button>
                  </div>
                )
              })}
            </div>
          )}

          {filteredSites.length > 12 && search.trim() === "" && filterMode === "all" && (
            <div className="flex justify-center pt-1">
              <Button
                type="button"
                size="sm"
                variant="ghost"
                className="h-7 text-xs"
                onClick={() => setCatalogExpanded(prev => !prev)}
              >
                {catalogExpanded ? "收起部分站点" : `展开全部 ${filteredSites.length} 个内置站点`}
              </Button>
            </div>
          )}
        </CardContent>
      </Card>

      {/* PT Cookie Auto-Sync (CookieCloud + Browser Extension) */}
      <Card>
        <CardHeader className="pb-3">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <CardTitle className="flex items-center gap-2 text-sm font-semibold">
                <Cloud className="h-4 w-4 text-primary" />
                PT 找种策略 & Cookie 自动同步
              </CardTitle>
              <CardDescription className="text-xs">
                默认「首次订阅搜站一次，日常走 RSS（支持自动拼接或手填），手动可随时搜站」；同时支持 CookieCloud 与浏览器扩展自动保活
              </CardDescription>
            </div>
            <div className="flex flex-wrap items-center gap-1.5">
              <Button
                type="button"
                size="sm"
                variant={syncTab === "policy" ? "default" : "outline"}
                className="h-7 px-2.5 text-xs"
                onClick={() => setSyncTab("policy")}
              >
                <Rss className="mr-1 h-3 w-3" />
                RSS 与找种策略
              </Button>
              <Button
                type="button"
                size="sm"
                variant={syncTab === "cookiecloud" ? "default" : "outline"}
                className="h-7 px-2.5 text-xs"
                onClick={() => setSyncTab("cookiecloud")}
              >
                <Cloud className="mr-1 h-3 w-3" />
                CookieCloud
              </Button>
              <Button
                type="button"
                size="sm"
                variant={syncTab === "extension" ? "default" : "outline"}
                className="h-7 px-2.5 text-xs"
                onClick={() => setSyncTab("extension")}
              >
                <Puzzle className="mr-1 h-3 w-3" />
                浏览器扩展接口
              </Button>
            </div>
          </div>
        </CardHeader>
        <CardContent className="space-y-4 text-xs">
          {syncLoading ? (
            <p className="text-muted-foreground">正在加载 PT 策略与同步配置...</p>
          ) : syncTab === "policy" ? (
            <div className="space-y-3">
              <div className="space-y-1.5">
                <Label className="text-xs font-medium">PT 站点日常找种模式（手动点击「立即搜索」始终可用）</Label>
                <div className="grid gap-2 md:grid-cols-3">
                  {[
                    {
                      value: "initial_then_rss" as const,
                      title: "首搜后转纯 RSS（推荐）",
                      desc: "新订阅 / 新集播出时主动搜站 1 次拉齐存量，日常只走 RSS 零刷站",
                    },
                    {
                      value: "rss_only" as const,
                      title: "仅走 RSS 被动追更",
                      desc: "定时任务永不主动搜 PT 站，仅靠 RSS 匹配，老资源靠手动点搜",
                    },
                    {
                      value: "always_active" as const,
                      title: "持续定时主动补搜",
                      desc: "保留传统退避定时搜站（30~180 分钟递增），适合无 RSS 站点",
                    },
                  ].map(opt => {
                    const active = ptSearchMode === opt.value
                    return (
                      <button
                        key={opt.value}
                        type="button"
                        onClick={() => setPtSearchMode(opt.value)}
                        className={`rounded-md border p-2.5 text-left transition-colors ${
                          active
                            ? "border-primary bg-primary/10"
                            : "border-border/70 bg-muted/20 hover:bg-muted/40"
                        }`}
                      >
                        <div className="flex items-center justify-between gap-1">
                          <span className="font-medium text-foreground">{opt.title}</span>
                          {active && <Badge variant="success" className="text-[10px]">当前</Badge>}
                        </div>
                        <p className="mt-1 text-[11px] text-muted-foreground">{opt.desc}</p>
                      </button>
                    )
                  })}
                </div>
              </div>

              <div className="grid gap-3 md:grid-cols-2">
                <div className="flex items-start justify-between gap-3 rounded-md border border-border/80 bg-muted/25 p-3">
                  <div className="space-y-0.5">
                    <div className="font-medium text-foreground">24 小时缺集低频兜底搜索</div>
                    <p className="text-[11px] text-muted-foreground">
                      首搜后转纯 RSS 模式下，若已播缺口超过 24 小时仍未被 RSS 捕获，允许低频补搜 1 次 PT 站（默认关闭）
                    </p>
                  </div>
                  <Switch
                    checked={ptFallback24h}
                    disabled={ptSearchMode !== "initial_then_rss"}
                    onCheckedChange={setPtFallback24h}
                  />
                </div>

                <div className="flex items-start justify-between gap-3 rounded-md border border-border/80 bg-muted/25 p-3">
                  <div className="space-y-0.5">
                    <div className="font-medium text-foreground">RSS 命中单条按需核验 Free / H&R / 做种数</div>
                    <p className="text-[11px] text-muted-foreground">
                      仅对通过标题与画质筛选的 1~3 条 RSS 命中候选查一次详情页补齐促销与 H&R 信息并缓存 14 天
                    </p>
                  </div>
                  <Switch checked={ptVerifyRSS} onCheckedChange={setPtVerifyRSS} />
                </div>
              </div>

              <div className="flex flex-wrap items-end justify-between gap-3 rounded-md border border-border/70 bg-muted/15 p-3">
                <div className="space-y-1">
                  <Label className="text-xs">被动 RSS / Feed 轮询间隔（分钟）</Label>
                  <div className="flex items-center gap-2">
                    <Input
                      type="number"
                      min={1}
                      max={1440}
                      className="h-8 w-28 text-xs"
                      value={feedPollInterval}
                      onChange={e => setFeedPollInterval(e.target.value)}
                    />
                    <span className="text-[11px] text-muted-foreground">
                      默认 5 分钟；已支持 ETag / 304 缓存与 passkey 自动拼接 torrentrss.php（含副标题）
                    </span>
                  </div>
                </div>
                <Button type="button" size="sm" className="h-8 text-xs" disabled={savingSync} onClick={() => void saveSyncSettings()}>
                  {savingSync ? "保存中..." : "保存策略配置"}
                </Button>
              </div>
            </div>
          ) : syncTab === "cookiecloud" ? (
            <div className="space-y-3">
              <div className="flex flex-wrap items-center justify-between gap-3 rounded-md border border-border/80 bg-muted/30 p-3">
                <label className="flex items-center gap-2">
                  <Switch checked={ccEnabled} onCheckedChange={setCcEnabled} />
                  <span className="font-medium text-foreground">开启 CookieCloud 定时自动同步</span>
                </label>
                <label className="flex items-center gap-2">
                  <Switch checked={ccAutoCreate} onCheckedChange={setCcAutoCreate} />
                  <span>命中内置 PT 站时自动创建源实例</span>
                </label>
              </div>

              <div className="grid gap-3 md:grid-cols-2">
                <div className="space-y-1">
                  <Label className="text-xs">CookieCloud 服务器地址</Label>
                  <Input
                    className="h-8 text-xs"
                    placeholder="https://cookiecloud.example.com 或 http://127.0.0.1:8088"
                    value={ccURL}
                    onChange={e => setCcURL(e.target.value)}
                  />
                </div>
                <div className="space-y-1">
                  <Label className="text-xs">用户 Key (UUID)</Label>
                  <Input
                    className="h-8 text-xs"
                    placeholder="CookieCloud 插件中的用户 KEY"
                    value={ccUUID}
                    onChange={e => setCcUUID(e.target.value)}
                  />
                </div>
                <div className="space-y-1">
                  <div className="flex items-center justify-between">
                    <Label className="text-xs">端到端加密密码</Label>
                    {syncConfig?.cookiecloud_has_password && ccPassword === "" && (
                      <span className="text-[11px] text-emerald-600 dark:text-emerald-400">已保存（留空不变）</span>
                    )}
                  </div>
                  <Input
                    type="password"
                    className="h-8 text-xs"
                    placeholder="CookieCloud 端到端加密密码"
                    value={ccPassword}
                    onChange={e => setCcPassword(e.target.value)}
                  />
                </div>
                <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                  <div className="space-y-1">
                    <Label className="text-xs">定时同步间隔（分钟）</Label>
                    <Input
                      type="number"
                      min={15}
                      max={1440}
                      className="h-8 text-xs"
                      value={ccInterval}
                      onChange={e => setCcInterval(e.target.value)}
                    />
                  </div>
                  <div className="space-y-1">
                    <Label className="text-xs">默认 User-Agent（可选）</Label>
                    <Input
                      className="h-8 text-xs"
                      placeholder="留空使用默认 UA"
                      value={ccUserAgent}
                      onChange={e => setCcUserAgent(e.target.value)}
                    />
                  </div>
                </div>
              </div>

              <div className="flex flex-wrap items-center gap-2">
                <Button type="button" size="sm" className="h-8 text-xs" disabled={savingSync} onClick={() => void saveSyncSettings()}>
                  {savingSync ? "保存中..." : "保存配置"}
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  className="h-8 text-xs"
                  disabled={runningSync}
                  onClick={() => void runCookieCloudNow(true)}
                >
                  <FlaskConical className="mr-1 h-3.5 w-3.5" />
                  {runningSync ? "拉取中..." : "试运行预览 (Dry Run)"}
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  className="h-8 text-xs"
                  disabled={runningSync}
                  onClick={() => void runCookieCloudNow(false)}
                >
                  <RefreshCw className={`mr-1 h-3.5 w-3.5 ${runningSync ? "animate-spin" : ""}`} />
                  立即同步一次
                </Button>
              </div>
            </div>
          ) : (
            <div className="space-y-3">
              <div className="flex flex-wrap items-center justify-between gap-3 rounded-md border border-border/80 bg-muted/30 p-3">
                <div className="flex items-center gap-2">
                  <KeyRound className="h-4 w-4 text-primary" />
                  <div>
                    <p className="font-medium text-foreground">
                      浏览器扩展同步令牌{" "}
                      {syncConfig?.extension_has_token ? (
                        <Badge variant="success" className="ml-1 text-[10px]">已启用 ({syncConfig.extension_token_preview})</Badge>
                      ) : (
                        <Badge variant="outline" className="ml-1 text-[10px]">未生成</Badge>
                      )}
                    </p>
                    <p className="text-[11px] text-muted-foreground">
                      仅限扩展调用 /api/pt/extension/* 同步 Cookie，不支持管理操作，可随时轮换或吊销
                    </p>
                  </div>
                </div>
                <div className="flex items-center gap-1.5">
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    className="h-7 text-xs"
                    disabled={rotatingToken}
                    onClick={() => void rotateExtensionToken()}
                  >
                    {syncConfig?.extension_has_token ? "轮换令牌" : "生成同步令牌"}
                  </Button>
                  {syncConfig?.extension_has_token && (
                    <Button
                      type="button"
                      size="sm"
                      variant="ghost"
                      className="h-7 px-2 text-rose-500"
                      disabled={rotatingToken}
                      onClick={() => void revokeExtensionToken()}
                    >
                      <Trash2 className="h-3.5 w-3.5" />
                    </Button>
                  )}
                </div>
              </div>

              {freshExtToken && (
                <div className="flex items-center justify-between gap-2 rounded-md border border-emerald-500/40 bg-emerald-500/10 p-2.5">
                  <div className="min-w-0">
                    <p className="text-[11px] font-medium text-emerald-700 dark:text-emerald-300">
                      新令牌仅显示一次，请立即复制到扩展中：
                    </p>
                    <code className="block truncate font-mono text-xs text-foreground">{freshExtToken}</code>
                  </div>
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    className="h-7 shrink-0 text-xs"
                    onClick={() => void copyText("token", freshExtToken)}
                  >
                    {copiedKey === "token" ? <Check className="mr-1 h-3 w-3" /> : <Copy className="mr-1 h-3 w-3" />}
                    复制令牌
                  </Button>
                </div>
              )}

              <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-border/70 p-2.5">
                <label className="flex min-w-0 flex-1 items-center gap-2">
                  <Switch checked={extAutoCreate} onCheckedChange={setExtAutoCreate} />
                  <span>允许扩展推送命中内置 PT 站时自动创建源实例</span>
                </label>
                <Button type="button" size="sm" variant="outline" className="h-7 shrink-0 text-xs" disabled={savingSync} onClick={() => void saveSyncSettings()}>
                  保存开关
                </Button>
              </div>

              <div className="space-y-1.5 rounded-md border border-border/70 bg-muted/20 p-3">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <span className="font-medium text-foreground">扩展推送接口示例（已开启 CORS 支持扩展直连）</span>
                  <Button
                    type="button"
                    size="sm"
                    variant="ghost"
                    className="h-6 shrink-0 px-2 text-[11px]"
                    onClick={() => void copyText("curl", pushCurlExample)}
                  >
                    {copiedKey === "curl" ? <Check className="mr-1 h-3 w-3" /> : <Copy className="mr-1 h-3 w-3" />}
                    复制示例
                  </Button>
                </div>
                <p className="break-words text-[11px] text-muted-foreground">
                  探活：<code className="break-all rounded bg-muted px-1">GET {origin}/api/pt/extension/ping</code> · 支持站列表：
                  <code className="break-all rounded bg-muted px-1">GET {origin}/api/pt/extension/sites</code> · 推送：
                  <code className="break-all rounded bg-muted px-1">POST {origin}/api/pt/extension/cookies</code>
                </p>
                <pre className="max-w-full overflow-x-auto rounded bg-background/80 p-2 font-mono text-[11px] text-foreground">
                  {pushCurlExample}
                </pre>
              </div>
            </div>
          )}

          {lastReport && (
            <div className="space-y-2 rounded-md border border-border/80 bg-muted/25 p-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex items-center gap-2">
                  <ShieldCheck className="h-3.5 w-3.5 text-emerald-500" />
                  <span className="font-medium text-foreground">
                    {lastReport.dry_run ? "试运行预览结果" : "最近一次同步结果"}（{lastReport.source === "cookiecloud" ? "CookieCloud" : "浏览器扩展"}）
                  </span>
                </div>
                <span className="text-[11px] text-muted-foreground">
                  {new Date(lastReport.synced_at).toLocaleString()}
                </span>
              </div>
              <p className="text-[11px] text-foreground">{lastReport.summary}</p>
              {lastReport.items && lastReport.items.length > 0 && (
                <div className="max-h-40 space-y-1 overflow-y-auto pr-1">
                  {lastReport.items.map((it, idx) => (
                    <div
                      key={`${it.site_id}-${it.instance_id || idx}`}
                      className="flex flex-wrap items-center justify-between gap-2 rounded border border-border/60 bg-background/70 px-2.5 py-1 text-[11px]"
                    >
                      <div className="flex items-center gap-1.5">
                        <span className="font-medium text-foreground">{it.site_name || it.site_id}</span>
                        {it.matched_domain && <span className="text-muted-foreground">({it.matched_domain})</span>}
                      </div>
                      <div className="flex items-center gap-1.5">
                        <Badge
                          variant={
                            it.action === "updated" || it.action === "created"
                              ? "success"
                              : it.action === "unchanged"
                                ? "outline"
                                : "default"
                          }
                          className="text-[10px]"
                        >
                          {it.action === "updated"
                            ? "已更新"
                            : it.action === "created"
                              ? "已新建"
                              : it.action === "unchanged"
                                ? "无变化"
                                : "跳过"}
                        </Badge>
                        {it.message && <span className="text-muted-foreground">{it.message}</span>}
                      </div>
                    </div>
                  ))}
                </div>
              )}
            </div>
          )}
        </CardContent>
      </Card>
    </div>
  )
}
