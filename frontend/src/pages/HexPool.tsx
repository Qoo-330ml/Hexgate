import { useCallback, useEffect, useState } from "react"
import {
  CheckCircle2,
  CloudDownload,
  RefreshCw,
  Search,
  Share2,
  Shield,
  Trash2,
  Wifi,
  WifiOff,
  History,
  KeyRound,
  UserPlus,
} from "lucide-react"
import { apiFetch, cn } from "@/lib/utils"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Badge } from "@/components/ui/badge"
import { Switch } from "@/components/ui/switch"
import { useToast } from "@/lib/toast"

type HexPoolTab = "pool" | "shares" | "config" | "logs"

type HexPoolConfig = {
  enabled: boolean
  pool_url: string
  node_name: string
  node_id: string
  node_token: string
  approval_status: string
  callback_url: string
  callback_secret: string
  publish_driver: string
  publish_mode: "organizer" | "dirs" | "manual"
  publish_dirs: string[]
  assist_enabled: boolean
  assist_max_qps: number
  assist_max_per_hour: number
  assist_max_per_day: number
  assist_max_concurrency: number
  receive_driver: string
  receive_dir: string
  ed2k_fallback_enabled: boolean
  auto_pipeline: boolean
}

type HexPoolStatus = {
  enabled: boolean
  pool_url: string
  node_id: string
  node_name: string
  approval_status: string
  ws_connected: boolean
  ws_last_error?: string
  ws_connected_at?: string
  published_count: number
  today_assists: number
  assist_enabled: boolean
  assist_quota: {
    in_flight: number
    max_concurrency: number
    hourly_used: number
    hourly_limit: number
    hourly_remaining: number
    daily_used: number
    daily_limit: number
    daily_remaining: number
  }
}

type PoolResource = {
  sha1: string
  file_size: number
  file_name: string
  media_type?: string
  tmdb_id?: number
  tmdb_title?: string
  tmdb_year?: number
  season?: number
  episode?: number
  quality?: string
  source?: string
  video_codec?: string
  ed2k?: string
  has_ed2k: boolean
  online_holders_count: number
  total_holders_count: number
  updated_at: number
}

type PublishedFile = {
  id: number
  driver_name: string
  sha1: string
  file_size: number
  file_name: string
  file_path: string
  ed2k?: string
  media_type?: string
  tmdb_id?: number
  tmdb_title?: string
  season?: number
  episode?: number
  enabled: boolean
  published_at: string
}

type TransferLog = {
  id: number
  direction: "assist" | "receive"
  sha1: string
  file_name: string
  peer_node_id?: string
  status: string
  fallback_used?: string
  latency_ms: number
  error_message?: string
  created_at: string
}

type Account115 = { id: string; name: string; role: string }

const defaultConfig: HexPoolConfig = {
  enabled: false,
  pool_url: "",
  node_name: "",
  node_id: "",
  node_token: "",
  approval_status: "",
  callback_url: "",
  callback_secret: "",
  publish_driver: "",
  publish_mode: "organizer",
  publish_dirs: [],
  assist_enabled: true,
  assist_max_qps: 0.2,
  assist_max_per_hour: 60,
  assist_max_per_day: 300,
  assist_max_concurrency: 2,
  receive_driver: "",
  receive_dir: "/HexPool收件箱",
  ed2k_fallback_enabled: true,
  auto_pipeline: false,
}

function formatBytes(bytes: number) {
  if (!bytes || bytes <= 0) return "0 B"
  const units = ["B", "KB", "MB", "GB", "TB"]
  let i = 0
  let v = bytes
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return `${v.toFixed(i === 0 ? 0 : 2)} ${units[i]}`
}

function formatTime(v?: string) {
  if (!v) return "-"
  const d = new Date(v)
  if (Number.isNaN(d.getTime())) return v
  return d.toLocaleString("zh-CN", { hour12: false })
}

export default function HexPoolPage() {
  const { toast } = useToast()
  const showToast = useCallback(
    (title: string, description?: string, variant: "info" | "success" | "error" = "info") => {
      toast({ text: description ? `${title}：${description}` : title, variant })
    },
    [toast]
  )
  const [tab, setTab] = useState<HexPoolTab>("pool")
  const [status, setStatus] = useState<HexPoolStatus | null>(null)
  const [cfg, setCfg] = useState<HexPoolConfig>(defaultConfig)
  const [publishDirsText, setPublishDirsText] = useState("")
  const [accounts115, setAccounts115] = useState<Account115[]>([])
  const [saving, setSaving] = useState(false)

  // Onboarding helpers
  const [applyNote, setApplyNote] = useState("")
  const [inviteCode, setInviteCode] = useState("")
  const [joining, setJoining] = useState(false)

  // Resource pool tab
  const [poolQuery, setPoolQuery] = useState("")
  const [poolTMDB, setPoolTMDB] = useState("")
  const [onlineOnly, setOnlineOnly] = useState(true)
  const [poolItems, setPoolItems] = useState<PoolResource[]>([])
  const [poolTotal, setPoolTotal] = useState(0)
  const [poolLoading, setPoolLoading] = useState(false)
  const [receivingSha, setReceivingSha] = useState<string | null>(null)

  // Shares tab
  const [shares, setShares] = useState<PublishedFile[]>([])
  const [sharesLoading, setSharesLoading] = useState(false)
  const [syncing, setSyncing] = useState(false)

  // Logs tab
  const [logs, setLogs] = useState<TransferLog[]>([])
  const [logFilter, setLogFilter] = useState<"" | "assist" | "receive">("")
  const [logsLoading, setLogsLoading] = useState(false)

  const loadStatus = useCallback(async () => {
    try {
      const res = await apiFetch("/api/hexpool/status")
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "加载状态失败")
      setStatus(data.status)
      const merged: HexPoolConfig = {
        ...defaultConfig,
        ...(data.config || {}),
        publish_dirs: Array.isArray(data.config?.publish_dirs) ? data.config.publish_dirs : [],
      }
      setCfg(merged)
      setPublishDirsText((merged.publish_dirs || []).join("\n"))
    } catch (e) {
      showToast("加载 HexPool 状态失败", String(e), "error")
    }
  }, [showToast])

  const loadAccounts = useCallback(async () => {
    try {
      const res = await apiFetch("/api/files/roots")
      const data = await res.json()
      if (res.ok && Array.isArray(data.accounts_115)) {
        setAccounts115(data.accounts_115)
      }
    } catch {
      // ignore
    }
  }, [])

  const loadPool = useCallback(async () => {
    setPoolLoading(true)
    try {
      const params = new URLSearchParams()
      if (poolQuery.trim()) params.set("q", poolQuery.trim())
      if (poolTMDB.trim()) params.set("tmdb_id", poolTMDB.trim())
      if (onlineOnly) params.set("online_only", "true")
      params.set("page_size", "40")
      const res = await apiFetch(`/api/hexpool/browse?${params.toString()}`)
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "检索失败")
      setPoolItems(Array.isArray(data.items) ? data.items : [])
      setPoolTotal(Number(data.total || 0))
    } catch (e) {
      showToast("检索资源池失败", String(e), "error")
    } finally {
      setPoolLoading(false)
    }
  }, [onlineOnly, poolQuery, poolTMDB, showToast])

  const loadShares = useCallback(async () => {
    setSharesLoading(true)
    try {
      const res = await apiFetch("/api/hexpool/published?page_size=100")
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "加载白名单失败")
      setShares(Array.isArray(data.items) ? data.items : [])
    } catch (e) {
      showToast("加载我的共享失败", String(e), "error")
    } finally {
      setSharesLoading(false)
    }
  }, [showToast])

  const loadLogs = useCallback(async () => {
    setLogsLoading(true)
    try {
      const q = logFilter ? `?direction=${logFilter}&limit=100` : "?limit=100"
      const res = await apiFetch(`/api/hexpool/logs${q}`)
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "加载日志失败")
      setLogs(Array.isArray(data.items) ? data.items : [])
    } catch (e) {
      showToast("加载审计日志失败", String(e), "error")
    } finally {
      setLogsLoading(false)
    }
  }, [logFilter, showToast])

  useEffect(() => {
    loadStatus()
    loadAccounts()
  }, [loadStatus, loadAccounts])

  useEffect(() => {
    if (tab === "pool" && status?.enabled && cfg.pool_url) loadPool()
    if (tab === "shares") loadShares()
    if (tab === "logs") loadLogs()
  }, [tab, status?.enabled, cfg.pool_url, loadPool, loadShares, loadLogs])

  const handleSaveConfig = async () => {
    setSaving(true)
    try {
      const payload: HexPoolConfig = {
        ...cfg,
        publish_dirs: publishDirsText
          .split("\n")
          .map(s => s.trim())
          .filter(Boolean),
      }
      const res = await apiFetch("/api/hexpool/config", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "保存失败")
      setStatus(data.status)
      showToast("HexPool 配置已保存并重载", undefined, "success")
    } catch (e) {
      showToast("保存配置失败", String(e), "error")
    } finally {
      setSaving(false)
    }
  }

  const handleApplyJoin = async () => {
    setJoining(true)
    try {
      const res = await apiFetch("/api/hexpool/apply", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          pool_url: cfg.pool_url,
          node_name: cfg.node_name,
          note: applyNote,
          callback_url: cfg.callback_url,
          callback_secret: cfg.callback_secret,
        }),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "提交申请失败")
      showToast("接入申请已提交", data.message || "等待网关管理员审批", "success")
      await loadStatus()
    } catch (e) {
      showToast("提交接入申请失败", String(e), "error")
    } finally {
      setJoining(false)
    }
  }

  const handleCheckApproval = async () => {
    setJoining(true)
    try {
      const res = await apiFetch("/api/hexpool/apply/status", { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "查询审批状态失败")
      showToast(
        data.activated ? "审批已通过并自动上线" : `当前审批状态: ${data.status}`,
        data.message,
        data.activated ? "success" : "info"
      )
      await loadStatus()
    } catch (e) {
      showToast("查询审批状态失败", String(e), "error")
    } finally {
      setJoining(false)
    }
  }

  const handleInviteRegister = async () => {
    setJoining(true)
    try {
      const res = await apiFetch("/api/hexpool/register", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          pool_url: cfg.pool_url,
          invite_code: inviteCode,
          node_name: cfg.node_name,
          callback_url: cfg.callback_url,
          callback_secret: cfg.callback_secret,
        }),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "注册失败")
      setInviteCode("")
      showToast("邀请码注册成功", "已自动保存节点凭证并接入网关", "success")
      await loadStatus()
    } catch (e) {
      showToast("邀请码注册失败", String(e), "error")
    } finally {
      setJoining(false)
    }
  }

  const handleSyncPublish = async () => {
    setSyncing(true)
    try {
      const res = await apiFetch("/api/hexpool/publish/sync", { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "同步失败")
      showToast(
        "共享索引同步完成",
        `扫描 ${data.summary?.scanned ?? 0} 条，本地有效 ${data.summary?.local_enabled ?? 0} 条，上报网关 ${data.summary?.upserted ?? 0} 条`,
        "success"
      )
      await Promise.all([loadShares(), loadStatus()])
    } catch (e) {
      showToast("同步共享失败", String(e), "error")
    } finally {
      setSyncing(false)
    }
  }

  const handleToggleShare = async (item: PublishedFile, enabled: boolean) => {
    try {
      const res = await apiFetch(`/api/hexpool/published/${item.id}`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ enabled }),
      })
      if (!res.ok) throw new Error("更新失败")
      await Promise.all([loadShares(), loadStatus()])
    } catch (e) {
      showToast("操作失败", String(e), "error")
    }
  }

  const handleDeleteShare = async (item: PublishedFile) => {
    try {
      const res = await apiFetch(`/api/hexpool/published/${item.id}`, { method: "DELETE" })
      if (!res.ok) throw new Error("下架失败")
      showToast("已从本地白名单与网关下架", item.file_name, "success")
      await Promise.all([loadShares(), loadStatus()])
    } catch (e) {
      showToast("下架失败", String(e), "error")
    }
  }

  const handleReceiveOne = async (item: PoolResource) => {
    setReceivingSha(item.sha1)
    try {
      const res = await apiFetch("/api/hexpool/receive", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          sha1: item.sha1,
          file_name: item.file_name,
          file_size: item.file_size,
          ed2k: item.ed2k || "",
        }),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "发起秒传失败")
      showToast(
        "已提交协作秒传任务",
        `${item.file_name} (任务 ${data.task_id})，可在「协助与秒传记录」查看结果`,
        "success"
      )
    } catch (e) {
      showToast("秒传提交失败", String(e), "error")
    } finally {
      setReceivingSha(null)
    }
  }

  const tabs: { id: HexPoolTab; label: string; icon: typeof Search }[] = [
    { id: "pool", label: "资源池", icon: CloudDownload },
    { id: "shares", label: "我的共享", icon: Share2 },
    { id: "config", label: "接入与风控配置", icon: Shield },
    { id: "logs", label: "协助与秒传记录", icon: History },
  ]

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-lg font-semibold tracking-tight">HexPool 分布式协作秒传</h1>
          <p className="text-xs text-muted-foreground">
            审批制私密网关 · 零 Cookie 出境 · 零 CDN 直链跨网 · 支持 115 status=7 Range 算签协作与 ed2k 离线兜底
          </p>
        </div>
        <div className="flex items-center gap-2">
          <Badge variant={status?.ws_connected ? "success" : "default"} className="gap-1.5 px-2.5 py-1">
            {status?.ws_connected ? <Wifi className="h-3.5 w-3.5" /> : <WifiOff className="h-3.5 w-3.5" />}
            {status?.ws_connected ? "WS 网关在线" : status?.enabled ? "未连接网关" : "未启用"}
          </Badge>
          <Button variant="outline" size="sm" onClick={loadStatus}>
            <RefreshCw className="mr-1.5 h-3.5 w-3.5" />
            刷新状态
          </Button>
        </div>
      </div>

      {/* Overview Stats */}
      <div className="grid grid-cols-2 gap-3 md:grid-cols-4">
        <Card>
          <CardContent className="p-4">
            <div className="text-xs text-muted-foreground">节点审批状态</div>
            <div className="mt-1 flex items-center gap-2 text-base font-semibold">
              <span>{status?.approval_status || (status?.node_id ? "approved" : "未加入")}</span>
            </div>
            <div className="mt-0.5 truncate font-mono text-[11px] text-muted-foreground">{status?.node_id || "-"}</div>
          </CardContent>
        </Card>
        <Card>
          <CardContent className="p-4">
            <div className="text-xs text-muted-foreground">已授权共享白名单</div>
            <div className="mt-1 text-xl font-semibold">{status?.published_count ?? 0}</div>
            <div className="mt-0.5 text-[11px] text-muted-foreground">仅白名单 SHA1 可协助算签</div>
          </CardContent>
        </Card>
        <Card>
          <CardContent className="p-4">
            <div className="text-xs text-muted-foreground">今日协助 / 日配额</div>
            <div className="mt-1 text-xl font-semibold">
              {status?.today_assists ?? 0} / {status?.assist_quota?.daily_limit ?? cfg.assist_max_per_day}
            </div>
            <div className="mt-0.5 text-[11px] text-muted-foreground">
              小时剩余 {status?.assist_quota?.hourly_remaining ?? cfg.assist_max_per_hour}
            </div>
          </CardContent>
        </Card>
        <Card>
          <CardContent className="p-4">
            <div className="text-xs text-muted-foreground">协助算签状态</div>
            <div className="mt-1 text-base font-semibold">{status?.assist_enabled ? "已开启 (低优先级)" : "已关闭"}</div>
            <div className="mt-0.5 truncate text-[11px] text-muted-foreground">
              {status?.ws_last_error || "不抢占 Emby 主播放队列"}
            </div>
          </CardContent>
        </Card>
      </div>

      {/* Tab Bar */}
      <div className="flex flex-wrap gap-2 border-b border-border pb-2">
        {tabs.map(t => {
          const Icon = t.icon
          return (
            <button
              key={t.id}
              onClick={() => setTab(t.id)}
              className={cn(
                "inline-flex items-center gap-1.5 rounded-md px-3 py-1.5 text-xs font-medium transition-colors",
                tab === t.id
                  ? "bg-primary text-primary-foreground"
                  : "bg-muted/50 text-muted-foreground hover:bg-muted hover:text-foreground"
              )}
            >
              <Icon className="h-3.5 w-3.5" />
              {t.label}
            </button>
          )
        })}
      </div>

      {/* Tab 1: Resource Pool */}
      {tab === "pool" && (
        <Card>
          <CardHeader className="pb-3">
            <CardTitle className="text-sm">HexPool 圈内资源池</CardTitle>
            <CardDescription className="text-xs">
              按片名或 TMDB ID 检索在线持有人资源，点击「秒传到我的 115」直接触发协作入盘。
            </CardDescription>
          </CardHeader>
          <CardContent className="space-y-3">
            <div className="flex flex-wrap items-center gap-2">
              <Input
                value={poolQuery}
                onChange={e => setPoolQuery(e.target.value)}
                onKeyDown={e => e.key === "Enter" && loadPool()}
                placeholder="搜索片名 / 文件名 / SHA1..."
                className="w-60"
              />
              <Input
                value={poolTMDB}
                onChange={e => setPoolTMDB(e.target.value)}
                onKeyDown={e => e.key === "Enter" && loadPool()}
                placeholder="TMDB ID"
                className="w-28"
              />
              <label className="flex items-center gap-1.5 text-xs text-muted-foreground">
                <Switch checked={onlineOnly} onCheckedChange={setOnlineOnly} />
                仅看在线源
              </label>
              <Button size="sm" onClick={loadPool} disabled={poolLoading}>
                <Search className="mr-1.5 h-3.5 w-3.5" />
                {poolLoading ? "检索中..." : "搜索"}
              </Button>
              <span className="ml-auto text-xs text-muted-foreground">共 {poolTotal} 条</span>
            </div>

            <div className="overflow-x-auto rounded-md border border-border">
              <table className="w-full text-left text-xs">
                <thead className="border-b border-border bg-muted/40 text-muted-foreground">
                  <tr>
                    <th className="px-3 py-2">资源名称 / TMDB</th>
                    <th className="px-3 py-2">规格</th>
                    <th className="px-3 py-2">大小</th>
                    <th className="px-3 py-2">在线源 / 兜底</th>
                    <th className="px-3 py-2 text-right">操作</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border">
                  {poolItems.length === 0 ? (
                    <tr>
                      <td colSpan={5} className="px-3 py-8 text-center text-muted-foreground">
                        {status?.enabled ? "暂无匹配资源，尝试取消「仅看在线源」或更换关键词" : "请先在「接入与风控配置」加入 HexPool 网关并启用"}
                      </td>
                    </tr>
                  ) : (
                    poolItems.map(item => (
                      <tr key={item.sha1} className="hover:bg-muted/20">
                        <td className="px-3 py-2.5">
                          <div className="font-medium text-foreground">{item.tmdb_title || item.file_name}</div>
                          <div className="mt-0.5 font-mono text-[11px] text-muted-foreground">{item.file_name}</div>
                        </td>
                        <td className="px-3 py-2.5 text-muted-foreground">
                          <div className="flex flex-wrap gap-1">
                            {item.tmdb_id ? <Badge variant="outline">TMDB {item.tmdb_id}</Badge> : null}
                            {item.season ? <Badge variant="default">S{String(item.season).padStart(2, "0")}E{String(item.episode || 0).padStart(2, "0")}</Badge> : null}
                            {item.quality ? <Badge variant="default">{item.quality}</Badge> : null}
                          </div>
                        </td>
                        <td className="px-3 py-2.5 font-mono">{formatBytes(item.file_size)}</td>
                        <td className="px-3 py-2.5">
                          <div className="flex items-center gap-1.5">
                            <Badge variant={item.online_holders_count > 0 ? "success" : "default"}>
                              在线 {item.online_holders_count} / {item.total_holders_count}
                            </Badge>
                            {item.has_ed2k && <Badge variant="outline">ed2k</Badge>}
                          </div>
                        </td>
                        <td className="px-3 py-2.5 text-right">
                          <Button
                            size="sm"
                            disabled={receivingSha === item.sha1}
                            onClick={() => handleReceiveOne(item)}
                          >
                            <CloudDownload className="mr-1.5 h-3.5 w-3.5" />
                            {receivingSha === item.sha1 ? "提交中..." : "秒传到我的 115"}
                          </Button>
                        </td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </CardContent>
        </Card>
      )}

      {/* Tab 2: My Shares */}
      {tab === "shares" && (
        <Card>
          <CardHeader className="pb-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <CardTitle className="text-sm">我的授权共享白名单</CardTitle>
                <CardDescription className="text-xs">
                  源节点仅对下表已启用的本地白名单文件提供 status=7 Range 算签，PickCode 永远留在本地。
                </CardDescription>
              </div>
              <div className="flex items-center gap-2">
                <Button size="sm" onClick={handleSyncPublish} disabled={syncing}>
                  <RefreshCw className={cn("mr-1.5 h-3.5 w-3.5", syncing && "animate-spin")} />
                  {syncing ? "扫描并同步中..." : "立即扫描并同步到网关"}
                </Button>
              </div>
            </div>
          </CardHeader>
          <CardContent className="space-y-3">
            <div className="overflow-x-auto rounded-md border border-border">
              <table className="w-full text-left text-xs">
                <thead className="border-b border-border bg-muted/40 text-muted-foreground">
                  <tr>
                    <th className="px-3 py-2">文件名 / 路径</th>
                    <th className="px-3 py-2">账号 / TMDB</th>
                    <th className="px-3 py-2">大小</th>
                    <th className="px-3 py-2">白名单状态</th>
                    <th className="px-3 py-2 text-right">操作</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border">
                  {sharesLoading ? (
                    <tr><td colSpan={5} className="px-3 py-6 text-center text-muted-foreground">加载中...</td></tr>
                  ) : shares.length === 0 ? (
                    <tr><td colSpan={5} className="px-3 py-8 text-center text-muted-foreground">暂无共享记录，点击右上角「立即扫描并同步到网关」从已整理影片或指定目录导入。</td></tr>
                  ) : (
                    shares.map(item => (
                      <tr key={item.id} className="hover:bg-muted/20">
                        <td className="px-3 py-2.5">
                          <div className="font-medium">{item.file_name}</div>
                          <div className="font-mono text-[11px] text-muted-foreground">{item.file_path || item.sha1}</div>
                        </td>
                        <td className="px-3 py-2.5">
                          <div className="flex flex-wrap gap-1">
                            {item.driver_name && <Badge variant="outline">{item.driver_name}</Badge>}
                            {item.tmdb_id ? <Badge variant="default">TMDB {item.tmdb_id}</Badge> : null}
                            {item.ed2k ? <Badge variant="outline">ed2k</Badge> : null}
                          </div>
                        </td>
                        <td className="px-3 py-2.5 font-mono">{formatBytes(item.file_size)}</td>
                        <td className="px-3 py-2.5">
                          <Switch checked={item.enabled} onCheckedChange={v => handleToggleShare(item, v)} />
                        </td>
                        <td className="px-3 py-2.5 text-right">
                          <Button variant="ghost" size="sm" onClick={() => handleDeleteShare(item)}>
                            <Trash2 className="h-3.5 w-3.5 text-destructive" />
                          </Button>
                        </td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </CardContent>
        </Card>
      )}

      {/* Tab 3: Config & Onboarding */}
      {tab === "config" && (
        <div className="grid gap-4 lg:grid-cols-2">
          <Card>
            <CardHeader className="pb-3">
              <CardTitle className="text-sm">网关接入（审批制 / 邀请码）</CardTitle>
              <CardDescription className="text-xs">
                默认使用 WebSocket 反向隧道，家宽 NAS 无需公网 IP。加入私密网关可提交审批申请或使用好友发放的一次性邀请码。
              </CardDescription>
            </CardHeader>
            <CardContent className="space-y-3 text-xs">
              <div className="flex items-center justify-between rounded-md border border-border px-3 py-2">
                <div>
                  <div className="font-medium">启用 HexPool 节点</div>
                  <div className="text-[11px] text-muted-foreground">启用后自动维持与网关的 WS 长连接</div>
                </div>
                <Switch checked={cfg.enabled} onCheckedChange={v => setCfg(prev => ({ ...prev, enabled: v }))} />
              </div>

              <div className="space-y-1">
                <label className="text-muted-foreground">HexPool 网关地址</label>
                <Input
                  value={cfg.pool_url}
                  onChange={e => setCfg(prev => ({ ...prev, pool_url: e.target.value }))}
                  placeholder="https://pool.example.com"
                />
              </div>

              <div className="space-y-1">
                <label className="text-muted-foreground">本机节点昵称（展示给圈内好友）</label>
                <Input
                  value={cfg.node_name}
                  onChange={e => setCfg(prev => ({ ...prev, node_name: e.target.value }))}
                  placeholder="例如：MyNAS-Home"
                />
              </div>

              <div className="rounded-md border border-border bg-muted/20 p-3 space-y-2">
                <div className="font-medium flex items-center gap-1.5">
                  <UserPlus className="h-3.5 w-3.5" /> 方式一：提交接入申请（等待网关管理员审批）
                </div>
                <Input
                  value={applyNote}
                  onChange={e => setApplyNote(e.target.value)}
                  placeholder="申请备注（如：我是老王的飞牛 NAS）"
                />
                <div className="flex gap-2">
                  <Button size="sm" variant="secondary" onClick={handleApplyJoin} disabled={joining || !cfg.pool_url}>
                    提交加入申请
                  </Button>
                  <Button size="sm" variant="outline" onClick={handleCheckApproval} disabled={joining || !cfg.node_id}>
                    <CheckCircle2 className="mr-1.5 h-3.5 w-3.5" />
                    检查审批并领取凭证
                  </Button>
                </div>
              </div>

              <div className="rounded-md border border-border bg-muted/20 p-3 space-y-2">
                <div className="font-medium flex items-center gap-1.5">
                  <KeyRound className="h-3.5 w-3.5" /> 方式二：使用一次性邀请码秒批加入
                </div>
                <div className="flex gap-2">
                  <Input
                    value={inviteCode}
                    onChange={e => setInviteCode(e.target.value)}
                    placeholder="输入 HP-XXXXXXXXXXXX"
                  />
                  <Button size="sm" onClick={handleInviteRegister} disabled={joining || !cfg.pool_url || !inviteCode.trim()}>
                    一键注册
                  </Button>
                </div>
              </div>

              <div className="grid grid-cols-2 gap-2">
                <div className="space-y-1">
                  <label className="text-muted-foreground">可选公网回调 URL (Webhook 兜底)</label>
                  <Input
                    value={cfg.callback_url}
                    onChange={e => setCfg(prev => ({ ...prev, callback_url: e.target.value }))}
                    placeholder="留空则纯 WS 连接"
                  />
                </div>
                <div className="space-y-1">
                  <label className="text-muted-foreground">Webhook HMAC Secret</label>
                  <Input
                    type="password"
                    value={cfg.callback_secret}
                    onChange={e => setCfg(prev => ({ ...prev, callback_secret: e.target.value }))}
                    placeholder="留空禁用回调端点"
                  />
                </div>
              </div>
            </CardContent>
          </Card>

          <Card>
            <CardHeader className="pb-3">
              <CardTitle className="text-sm">共享来源、风控限流与接收设置</CardTitle>
              <CardDescription className="text-xs">
                协助算签全程使用低优先级背景队列并独立限流，确保不影响 Emby 主播放体验。
              </CardDescription>
            </CardHeader>
            <CardContent className="space-y-3 text-xs">
              <div className="grid grid-cols-2 gap-2">
                <div className="space-y-1">
                  <label className="text-muted-foreground">共享上报模式</label>
                  <select
                    value={cfg.publish_mode}
                    onChange={e => setCfg(prev => ({ ...prev, publish_mode: e.target.value as HexPoolConfig["publish_mode"] }))}
                    className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                  >
                    <option value="organizer">已整理影片自动上报 (推荐)</option>
                    <option value="dirs">按指定网盘目录上报</option>
                    <option value="manual">仅手动白名单上报</option>
                  </select>
                </div>
                <div className="space-y-1">
                  <label className="text-muted-foreground">默认共享 115 账号</label>
                  <select
                    value={cfg.publish_driver}
                    onChange={e => setCfg(prev => ({ ...prev, publish_driver: e.target.value }))}
                    className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                  >
                    <option value="">自动匹配整理任务账号</option>
                    {accounts115.map(a => (
                      <option key={a.id} value={a.name}>{a.name} ({a.role})</option>
                    ))}
                  </select>
                </div>
              </div>

              <div className="space-y-1">
                <label className="text-muted-foreground">允许共享目录前缀白名单（每行一个，留空不限）</label>
                <textarea
                  rows={2}
                  value={publishDirsText}
                  onChange={e => setPublishDirsText(e.target.value)}
                  placeholder="/媒体库/电影&#10;/媒体库/剧集"
                  className="w-full rounded-md border border-input bg-background p-2 font-mono text-xs"
                />
              </div>

              <div className="flex items-center justify-between rounded-md border border-border px-3 py-2">
                <div>
                  <div className="font-medium">允许协助圈内节点算签</div>
                  <div className="text-[11px] text-muted-foreground">关闭后本机只接收、不响应算签请求</div>
                </div>
                <Switch checked={cfg.assist_enabled} onCheckedChange={v => setCfg(prev => ({ ...prev, assist_enabled: v }))} />
              </div>

              <div className="grid grid-cols-2 gap-2 md:grid-cols-4">
                <div className="space-y-1">
                  <label className="text-muted-foreground">最大 QPS</label>
                  <Input
                    type="number"
                    step="0.1"
                    value={cfg.assist_max_qps}
                    onChange={e => setCfg(prev => ({ ...prev, assist_max_qps: Number(e.target.value) }))}
                  />
                </div>
                <div className="space-y-1">
                  <label className="text-muted-foreground">每小时上限</label>
                  <Input
                    type="number"
                    value={cfg.assist_max_per_hour}
                    onChange={e => setCfg(prev => ({ ...prev, assist_max_per_hour: Number(e.target.value) }))}
                  />
                </div>
                <div className="space-y-1">
                  <label className="text-muted-foreground">每日上限</label>
                  <Input
                    type="number"
                    value={cfg.assist_max_per_day}
                    onChange={e => setCfg(prev => ({ ...prev, assist_max_per_day: Number(e.target.value) }))}
                  />
                </div>
                <div className="space-y-1">
                  <label className="text-muted-foreground">并发上限</label>
                  <Input
                    type="number"
                    value={cfg.assist_max_concurrency}
                    onChange={e => setCfg(prev => ({ ...prev, assist_max_concurrency: Number(e.target.value) }))}
                  />
                </div>
              </div>

              <div className="grid grid-cols-2 gap-2">
                <div className="space-y-1">
                  <label className="text-muted-foreground">默认接收秒传 115 账号</label>
                  <select
                    value={cfg.receive_driver}
                    onChange={e => setCfg(prev => ({ ...prev, receive_driver: e.target.value }))}
                    className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                  >
                    <option value="">默认主 115 账号</option>
                    {accounts115.map(a => (
                      <option key={a.id} value={a.name}>{a.name} ({a.role})</option>
                    ))}
                  </select>
                </div>
                <div className="space-y-1">
                  <label className="text-muted-foreground">默认接收保存目录</label>
                  <Input
                    value={cfg.receive_dir}
                    onChange={e => setCfg(prev => ({ ...prev, receive_dir: e.target.value }))}
                    placeholder="/HexPool收件箱"
                  />
                </div>
              </div>

              <div className="flex flex-wrap items-center justify-between gap-3 pt-1">
                <label className="flex items-center gap-2">
                  <Switch checked={cfg.ed2k_fallback_enabled} onCheckedChange={v => setCfg(prev => ({ ...prev, ed2k_fallback_enabled: v }))} />
                  无在线源时自动走 ed2k 离线兜底
                </label>
                <label className="flex items-center gap-2">
                  <Switch checked={cfg.auto_pipeline} onCheckedChange={v => setCfg(prev => ({ ...prev, auto_pipeline: v }))} />
                  入盘后自动触发整理/STRM 管道
                </label>
              </div>

              <div className="flex justify-end pt-2">
                <Button onClick={handleSaveConfig} disabled={saving}>
                  {saving ? "保存中..." : "保存配置"}
                </Button>
              </div>
            </CardContent>
          </Card>
        </div>
      )}

      {/* Tab 4: Logs */}
      {tab === "logs" && (
        <Card>
          <CardHeader className="pb-3">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <CardTitle className="text-sm">协助算签与接收秒传审计日志</CardTitle>
                <CardDescription className="text-xs">透明记录每一次协助算签与接收秒传的通道、耗时与状态。</CardDescription>
              </div>
              <div className="flex items-center gap-2">
                <select
                  value={logFilter}
                  onChange={e => setLogFilter(e.target.value as "" | "assist" | "receive")}
                  className="h-8 rounded-md border border-input bg-background px-2 text-xs"
                >
                  <option value="">全部方向</option>
                  <option value="receive">接收秒传 (receive)</option>
                  <option value="assist">协助算签 (assist)</option>
                </select>
                <Button variant="outline" size="sm" onClick={loadLogs} disabled={logsLoading}>
                  <RefreshCw className={cn("mr-1.5 h-3.5 w-3.5", logsLoading && "animate-spin")} />
                  刷新
                </Button>
              </div>
            </div>
          </CardHeader>
          <CardContent>
            <div className="overflow-x-auto rounded-md border border-border">
              <table className="w-full text-left text-xs">
                <thead className="border-b border-border bg-muted/40 text-muted-foreground">
                  <tr>
                    <th className="px-3 py-2">时间</th>
                    <th className="px-3 py-2">方向 / 方式</th>
                    <th className="px-3 py-2">文件 / SHA1</th>
                    <th className="px-3 py-2">结果 / 耗时</th>
                    <th className="px-3 py-2">说明</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-border">
                  {logs.length === 0 ? (
                    <tr><td colSpan={5} className="px-3 py-8 text-center text-muted-foreground">暂无审计日志</td></tr>
                  ) : (
                    logs.map(log => (
                      <tr key={log.id} className="hover:bg-muted/20">
                        <td className="px-3 py-2 text-muted-foreground whitespace-nowrap">{formatTime(log.created_at)}</td>
                        <td className="px-3 py-2">
                          <div className="flex items-center gap-1">
                            <Badge variant={log.direction === "receive" ? "primary" : "default"}>
                              {log.direction === "receive" ? "接收" : "协助"}
                            </Badge>
                            {log.fallback_used && <Badge variant="outline">{log.fallback_used}</Badge>}
                          </div>
                        </td>
                        <td className="px-3 py-2">
                          <div className="font-medium">{log.file_name || "-"}</div>
                          <div className="font-mono text-[11px] text-muted-foreground">{log.sha1}</div>
                        </td>
                        <td className="px-3 py-2 whitespace-nowrap">
                          <Badge variant={log.status === "success" ? "success" : log.status === "skipped" ? "default" : "destructive"}>
                            {log.status}
                          </Badge>
                          <span className="ml-1.5 font-mono text-[11px] text-muted-foreground">{log.latency_ms} ms</span>
                        </td>
                        <td className="px-3 py-2 text-muted-foreground">
                          {log.peer_node_id ? `对端: ${log.peer_node_id} ` : ""}
                          {log.error_message || "-"}
                        </td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          </CardContent>
        </Card>
      )}
    </div>
  )
}
