import { useCallback, useEffect, useMemo, useState } from "react"
import { Clock, Flame, HardDrive, RefreshCw, Search, Server, Trash2, Zap } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { EmptyState } from "@/components/ui/empty-state"
import { Input } from "@/components/ui/input"
import { apiFetch } from "@/lib/utils"
import { useToast } from "@/lib/toast"
import { useServerEvent } from "@/lib/sse"
import { getErrorMessage } from "@/lib/config"

interface DirectCacheItem {
  key: string
  file_name: string
  source: string
  pick_code?: string
  user_agent?: string
  driver_name: string
  driver_type: string
  account_name: string
  cdn_host?: string
  created_at: string
  expires_at: string
  ttl_remaining_sec: number
  endpoint?: string
}

interface DirectCacheResponse {
  available: boolean
  reachable_endpoints: number
  total_endpoints: number
  count: number
  items: DirectCacheItem[]
  cache_ttl: number
  playback_preheat: boolean
  detail_preheat_enabled: boolean
  detail_preheat_delay_ms: number
}

function formatTTL(sec: number): string {
  if (sec <= 0) return "已过期"
  const h = Math.floor(sec / 3600)
  const m = Math.floor((sec % 3600) / 60)
  const s = sec % 60
  if (h > 0) return `${h}h ${m}m`
  if (m > 0) return `${m}m ${s}s`
  return `${s}s`
}

function formatClock(iso?: string): string {
  if (!iso) return "-"
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return "-"
  return d.toLocaleTimeString("zh-CN", { hour12: false })
}

export default function DirectCachePanel() {
  const { toast } = useToast()
  const [data, setData] = useState<DirectCacheResponse | null>(null)
  const [loading, setLoading] = useState(true)
  const [refreshing, setRefreshing] = useState(false)
  const [query, setQuery] = useState("")
  const [deletingKey, setDeletingKey] = useState<string | null>(null)
  const [clearingAll, setClearingAll] = useState(false)
  const [nowMs, setNowMs] = useState(() => Date.now())

  const loadCache = useCallback(async (silent = false) => {
    if (!silent) setRefreshing(true)
    try {
      const res = await apiFetch("/api/playback/direct-cache")
      const body = await res.json().catch(() => null)
      if (!res.ok || !body) {
        throw new Error(body?.error || "获取活跃直链缓存失败")
      }
      setData(body as DirectCacheResponse)
      setNowMs(Date.now())
    } catch (err) {
      if (!silent) {
        toast({ text: getErrorMessage(err, "获取活跃直链缓存失败"), variant: "error" })
      }
    } finally {
      setLoading(false)
      setRefreshing(false)
    }
  }, [toast])

  useEffect(() => {
    loadCache(true)
  }, [loadCache])

  useServerEvent(["playback"], () => {
    loadCache(true)
  })

  // 本地 1s 刷新剩余 TTL 倒计时，无需请求后端
  useEffect(() => {
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000)
    return () => window.clearInterval(timer)
  }, [])

  const filteredItems = useMemo(() => {
    const list = data?.items ?? []
    const q = query.trim().toLowerCase()
    if (!q) return list
    return list.filter(item =>
      (item.file_name || "").toLowerCase().includes(q) ||
      (item.pick_code || "").toLowerCase().includes(q) ||
      (item.source || "").toLowerCase().includes(q) ||
      (item.account_name || "").toLowerCase().includes(q) ||
      (item.driver_name || "").toLowerCase().includes(q) ||
      (item.cdn_host || "").toLowerCase().includes(q) ||
      (item.user_agent || "").toLowerCase().includes(q),
    )
  }, [data, query])

  const liveItems = useMemo(() => {
    return filteredItems.map(item => {
      const expMs = new Date(item.expires_at).getTime()
      const remaining = Number.isNaN(expMs)
        ? item.ttl_remaining_sec
        : Math.max(0, Math.floor((expMs - nowMs) / 1000))
      return { ...item, liveRemainingSec: remaining }
    })
  }, [filteredItems, nowMs])

  const expiringSoonCount = useMemo(
    () => liveItems.filter(it => it.liveRemainingSec > 0 && it.liveRemainingSec <= 60).length,
    [liveItems],
  )

  const handleDeleteOne = async (key: string) => {
    setDeletingKey(key)
    try {
      const res = await apiFetch(`/api/playback/direct-cache?key=${encodeURIComponent(key)}`, {
        method: "DELETE",
      })
      const body = await res.json().catch(() => ({}))
      if (!res.ok) throw new Error(body?.error || "删除直链缓存失败")
      toast({ text: "已失效该条直链缓存", variant: "success" })
      await loadCache(true)
    } catch (err) {
      toast({ text: getErrorMessage(err, "删除直链缓存失败"), variant: "error" })
    } finally {
      setDeletingKey(null)
    }
  }

  const handleClearAll = async () => {
    setClearingAll(true)
    try {
      const res = await apiFetch("/api/playback/direct-cache", { method: "DELETE" })
      const body = await res.json().catch(() => ({}))
      if (!res.ok) throw new Error(body?.error || "清空直链缓存失败")
      toast({ text: `已清空全部活跃直链缓存（移除 ${body?.removed ?? 0} 条）`, variant: "success" })
      await loadCache(true)
    } catch (err) {
      toast({ text: getErrorMessage(err, "清空直链缓存失败"), variant: "error" })
    } finally {
      setClearingAll(false)
    }
  }

  return (
    <div className="space-y-4">
      {/* 顶部 Liquid Glass 概览卡 */}
      <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
        <div className="glass-surface rounded-2xl border border-border/60 p-4">
          <div className="flex items-center justify-between text-xs text-muted-foreground">
            <span>活跃直链缓存</span>
            <Zap className="h-3.5 w-3.5 text-primary" />
          </div>
          <div className="mt-1.5 text-2xl font-bold tracking-tight tabular-nums text-foreground">
            {data?.count ?? 0}
          </div>
          <div className="mt-1 text-[11px] text-muted-foreground">
            {expiringSoonCount > 0 ? `${expiringSoonCount} 条将在 60s 内过期` : "302 秒开直链内存命中池"}
          </div>
        </div>

        <div className="glass-surface rounded-2xl border border-border/60 p-4">
          <div className="flex items-center justify-between text-xs text-muted-foreground">
            <span>详情页预热</span>
            <Flame className="h-3.5 w-3.5 text-amber-500" />
          </div>
          <div className="mt-1.5 flex items-center gap-2">
            <span className="text-lg font-semibold text-foreground">
              {data?.detail_preheat_enabled ? "已开启" : "已关闭"}
            </span>
            {data?.detail_preheat_enabled && (
              <Badge variant="success" className="text-[11px]">
                {data.detail_preheat_delay_ms}ms 防抖
              </Badge>
            )}
          </div>
          <div className="mt-1 text-[11px] text-muted-foreground">
            打开 Emby 详情页后自动 SingleFlight 预取
          </div>
        </div>

        <div className="glass-surface rounded-2xl border border-border/60 p-4">
          <div className="flex items-center justify-between text-xs text-muted-foreground">
            <span>默认缓存 TTL</span>
            <Clock className="h-3.5 w-3.5 text-sky-500" />
          </div>
          <div className="mt-1.5 text-2xl font-bold tracking-tight tabular-nums text-foreground">
            {data?.cache_ttl ?? 300}s
          </div>
          <div className="mt-1 text-[11px] text-muted-foreground">
            自动按 115 链接过期时间动态裁剪安全余量
          </div>
        </div>

        <div className="glass-surface rounded-2xl border border-border/60 p-4">
          <div className="flex items-center justify-between text-xs text-muted-foreground">
            <span>302 网关节点</span>
            <Server className="h-3.5 w-3.5 text-emerald-500" />
          </div>
          <div className="mt-1.5 flex items-center gap-2">
            <span className="text-2xl font-bold tracking-tight tabular-nums text-foreground">
              {data?.reachable_endpoints ?? 0}/{data?.total_endpoints ?? 1}
            </span>
            <Badge variant={data?.available ? "success" : "default"}>
              {data?.available ? "在线" : "未连接"}
            </Badge>
          </div>
          <div className="mt-1 text-[11px] text-muted-foreground">
            经本地 loopback 鉴权同步控制
          </div>
        </div>
      </div>

      {/* 检索与操作栏 */}
      <div className="glass-surface flex flex-wrap items-center justify-between gap-2.5 rounded-2xl border border-border/60 p-3.5">
        <div className="relative min-w-[220px] flex-1 max-w-md">
          <Search className="pointer-events-none absolute left-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
          <Input
            value={query}
            onChange={e => setQuery(e.target.value)}
            placeholder="搜索片名、PickCode、账号、CDN 域名或客户端..."
            className="h-9 pl-8 text-xs"
          />
        </div>
        <div className="flex items-center gap-2">
          <Button
            variant="outline"
            size="sm"
            onClick={() => loadCache(false)}
            disabled={refreshing}
          >
            <RefreshCw className={`h-3.5 w-3.5 ${refreshing ? "animate-spin" : ""}`} />
            刷新
          </Button>
          <Button
            variant="outline"
            size="sm"
            className="border-destructive/30 text-destructive hover:bg-destructive/10"
            onClick={handleClearAll}
            disabled={clearingAll || (data?.count ?? 0) === 0}
          >
            <Trash2 className="h-3.5 w-3.5" />
            清空全部
          </Button>
        </div>
      </div>

      {/* 活跃缓存列表 */}
      {loading ? (
        <div className="glass-surface h-48 animate-pulse rounded-2xl border border-border/60" />
      ) : !data?.available ? (
        <EmptyState
          icon={<Server className="h-5 w-5" />}
          title="302 播放网关暂不可达"
          description="请确认 Caddy redir302 服务已启动（默认监听 127.0.0.1:2083）。启动后将自动展示活跃直链缓存。"
        />
      ) : liveItems.length === 0 ? (
        <EmptyState
          icon={<HardDrive className="h-5 w-5" />}
          title={query.trim() ? "未找到匹配的直链缓存" : "当前暂无活跃 302 直链缓存"}
          description={query.trim() ? "尝试更换搜索关键字，或清空筛选条件。" : "当用户浏览 Emby 详情页预热或起播 115 影片时，直链缓存会实时显示在此处。"}
        />
      ) : (
        <div className="space-y-2.5">
          {liveItems.map(item => {
            const expiringSoon = item.liveRemainingSec <= 60
            return (
              <div
                key={item.key}
                className="glass-surface flex flex-col gap-3 rounded-2xl border border-border/60 p-4 transition-colors hover:border-border sm:flex-row sm:items-center sm:justify-between"
              >
                <div className="min-w-0 flex-1 space-y-1.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="truncate text-[14px] font-semibold text-foreground">
                      {item.file_name || item.source || item.key}
                    </span>
                    <Badge variant={expiringSoon ? "warning" : "success"} className="tabular-nums text-[11px]">
                      TTL {formatTTL(item.liveRemainingSec)}
                    </Badge>
                    {item.account_name && (
                      <Badge variant="default" className="text-[11px]">
                        {item.account_name}
                      </Badge>
                    )}
                    {item.driver_type && (
                      <Badge variant="outline" className="text-[11px]">
                        {item.driver_type}
                      </Badge>
                    )}
                  </div>
                  <div className="flex flex-wrap items-center gap-x-4 gap-y-1 font-mono text-[11.5px] text-muted-foreground">
                    {item.pick_code ? (
                      <span>pickcode: {item.pick_code}</span>
                    ) : (
                      <span className="truncate max-w-md">{item.source}</span>
                    )}
                    {item.cdn_host && <span>CDN: {item.cdn_host}</span>}
                    {item.user_agent && <span className="truncate max-w-[220px]">UA: {item.user_agent}</span>}
                    <span>生成: {formatClock(item.created_at)}</span>
                  </div>
                </div>
                <div className="flex shrink-0 items-center justify-end">
                  <Button
                    variant="ghost"
                    size="xs"
                    className="text-muted-foreground hover:text-destructive"
                    onClick={() => handleDeleteOne(item.key)}
                    disabled={deletingKey === item.key}
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                    失效
                  </Button>
                </div>
              </div>
            )
          })}
        </div>
      )}
    </div>
  )
}
