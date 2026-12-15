import { type ReactNode, useCallback, useEffect, useMemo, useState } from "react"
import {
  Activity,
  Check,
  Copy,
  Cpu,
  Database,
  Globe,
  ListFilter,
  Lock,
  Play,
  Plus,
  QrCode,
  Radio,
  RefreshCw,
  Rss,
  Search,
  SlidersHorizontal,
  Square,
  Trash2,
} from "lucide-react"
import { apiFetch } from "@/lib/utils"
import { getErrorMessage } from "@/lib/config"
import { useToast } from "@/lib/toast"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Textarea } from "@/components/ui/textarea"
import { Label } from "@/components/ui/label"
import { Badge } from "@/components/ui/badge"
import { Switch } from "@/components/ui/switch"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import PluginAuthModal from "@/components/PluginAuthModal"
import {
  PTPolicyDrawer,
  PTPolicySummaryStrip,
  PTSiteCatalogModal,
} from "./PTManagementPanel"
import CustomSiteAdapterDialog, { type CustomPTAdapterView } from "./CustomSiteAdapterDialog"
import { usePTManagement } from "./usePTManagement"
import type { PluginAuthFlowSpec, PluginDescriptor, PluginInstance, PTSiteCatalogItem, SourceDiagnoseResponse, SourceFeedDemand } from "./types"

type JoinedTGChannel = {
  id: string
  title: string
  username?: string
  target: string
  private: boolean
  broadcast: boolean
}

type HistoryChannelCursor = {
  channel_key: string
  channel_label: string
  oldest_msg_id: number
  newest_msg_id: number
  scanned_messages: number
  indexed_items: number
  exhausted: boolean
  last_backfill_at: number
  last_error?: string
}

type HistoryIndexStats = {
  db_path?: string
  total_items: number
  total_channels: number
  provider_counts?: Record<string, number>
  oldest_published_at?: number
  newest_published_at?: number
  channels?: HistoryChannelCursor[]
}

type HistoryBackfillProgress = {
  running: boolean
  done: boolean
  canceled: boolean
  started_at?: number
  finished_at?: number
  max_pages_per_channel: number
  total_channels: number
  completed_channels: number
  current_channel?: string
  pages_fetched: number
  messages_scanned: number
  items_parsed: number
  items_indexed: number
  warnings?: string[]
  last_error?: string
}

type RealtimeEventSummary = {
  channel: string
  title: string
  provider: string
  download_url: string
  detail_url?: string
  is_edit?: boolean
  captured_at: number
}

type RealtimeStatusSnapshot = {
  enabled: boolean
  scope: string
  state: string
  tracked_channels: number
  captured_messages: number
  captured_items: number
  buffered_items: number
  reconnects: number
  connected_at?: number
  last_event_at?: number
  last_error?: string
  recent_events?: RealtimeEventSummary[]
}

type HistoryStatusPayload = {
  enabled: boolean
  default_backfill_pages?: number
  configured_channels?: number
  stats?: HistoryIndexStats
  backfill?: HistoryBackfillProgress
  realtime?: RealtimeStatusSnapshot
}

type Props = {
  view?: "general" | "pt"
  tabBar?: ReactNode
  onChanged?: () => void
  onCountsChange?: (counts: { general: number; pt: number }) => void
}

const TOP_LEVEL_FIELDS = new Set(["base_url", "token", "username", "password", "root_path", "stream_mode", "insecure_tls"])

function maskRSSURL(raw: string): string {
  const trimmed = raw.trim()
  if (!trimmed) return ""
  return trimmed.replace(/(passkey=)([^&]+)/i, (_m, prefix: string, val: string) => {
    if (val.length <= 8) return `${prefix}****`
    return `${prefix}${val.slice(0, 4)}****${val.slice(-4)}`
  })
}

function getExtraString(inst: PluginInstance, key: string): string {
  const val = inst.extra?.[key]
  return typeof val === "string" ? val.trim() : ""
}

function animeSiteLabel(site: string): string {
  switch (site.toLowerCase()) {
    case "mikan":
      return "蜜柑计划"
    case "nyaa":
      return "Nyaa"
    case "dmhy":
      return "动漫花园"
    default:
      return site || "动漫 BT"
  }
}

function sourceTypeMeta(type: string) {
  switch (type) {
    case "anime":
      return {
        short: "番",
        label: "动漫 / 公开 BT",
        desc: "内置蜜柑计划、Nyaa、动漫花园，自动免流无 H&R",
        iconClass: "bg-pink-500/12 text-pink-600 dark:text-pink-400",
      }
    case "tg":
      return {
        short: "TG",
        label: "Telegram 频道",
        desc: "公开频道抓取 + MTProto 秒级实时监听与本地历史索引",
        iconClass: "bg-blue-500/12 text-blue-600 dark:text-blue-400",
      }
    case "pansou":
      return {
        short: "盘",
        label: "PanSou 聚合",
        desc: "对接自托管 PanSou，一键聚合多网盘分享资源",
        iconClass: "bg-sky-500/12 text-sky-600 dark:text-sky-400",
      }
    default:
      return {
        short: type.slice(0, 2).toUpperCase(),
        label: type,
        desc: "外置资源源插件",
        iconClass: "bg-indigo-500/12 text-indigo-600 dark:text-indigo-400",
      }
  }
}

export default function SourcePluginsPanel({ view = "general", tabBar, onChanged, onCountsChange }: Props) {
  const { toast } = useToast()
  const [plugins, setPlugins] = useState<PluginDescriptor[]>([])
  const [instances, setInstances] = useState<PluginInstance[]>([])
  const [feedDemands, setFeedDemands] = useState<SourceFeedDemand[]>([])
  const [loading, setLoading] = useState(true)
  const [togglingId, setTogglingId] = useState("")

  // Filters & search
  const [generalFilter, setGeneralFilter] = useState<"all" | "cloud" | "anime">("all")
  const [generalSearch, setGeneralSearch] = useState("")
  const [ptFilter, setPtFilter] = useState<"all" | "rss_ready" | "rss_pending">("all")
  const [ptSearch, setPtSearch] = useState("")

  // Dialogs & drawers
  const [addPickerOpen, setAddPickerOpen] = useState(false)
  const [engineModalOpen, setEngineModalOpen] = useState(false)
  const [ptCatalogOpen, setPtCatalogOpen] = useState(false)
  const [ptPolicyDrawerOpen, setPtPolicyDrawerOpen] = useState(false)
  const [customAdapterOpen, setCustomAdapterOpen] = useState(false)

  // Edit / Create modal state
  const [editOpen, setEditOpen] = useState(false)
  const [selectedPlugin, setSelectedPlugin] = useState<PluginDescriptor | null>(null)
  const [editingId, setEditingId] = useState("")
  const [name, setName] = useState("")
  const [enabled, setEnabled] = useState(true)
  const [minInterval, setMinInterval] = useState("1.5")
  const [jitterRatio, setJitterRatio] = useState("0.2")
  const [fieldValues, setFieldValues] = useState<Record<string, string | number | boolean>>({})
  const [editingHasToken, setEditingHasToken] = useState(false)
  const [editingHasPasskey, setEditingHasPasskey] = useState(false)
  const [editingAutoRSSURL, setEditingAutoRSSURL] = useState("")
  const [discoveringFormRSS, setDiscoveringFormRSS] = useState(false)
  const [discoveringInstanceId, setDiscoveringInstanceId] = useState("")
  const [copiedRSSKey, setCopiedRSSKey] = useState("")
  const [saving, setSaving] = useState(false)

  const [authModalFlow, setAuthModalFlow] = useState<PluginAuthFlowSpec | null>(null)
  const [channelPickerOpen, setChannelPickerOpen] = useState(false)
  const [loadingChannels, setLoadingChannels] = useState(false)
  const [joinedChannels, setJoinedChannels] = useState<JoinedTGChannel[]>([])
  const [pickedTargets, setPickedTargets] = useState<string[]>([])
  const [channelFilter, setChannelFilter] = useState("")
  const [onlyPrivateChannels, setOnlyPrivateChannels] = useState(false)

  const [diagTarget, setDiagTarget] = useState<string>("")
  const [diagResult, setDiagResult] = useState<{ name: string; data: SourceDiagnoseResponse } | null>(null)

  const [historyTarget, setHistoryTarget] = useState<PluginInstance | null>(null)
  const [historyLoading, setHistoryLoading] = useState(false)
  const [historyBusy, setHistoryBusy] = useState(false)
  const [historyData, setHistoryData] = useState<HistoryStatusPayload | null>(null)
  const [backfillPages, setBackfillPages] = useState("20")
  const [backfillReset, setBackfillReset] = useState(false)
  const [ptCatalogRefreshKey, setPtCatalogRefreshKey] = useState(0)

  const ptState = usePTManagement(ptCatalogRefreshKey)

  const loadSources = useCallback(async () => {
    setLoading(true)
    try {
      const [res, demandRes] = await Promise.all([
        apiFetch("/api/plugins?category=source"),
        apiFetch("/api/subscriptions/feed-demand").catch(() => null),
      ])
      const data = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(data.error || `加载资源源插件失败 (HTTP ${res.status})`)
      }
      setPlugins(data.plugins || [])
      setInstances(data.instances || [])
      if (demandRes && demandRes.ok) {
        const demandData = await demandRes.json().catch(() => ({}))
        setFeedDemands(Array.isArray(demandData.sources) ? demandData.sources : [])
      }
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "加载资源源插件失败") })
    } finally {
      setLoading(false)
    }
  }, [toast])

  const feedDemandById = useMemo(() => {
    const map = new Map<string, SourceFeedDemand>()
    for (const d of feedDemands) {
      map.set(d.source_id, d)
    }
    return map
  }, [feedDemands])

  useEffect(() => {
    void loadSources()
  }, [loadSources])

  const generalInstances = useMemo(() => instances.filter(i => i.type !== "pt"), [instances])
  const ptInstances = useMemo(() => instances.filter(i => i.type === "pt"), [instances])

  useEffect(() => {
    onCountsChange?.({ general: generalInstances.length, pt: ptInstances.length })
  }, [generalInstances.length, ptInstances.length, onCountsChange])

  const generalPlugins = useMemo(() => {
    const order = ["anime", "tg", "pansou"]
    return plugins
      .filter(p => p.id !== "pt")
      .sort((a, b) => {
        const ia = order.indexOf(a.id)
        const ib = order.indexOf(b.id)
        return (ia === -1 ? 99 : ia) - (ib === -1 ? 99 : ib)
      })
  }, [plugins])

  const runningEngineCount = useMemo(() => plugins.filter(p => p.running).length, [plugins])

  const catalogById = useMemo(() => {
    const map = new Map<string, PTSiteCatalogItem>()
    for (const s of ptState.sites) {
      map.set(s.id.toLowerCase(), s)
    }
    return map
  }, [ptState.sites])

  const filteredGeneralInstances = useMemo(() => {
    const q = generalSearch.trim().toLowerCase()
    return generalInstances.filter(inst => {
      if (generalFilter === "anime" && inst.type !== "anime") return false
      if (generalFilter === "cloud" && inst.type === "anime") return false
      if (!q) return true
      const hay = [
        inst.name,
        inst.id,
        inst.type,
        inst.base_url || "",
        getExtraString(inst, "site"),
        getExtraString(inst, "subgroups"),
      ]
        .join(" ")
        .toLowerCase()
      return hay.includes(q)
    })
  }, [generalInstances, generalFilter, generalSearch])

  const filteredPTInstances = useMemo(() => {
    const q = ptSearch.trim().toLowerCase()
    return ptInstances.filter(inst => {
      const siteId = getExtraString(inst, "site_id").toLowerCase()
      const cat = catalogById.get(siteId)
      const ptDriver = getExtraString(inst, "driver") || (siteId === "mteam" ? "mteam_api" : "nexusphp")
      const isApi = ptDriver === "mteam_api" || cat?.auth_type === "apikey"
      const customRSS = getExtraString(inst, "rss_url")
      const autoRSS = getExtraString(inst, "auto_rss_url")
      const hasPasskey = Boolean(getExtraString(inst, "passkey"))
      const rssReady = isApi || Boolean(customRSS || autoRSS || hasPasskey)

      if (ptFilter === "rss_ready" && !rssReady) return false
      if (ptFilter === "rss_pending" && rssReady) return false
      if (!q) return true
      const hay = [inst.name, inst.id, siteId, inst.base_url || "", cat?.base_url || "", cat?.name || ""]
        .join(" ")
        .toLowerCase()
      return hay.includes(q)
    })
  }, [ptInstances, ptFilter, ptSearch, catalogById])

  const openCreateModal = (plugin: PluginDescriptor) => {
    setAddPickerOpen(false)
    setSelectedPlugin(plugin)
    setEditingId("")
    setEditingHasToken(false)
    setEditingHasPasskey(false)
    setEditingAutoRSSURL("")
    setName(`${plugin.manifest.display_name}`)
    setEnabled(true)
    setMinInterval(String(plugin.manifest.default_policy?.min_interval_sec ?? 1.5))
    setJitterRatio(String(plugin.manifest.default_policy?.jitter_ratio ?? 0.2))
    const defaults: Record<string, string | number | boolean> = {}
    for (const f of plugin.manifest.config_schema?.fields || []) {
      if (f.default !== undefined) {
        defaults[f.key] = f.default
      } else {
        defaults[f.key] = f.type === "boolean" ? false : ""
      }
    }
    setFieldValues(defaults)
    setEditOpen(true)
  }

  const openEditModal = (inst: PluginInstance) => {
    const plug = plugins.find(p => p.id === inst.type) || null
    setSelectedPlugin(plug)
    setEditingId(inst.id)
    setEditingHasToken(Boolean(inst.token))
    setEditingHasPasskey(Boolean(getExtraString(inst, "passkey")))
    setEditingAutoRSSURL(getExtraString(inst, "auto_rss_url"))
    setName(inst.name)
    setEnabled(inst.enabled)
    setMinInterval(String(inst.host_policy?.min_interval_sec ?? plug?.manifest.default_policy?.min_interval_sec ?? 1.5))
    setJitterRatio(String(inst.host_policy?.jitter_ratio ?? plug?.manifest.default_policy?.jitter_ratio ?? 0.2))
    const vals: Record<string, string | number | boolean> = {}
    for (const f of plug?.manifest.config_schema?.fields || []) {
      if (f.key === "base_url") vals[f.key] = inst.base_url || ""
      else if (f.key === "token" || f.key === "password" || f.key === "passkey") vals[f.key] = ""
      else if (f.key === "username") vals[f.key] = inst.username || ""
      else if (f.key === "root_path") vals[f.key] = inst.root_path || ""
      else if (f.key === "stream_mode") vals[f.key] = inst.stream_mode || ""
      else if (f.key === "insecure_tls") vals[f.key] = Boolean(inst.insecure_tls)
      else {
        const raw = inst.extra?.[f.key]
        vals[f.key] = raw !== undefined ? (raw as string | number | boolean) : (f.default ?? "")
      }
    }
    setFieldValues(vals)
    setEditOpen(true)
  }

  const handleSelectPTSitePreset = (site: PTSiteCatalogItem) => {
    if (site.configured && site.instance_id) {
      const existing = instances.find(inst => inst.id === site.instance_id)
      if (existing) {
        openEditModal(existing)
        return
      }
    }
    const ptPlugin = plugins.find(p => p.id === "pt")
    if (!ptPlugin) {
      toast({
        variant: "error",
        text: "未检测到 hexgate-source-pt 插件，请先运行 make build-sources 构建 PT 源插件",
      })
      return
    }
    setSelectedPlugin(ptPlugin)
    setEditingId("")
    setEditingHasToken(false)
    setEditingHasPasskey(false)
    setEditingAutoRSSURL("")
    setName(site.name || site.id)
    setEnabled(true)
    setMinInterval(String(site.min_interval_sec ?? ptPlugin.manifest.default_policy?.min_interval_sec ?? 3))
    setJitterRatio(String(ptPlugin.manifest.default_policy?.jitter_ratio ?? 0.25))
    const defaults: Record<string, string | number | boolean> = {}
    for (const f of ptPlugin.manifest.config_schema?.fields || []) {
      defaults[f.key] = f.default !== undefined ? f.default : f.type === "boolean" ? false : ""
    }
    defaults.site_id = site.id
    defaults.driver = site.driver || "nexusphp"
    defaults.base_url = site.base_url || ""
    defaults.api_url = site.api_url || ""
    setFieldValues(defaults)
    setEditOpen(true)
  }

  const handleCreateInstanceFromAdapter = (adapter: CustomPTAdapterView) => {
    const ptPlugin = plugins.find(p => p.id === "pt")
    if (!ptPlugin) {
      toast({
        variant: "error",
        text: "未检测到 hexgate-source-pt 插件，请先运行 make build-sources 构建 PT 源插件",
      })
      return
    }
    setCustomAdapterOpen(false)
    setSelectedPlugin(ptPlugin)
    setEditingId("")
    setEditingHasToken(false)
    setEditingHasPasskey(false)
    setEditingAutoRSSURL("")
    setName(adapter.name || adapter.id)
    setEnabled(true)
    setMinInterval(String(ptPlugin.manifest.default_policy?.min_interval_sec ?? 3))
    setJitterRatio(String(ptPlugin.manifest.default_policy?.jitter_ratio ?? 0.25))
    const defaults: Record<string, string | number | boolean> = {}
    for (const f of ptPlugin.manifest.config_schema?.fields || []) {
      defaults[f.key] = f.default !== undefined ? f.default : f.type === "boolean" ? false : ""
    }
    defaults.site_id = adapter.id
    defaults.driver = "custom_script"
    defaults.base_url = adapter.domains?.[0] ? `https://${adapter.domains[0]}` : ""
    setFieldValues(defaults)
    setEditOpen(true)
  }

  const toggleInstanceEnabled = async (inst: PluginInstance, nextEnabled: boolean) => {
    setTogglingId(inst.id)
    try {
      const cleanExtra: Record<string, unknown> = { ...(inst.extra || {}) }
      // Clear masked secret fields so backend preserves original stored values.
      if ("passkey" in cleanExtra) {
        cleanExtra.passkey = ""
      }
      const payload: Record<string, unknown> = {
        id: inst.id,
        name: inst.name,
        category: inst.category || "source",
        type: inst.type,
        enabled: nextEnabled,
        base_url: inst.base_url || "",
        root_path: inst.root_path || "",
        username: inst.username || "",
        stream_mode: inst.stream_mode || "",
        insecure_tls: Boolean(inst.insecure_tls),
        host_policy: inst.host_policy || {},
        extra: cleanExtra,
      }
      const res = await apiFetch(
        `/api/plugins/${encodeURIComponent(inst.type)}/instances/${encodeURIComponent(inst.id)}`,
        {
          method: "PUT",
          body: JSON.stringify(payload),
        },
      )
      const json = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(json.error || "切换启用状态失败")
      }
      setInstances(prev => prev.map(x => (x.id === inst.id ? { ...x, enabled: nextEnabled } : x)))
      setPtCatalogRefreshKey(k => k + 1)
      toast({ variant: "success", text: `${inst.name} 已${nextEnabled ? "启用" : "停用"}` })
      onChanged?.()
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "切换启用状态失败") })
    } finally {
      setTogglingId("")
    }
  }

  const saveInstance = async () => {
    if (!selectedPlugin) return
    if (!name.trim()) {
      toast({ variant: "error", text: "实例名称不能为空" })
      return
    }
    setSaving(true)
    try {
      const extra: Record<string, unknown> = {}
      const payload: Record<string, unknown> = {
        id: editingId || undefined,
        name: name.trim(),
        category: "source",
        type: selectedPlugin.id,
        enabled,
        host_policy: {
          min_interval_sec: Number(minInterval) || 1.5,
          jitter_ratio: Number(jitterRatio) || 0.2,
          max_concurrent: 2,
        },
        extra,
      }
      for (const f of selectedPlugin.manifest.config_schema?.fields || []) {
        const v = fieldValues[f.key]
        if (TOP_LEVEL_FIELDS.has(f.key)) {
          if (f.type === "password" && v === "") continue
          payload[f.key] = v
        } else {
          extra[f.key] = f.type === "number" ? Number(v) || 0 : v
        }
      }
      const endpoint = editingId
        ? `/api/plugins/${encodeURIComponent(selectedPlugin.id)}/instances/${encodeURIComponent(editingId)}`
        : `/api/plugins/${encodeURIComponent(selectedPlugin.id)}/instances`
      const res = await apiFetch(endpoint, {
        method: editingId ? "PUT" : "POST",
        body: JSON.stringify(payload),
      })
      const savedJson = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(savedJson.error || "保存资源源失败")
      }
      const savedAutoRSS =
        selectedPlugin.id === "pt" && typeof savedJson?.instance?.extra?.auto_rss_url === "string"
          ? savedJson.instance.extra.auto_rss_url.trim()
          : ""
      toast({
        variant: "success",
        text: savedAutoRSS ? "资源源实例已保存，并已自动生成 RSS 链接" : "资源源实例已保存",
      })
      setEditOpen(false)
      await loadSources()
      setPtCatalogRefreshKey(k => k + 1)
      onChanged?.()
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "保存失败") })
    } finally {
      setSaving(false)
    }
  }

  const copyRSSLink = async (key: string, url: string) => {
    const trimmed = url.trim()
    if (!trimmed) return
    try {
      await navigator.clipboard.writeText(trimmed)
      setCopiedRSSKey(key)
      toast({ variant: "success", text: "已复制 RSS 链接到剪贴板" })
      window.setTimeout(() => {
        setCopiedRSSKey(prev => (prev === key ? "" : prev))
      }, 2000)
    } catch {
      toast({ variant: "error", text: "复制失败，请手动复制" })
    }
  }

  const discoverInstanceRSS = async (inst: PluginInstance) => {
    setDiscoveringInstanceId(inst.id)
    try {
      const res = await apiFetch(
        `/api/plugins/${encodeURIComponent(inst.type)}/instances/${encodeURIComponent(inst.id)}/actions/discover_rss`,
        {
          method: "POST",
          body: JSON.stringify({ params: { force: true } }),
        },
      )
      const json = await res.json().catch(() => ({}))
      if (!res.ok || json.ok === false) {
        throw new Error(json.error || json.message || `提取 RSS 失败 (HTTP ${res.status})`)
      }
      toast({ variant: "success", text: json.message || "已提取 Passkey 并生成自动 RSS 链接" })
      await loadSources()
      setPtCatalogRefreshKey(k => k + 1)
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "提取 RSS 失败") })
    } finally {
      setDiscoveringInstanceId("")
    }
  }

  const discoverFormRSS = async () => {
    if (!selectedPlugin || selectedPlugin.id !== "pt") return
    const formToken = String(fieldValues.token ?? "").trim()
    const formPasskey = String(fieldValues.passkey ?? "").trim()
    const useSavedInstance = Boolean(editingId) && formToken === "" && formPasskey === ""
    if (!useSavedInstance && formToken === "" && formPasskey === "") {
      toast({ variant: "error", text: "请先填写 Cookie 或 Passkey，再提取自动 RSS" })
      return
    }
    setDiscoveringFormRSS(true)
    try {
      const res = useSavedInstance
        ? await apiFetch(
            `/api/plugins/pt/instances/${encodeURIComponent(editingId)}/actions/discover_rss`,
            {
              method: "POST",
              body: JSON.stringify({ params: { force: true } }),
            },
          )
        : await apiFetch("/api/plugins/pt/actions/discover_rss", {
            method: "POST",
            body: JSON.stringify({
              params: {
                name: name.trim(),
                site_id: String(fieldValues.site_id ?? "").trim(),
                driver: String(fieldValues.driver ?? "nexusphp").trim(),
                base_url: String(fieldValues.base_url ?? "").trim(),
                api_url: String(fieldValues.api_url ?? "").trim(),
                token: formToken,
                passkey: formPasskey,
                rss_url: String(fieldValues.rss_url ?? "").trim(),
                feed_mode: String(fieldValues.feed_mode ?? "auto").trim(),
                auto_confirm_announcement: fieldValues.auto_confirm_announcement !== false,
                user_agent: String(fieldValues.user_agent ?? "").trim(),
                site_config_yaml: String(fieldValues.site_config_yaml ?? ""),
              },
            }),
          })
      const json = await res.json().catch(() => ({}))
      if (!res.ok || json.ok === false) {
        throw new Error(json.error || json.message || `提取 RSS 失败 (HTTP ${res.status})`)
      }
      const data = (json.data || {}) as Record<string, unknown>
      const pk = typeof data.passkey === "string" ? data.passkey.trim() : ""
      const autoURL = typeof data.auto_rss_url === "string" ? data.auto_rss_url.trim() : ""
      if (pk) {
        if (!useSavedInstance) {
          setFieldValues(prev => ({ ...prev, passkey: pk }))
        }
        setEditingHasPasskey(true)
      }
      if (autoURL) {
        setEditingAutoRSSURL(autoURL)
      }
      toast({
        variant: "success",
        text: json.message || (autoURL ? "已自动提取 Passkey 并生成 RSS 链接" : "探测完成"),
      })
      if (useSavedInstance) {
        await loadSources()
        setPtCatalogRefreshKey(k => k + 1)
      }
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "自动提取 RSS 失败") })
    } finally {
      setDiscoveringFormRSS(false)
    }
  }

  const deleteInstance = async (inst: PluginInstance) => {
    if (!window.confirm(`确定删除资源源「${inst.name}」吗？`)) return
    try {
      const res = await apiFetch(`/api/plugins/${encodeURIComponent(inst.type)}/instances/${encodeURIComponent(inst.id)}`, {
        method: "DELETE",
      })
      if (!res.ok) throw new Error("删除失败")
      toast({ variant: "success", text: `已删除源实例 ${inst.name}` })
      await loadSources()
      setPtCatalogRefreshKey(k => k + 1)
      onChanged?.()
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "删除失败") })
    }
  }

  const runDiagnose = async (inst: PluginInstance) => {
    setDiagTarget(inst.id)
    try {
      const res = await apiFetch(`/api/plugins/${encodeURIComponent(inst.type)}/instances/${encodeURIComponent(inst.id)}/diagnose`, {
        method: "POST",
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "体检请求失败")
      setDiagResult({ name: inst.name, data })
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "源站体检失败") })
    } finally {
      setDiagTarget("")
    }
  }

  const existingChannelSet = useMemo(() => {
    const raw = String(fieldValues.channels ?? "")
    const parts = raw
      .split(/[,;\n，]+/)
      .map(s => s.trim().toLowerCase())
      .filter(Boolean)
    return new Set(parts)
  }, [fieldValues.channels])

  const filteredJoinedChannels = useMemo(() => {
    const kw = channelFilter.trim().toLowerCase()
    return joinedChannels.filter(ch => {
      if (onlyPrivateChannels && !ch.private) return false
      if (!kw) return true
      return (
        ch.title.toLowerCase().includes(kw) ||
        (ch.username || "").toLowerCase().includes(kw) ||
        ch.id.toLowerCase().includes(kw) ||
        ch.target.toLowerCase().includes(kw)
      )
    })
  }, [joinedChannels, channelFilter, onlyPrivateChannels])

  const openAuthWizard = (flow: PluginAuthFlowSpec) => {
    if (!selectedPlugin) return
    if (selectedPlugin.id === "tg") {
      const apiId = Number(fieldValues.api_id) || 0
      const apiHash = String(fieldValues.api_hash ?? "").trim()
      if (apiId <= 0 || !apiHash) {
        toast({ variant: "error", text: "请先在下方填写 Telegram API ID 和 API Hash（在 my.telegram.org 申请）" })
        return
      }
    }
    setAuthModalFlow(flow)
  }

  const fetchJoinedChannels = async () => {
    if (!selectedPlugin) return
    const formToken = String(fieldValues.token ?? "").trim()
    const apiId = Number(fieldValues.api_id) || 0
    const apiHash = String(fieldValues.api_hash ?? "").trim()
    const proxyUrl = String(fieldValues.proxy_url ?? "").trim()

    let endpoint: string
    let params: Record<string, unknown>
    if (formToken) {
      if (apiId <= 0 || !apiHash) {
        toast({ variant: "error", text: "请先填写 API ID 和 API Hash" })
        return
      }
      endpoint = `/api/plugins/${encodeURIComponent(selectedPlugin.id)}/actions/list_channels`
      params = { api_id: apiId, api_hash: apiHash, token: formToken, proxy_url: proxyUrl }
    } else if (editingId && editingHasToken) {
      endpoint = `/api/plugins/${encodeURIComponent(selectedPlugin.id)}/instances/${encodeURIComponent(editingId)}/actions/list_channels`
      params = {}
    } else {
      toast({ variant: "error", text: "请先完成 Telegram 扫码登录（或填入 Session）后再读取已加入频道" })
      return
    }

    setLoadingChannels(true)
    try {
      const res = await apiFetch(endpoint, {
        method: "POST",
        body: JSON.stringify({ params }),
      })
      const data = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(data.error || "拉取已加入频道失败")
      }
      const list = (data.data?.channels || []) as JoinedTGChannel[]
      setJoinedChannels(list)
      setPickedTargets([])
      setChannelFilter("")
      setOnlyPrivateChannels(false)
      setChannelPickerOpen(true)
      if (list.length === 0) {
        toast({ variant: "info", text: "当前账号未发现已加入的频道或群组" })
      }
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "读取已加入频道失败") })
    } finally {
      setLoadingChannels(false)
    }
  }

  const appendPickedChannels = () => {
    if (pickedTargets.length === 0) {
      setChannelPickerOpen(false)
      return
    }
    const existing = String(fieldValues.channels ?? "")
      .split(/[,;\n，]+/)
      .map(s => s.trim())
      .filter(Boolean)
    const seen = new Set(existing.map(s => s.toLowerCase()))
    const merged = [...existing]
    let added = 0
    for (const target of pickedTargets) {
      const key = target.trim().toLowerCase()
      if (!key || seen.has(key)) continue
      seen.add(key)
      merged.push(target.trim())
      added++
    }
    setFieldValues(prev => ({ ...prev, channels: merged.join(",") }))
    setChannelPickerOpen(false)
    toast({ variant: "success", text: added > 0 ? `已追加 ${added} 个频道到频道列表` : "所选频道均已在列表中" })
  }

  const pluginSupportsHistory = useCallback(
    (pluginType: string) => {
      const plug = plugins.find(p => p.id === pluginType)
      return Boolean(plug?.manifest.actions?.some(a => a.id === "history_status"))
    },
    [plugins],
  )

  const fetchHistoryStatus = useCallback(
    async (inst: PluginInstance, silent = false) => {
      if (!silent) setHistoryLoading(true)
      try {
        const res = await apiFetch(
          `/api/plugins/${encodeURIComponent(inst.type)}/instances/${encodeURIComponent(inst.id)}/actions/history_status`,
          { method: "POST", body: JSON.stringify({}) },
        )
        const json = await res.json().catch(() => ({}))
        if (!res.ok) {
          throw new Error(json.error || `读取历史索引状态失败 (HTTP ${res.status})`)
        }
        const payload = (json.data || {}) as HistoryStatusPayload
        setHistoryData(payload)
        if (!silent && payload.default_backfill_pages && payload.default_backfill_pages > 0) {
          setBackfillPages(String(payload.default_backfill_pages))
        }
      } catch (err) {
        if (!silent) {
          toast({ variant: "error", text: getErrorMessage(err, "读取历史索引状态失败") })
        }
      } finally {
        if (!silent) setHistoryLoading(false)
      }
    },
    [toast],
  )

  const openHistoryDialog = (inst: PluginInstance) => {
    setHistoryTarget(inst)
    setHistoryData(null)
    setBackfillReset(false)
    void fetchHistoryStatus(inst, false)
  }

  useEffect(() => {
    if (!historyTarget) return
    const isBackfilling = Boolean(historyData?.backfill?.running)
    const isRealtimeActive = Boolean(
      historyData?.realtime?.enabled &&
      historyData.realtime.state !== "stopped" &&
      historyData.realtime.state !== "disabled",
    )
    if (!isBackfilling && !isRealtimeActive) return
    const intervalMs = isBackfilling ? 2000 : 4000
    const timer = window.setInterval(() => {
      void fetchHistoryStatus(historyTarget, true)
    }, intervalMs)
    return () => window.clearInterval(timer)
  }, [historyTarget, historyData?.backfill?.running, historyData?.realtime?.enabled, historyData?.realtime?.state, fetchHistoryStatus])

  const startHistoryBackfill = async () => {
    if (!historyTarget) return
    setHistoryBusy(true)
    try {
      const pages = Math.max(1, Math.min(200, Number(backfillPages) || 20))
      const res = await apiFetch(
        `/api/plugins/${encodeURIComponent(historyTarget.type)}/instances/${encodeURIComponent(historyTarget.id)}/actions/backfill_history`,
        {
          method: "POST",
          body: JSON.stringify({
            max_pages: pages,
            reset: backfillReset,
          }),
        },
      )
      const json = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(json.error || `启动历史回溯失败 (HTTP ${res.status})`)
      }
      toast({ variant: "success", text: json.message || "已启动后台历史回溯" })
      await fetchHistoryStatus(historyTarget, true)
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "启动历史回溯失败") })
    } finally {
      setHistoryBusy(false)
    }
  }

  const stopHistoryBackfill = async () => {
    if (!historyTarget) return
    setHistoryBusy(true)
    try {
      const res = await apiFetch(
        `/api/plugins/${encodeURIComponent(historyTarget.type)}/instances/${encodeURIComponent(historyTarget.id)}/actions/stop_backfill`,
        { method: "POST", body: JSON.stringify({}) },
      )
      const json = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(json.error || `停止回溯失败 (HTTP ${res.status})`)
      }
      toast({ variant: "info", text: json.message || "已发送停止信号" })
      await fetchHistoryStatus(historyTarget, true)
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "停止回溯失败") })
    } finally {
      setHistoryBusy(false)
    }
  }

  const clearHistoryIndex = async () => {
    if (!historyTarget) return
    if (!window.confirm(`确定清空「${historyTarget.name}」的本地历史索引记录与回溯游标吗？`)) return
    setHistoryBusy(true)
    try {
      const res = await apiFetch(
        `/api/plugins/${encodeURIComponent(historyTarget.type)}/instances/${encodeURIComponent(historyTarget.id)}/actions/clear_history`,
        { method: "POST", body: JSON.stringify({ all: false }) },
      )
      const json = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(json.error || `清空历史索引失败 (HTTP ${res.status})`)
      }
      toast({ variant: "success", text: json.message || "已清空本地历史索引" })
      await fetchHistoryStatus(historyTarget, true)
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "清空历史索引失败") })
    } finally {
      setHistoryBusy(false)
    }
  }

  const formatUnixDate = (ts?: number) => {
    if (!ts || ts <= 0) return "-"
    return new Date(ts * 1000).toLocaleDateString()
  }

  const formatUnixTime = (ts?: number) => {
    if (!ts || ts <= 0) return "-"
    return new Date(ts * 1000).toLocaleTimeString()
  }

  const realtimeStateLabel = (state?: string) => {
    switch (state) {
      case "connected":
        return { text: "在线实时监听中", variant: "success" as const }
      case "connecting":
        return { text: "正在连接 MTProto", variant: "warning" as const }
      case "reconnecting":
        return { text: "断线自动重连中", variant: "warning" as const }
      case "stopped":
        return { text: "已停止", variant: "outline" as const }
      default:
        return { text: "未开启", variant: "outline" as const }
    }
  }

  return (
    <div className="space-y-4">
      {/* Unified Top Bar: 3-Tab Switcher on Left, Engine Pill + Single Primary CTA on Right */}
      <div className="flex flex-wrap items-center justify-between gap-2.5">
        <div className="min-w-0">{tabBar}</div>
        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={() => setEngineModalOpen(true)}
            className="inline-flex h-8 items-center gap-1.5 rounded-full border border-border bg-card px-3 text-xs text-muted-foreground transition-colors hover:border-border/80 hover:bg-muted/50 hover:text-foreground cursor-pointer"
            title="查看外置源插件引擎运行状态"
          >
            <span
              className={`h-2 w-2 rounded-full ${
                plugins.length > 0 && runningEngineCount === plugins.length
                  ? "bg-emerald-500"
                  : runningEngineCount > 0
                    ? "bg-amber-500"
                    : "bg-muted-foreground/50"
              }`}
            />
            <span>
              {loading ? "检测引擎..." : `${runningEngineCount}/${plugins.length} 引擎运行中`}
            </span>
          </button>

          {view === "pt" ? (
            <>
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="h-8 text-xs"
                onClick={() => setPtPolicyDrawerOpen(true)}
              >
                <SlidersHorizontal className="mr-1.5 h-3.5 w-3.5" />
                策略与 Cookie 同步
              </Button>
              <Button
                type="button"
                size="sm"
                className="h-8 text-xs"
                onClick={() => setPtCatalogOpen(true)}
              >
                <Plus className="mr-1 h-3.5 w-3.5" />
                接入 PT 站点
              </Button>
            </>
          ) : (
            <Button
              type="button"
              size="sm"
              className="h-8 text-xs"
              onClick={() => setAddPickerOpen(true)}
            >
              <Plus className="mr-1 h-3.5 w-3.5" />
              添加资源源
            </Button>
          )}
        </div>
      </div>

      {/* VIEW 1: 网盘与动漫源 */}
      {view === "general" && (
        <Card className="overflow-hidden">
          <CardHeader className="border-b border-border pb-3">
            <div className="flex flex-wrap items-center justify-between gap-2.5">
              <div>
                <CardTitle className="text-sm font-semibold">已接入资源源</CardTitle>
                <CardDescription className="text-xs">
                  启用的实例自动参与被动轮询、主动搜源与分享失效自动换链
                </CardDescription>
              </div>
              <div className="flex flex-wrap items-center gap-2">
                <div className="flex items-center gap-1">
                  {(
                    [
                      { id: "all", label: "全部" },
                      { id: "cloud", label: "网盘源" },
                      { id: "anime", label: "动漫 BT" },
                    ] as const
                  ).map(opt => (
                    <button
                      key={opt.id}
                      type="button"
                      onClick={() => setGeneralFilter(opt.id)}
                      className={`h-7 rounded-lg border px-2.5 text-xs font-medium transition-colors cursor-pointer ${
                        generalFilter === opt.id
                          ? "border-transparent bg-primary/12 text-primary"
                          : "border-border bg-transparent text-muted-foreground hover:text-foreground"
                      }`}
                    >
                      {opt.label}
                    </button>
                  ))}
                </div>
                <div className="relative">
                  <Search className="pointer-events-none absolute left-2.5 top-2 h-3.5 w-3.5 text-muted-foreground" />
                  <Input
                    className="h-7 w-44 pl-7.5 text-xs"
                    placeholder="搜索名称或站点..."
                    value={generalSearch}
                    onChange={e => setGeneralSearch(e.target.value)}
                  />
                </div>
                <Button
                  type="button"
                  variant="ghost"
                  size="icon-sm"
                  className="h-7 w-7"
                  disabled={loading}
                  onClick={() => void loadSources()}
                  title="刷新"
                >
                  <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
                </Button>
              </div>
            </div>
          </CardHeader>

          <CardContent className="p-0">
            {generalInstances.length === 0 ? (
              <div className="p-5">
                <p className="mb-3 text-center text-xs text-muted-foreground">
                  尚未配置网盘或动漫公开 BT 资源源，选择一个常用源快速开始：
                </p>
                {generalPlugins.length === 0 ? (
                  <p className="py-4 text-center text-xs text-muted-foreground">
                    未发现外置源插件二进制，请先运行 <code className="rounded bg-muted px-1">make build-sources</code>。
                  </p>
                ) : (
                  <div className="grid gap-3 md:grid-cols-3">
                    {generalPlugins.map(plug => {
                      const meta = sourceTypeMeta(plug.id)
                      return (
                        <button
                          key={plug.id}
                          type="button"
                          onClick={() => openCreateModal(plug)}
                          className="flex flex-col items-start rounded-xl border border-border bg-card p-3.5 text-left transition-colors hover:border-primary/50 hover:bg-muted/30 cursor-pointer"
                        >
                          <div className={`flex h-8 w-8 items-center justify-center rounded-lg text-xs font-bold ${meta.iconClass}`}>
                            {meta.short}
                          </div>
                          <div className="mt-2.5 text-xs font-semibold text-foreground">{meta.label}</div>
                          <p className="mt-1 text-[11px] leading-relaxed text-muted-foreground">{meta.desc}</p>
                        </button>
                      )
                    })}
                  </div>
                )}
              </div>
            ) : filteredGeneralInstances.length === 0 ? (
              <p className="py-10 text-center text-xs text-muted-foreground">没有符合筛选条件的资源源</p>
            ) : (
              <div className="divide-y divide-border">
                {filteredGeneralInstances.map(inst => {
                  const meta = sourceTypeMeta(inst.type)
                  const isAnime = inst.type === "anime"
                  const animeSite = isAnime ? getExtraString(inst, "site") || "mikan" : ""
                  const subgroups = isAnime ? getExtraString(inst, "subgroups") : ""
                  const subtitleParts = [
                    inst.base_url || (isAnime ? animeSiteLabel(animeSite) : ""),
                    subgroups ? `字幕组：${subgroups}` : "",
                    `间隔 ${inst.host_policy?.min_interval_sec ?? 1.5}s`,
                  ].filter(Boolean)

                  return (
                    <div
                      key={inst.id}
                      className="flex flex-wrap items-center justify-between gap-3 px-4 py-3 text-xs transition-colors hover:bg-muted/25"
                    >
                      <div className="flex min-w-0 flex-1 items-center gap-3">
                        <div className={`flex h-9 w-9 shrink-0 items-center justify-center rounded-xl text-xs font-bold ${meta.iconClass}`}>
                          {meta.short}
                        </div>
                        <div className="min-w-0 flex-1">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span className="truncate text-[13px] font-semibold text-foreground">{inst.name}</span>
                            {isAnime ? (
                              <Badge variant="blue" className="px-1.5 py-0 text-[10px]">
                                {animeSiteLabel(animeSite)}
                              </Badge>
                            ) : (
                              <Badge variant="outline" className="px-1.5 py-0 text-[10px]">
                                {meta.label}
                              </Badge>
                            )}
                            {!inst.enabled && (
                              <Badge variant="default" className="px-1.5 py-0 text-[10px]">已停用</Badge>
                            )}
                            {inst.enabled && feedDemandById.get(inst.id) && (
                              feedDemandById.get(inst.id)!.should_poll ? (
                                <Badge
                                  variant="success"
                                  className="px-1.5 py-0 text-[10px]"
                                  title={feedDemandById.get(inst.id)!.reason_text}
                                >
                                  巡检中
                                </Badge>
                              ) : (
                                <Badge
                                  variant="default"
                                  className="px-1.5 py-0 text-[10px]"
                                  title={feedDemandById.get(inst.id)!.reason_text}
                                >
                                  自动休眠
                                </Badge>
                              )
                            )}
                          </div>
                          <p className="mt-0.5 truncate text-[11px] text-muted-foreground">
                            {subtitleParts.join(" · ")}
                            {inst.enabled && feedDemandById.get(inst.id) && !feedDemandById.get(inst.id)!.should_poll
                              ? ` · ${feedDemandById.get(inst.id)!.reason_text}`
                              : ""}
                          </p>
                        </div>
                      </div>

                      <div className="flex w-full flex-wrap items-center justify-end gap-1.5 sm:w-auto">
                        {pluginSupportsHistory(inst.type) && (
                          <Button
                            size="sm"
                            variant="ghost"
                            className="h-7 px-2.5 text-xs"
                            onClick={() => openHistoryDialog(inst)}
                          >
                            <Database className="mr-1 h-3.5 w-3.5" />
                            索引与监听
                          </Button>
                        )}
                        <Button
                          size="sm"
                          variant="ghost"
                          className="h-7 px-2.5 text-xs"
                          disabled={diagTarget === inst.id}
                          onClick={() => void runDiagnose(inst)}
                        >
                          <Activity className="mr-1 h-3.5 w-3.5" />
                          {diagTarget === inst.id ? "体检中..." : "体检"}
                        </Button>
                        <Button
                          size="sm"
                          variant="outline"
                          className="h-7 px-2.5 text-xs"
                          onClick={() => openEditModal(inst)}
                        >
                          编辑
                        </Button>
                        <Switch
                          checked={inst.enabled}
                          disabled={togglingId === inst.id}
                          onCheckedChange={checked => void toggleInstanceEnabled(inst, checked)}
                          aria-label={`切换 ${inst.name} 启用状态`}
                        />
                        <Button
                          size="sm"
                          variant="ghost"
                          className="h-7 px-1.5 text-muted-foreground hover:text-rose-500"
                          onClick={() => void deleteInstance(inst)}
                          title="删除实例"
                        >
                          <Trash2 className="h-3.5 w-3.5" />
                        </Button>
                      </div>
                    </div>
                  )
                })}
              </div>
            )}
          </CardContent>
        </Card>
      )}

      {/* VIEW 2: PT 站点 */}
      {view === "pt" && (
        <div className="space-y-3.5">
          <PTPolicySummaryStrip
            syncConfig={ptState.syncConfig}
            syncLoading={ptState.syncLoading}
            lastReport={ptState.lastReport}
            onOpenDrawer={() => setPtPolicyDrawerOpen(true)}
            onOpenCustomAdapters={() => setCustomAdapterOpen(true)}
          />

          <Card className="overflow-hidden">
            <CardHeader className="border-b border-border pb-3">
              <div className="flex flex-wrap items-center justify-between gap-2.5">
                <div>
                  <div className="flex items-center gap-2">
                    <CardTitle className="text-sm font-semibold">我的 PT 站点</CardTitle>
                    <Badge variant="blue" className="text-[10px]">
                      {ptInstances.length}/{ptState.sites.length || ptInstances.length} 已接入
                    </Badge>
                  </div>
                  <CardDescription className="text-xs">
                    所有已接入站点统一在此管理；新站请从右上角「接入 PT 站点」快速点选
                  </CardDescription>
                </div>
                <div className="flex flex-wrap items-center gap-2">
                  <div className="flex items-center gap-1">
                    {(
                      [
                        { id: "all", label: "全部" },
                        { id: "rss_ready", label: "RSS 就绪" },
                        { id: "rss_pending", label: "待提取" },
                      ] as const
                    ).map(opt => (
                      <button
                        key={opt.id}
                        type="button"
                        onClick={() => setPtFilter(opt.id)}
                        className={`h-7 rounded-lg border px-2.5 text-xs font-medium transition-colors cursor-pointer ${
                          ptFilter === opt.id
                            ? "border-transparent bg-primary/12 text-primary"
                            : "border-border bg-transparent text-muted-foreground hover:text-foreground"
                        }`}
                      >
                        {opt.label}
                      </button>
                    ))}
                  </div>
                  <div className="relative">
                    <Search className="pointer-events-none absolute left-2.5 top-2 h-3.5 w-3.5 text-muted-foreground" />
                    <Input
                      className="h-7 w-44 pl-7.5 text-xs"
                      placeholder="筛选已接入 PT 站..."
                      value={ptSearch}
                      onChange={e => setPtSearch(e.target.value)}
                    />
                  </div>
                  <Button
                    type="button"
                    variant="ghost"
                    size="icon-sm"
                    className="h-7 w-7"
                    disabled={loading}
                    onClick={() => {
                      void loadSources()
                      void ptState.loadCatalog()
                    }}
                    title="刷新"
                  >
                    <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
                  </Button>
                </div>
              </div>
            </CardHeader>

            <CardContent className="p-0">
              {ptInstances.length === 0 ? (
                <div className="flex flex-col items-center justify-center px-6 py-12 text-center">
                  <div className="flex h-10 w-10 items-center justify-center rounded-xl bg-indigo-500/12 text-indigo-600 dark:text-indigo-400">
                    <Globe className="h-5 w-5" />
                  </div>
                  <p className="mt-3 text-sm font-medium text-foreground">尚未接入任何 PT 站点</p>
                  <p className="mt-1 max-w-md text-xs text-muted-foreground">
                    内置 {ptState.sites.length || 28} 个主流中文 PT 站点预设（含 NexusPHP 与 M-Team API），点击下方按钮点选即可快速接入，或通过 CookieCloud 批量同步。
                  </p>
                  <div className="mt-4 flex flex-wrap items-center gap-2">
                    <Button size="sm" onClick={() => setPtCatalogOpen(true)}>
                      <Plus className="mr-1 h-3.5 w-3.5" />
                      从内置站点库接入
                    </Button>
                    <Button size="sm" variant="outline" onClick={() => setPtPolicyDrawerOpen(true)}>
                      配置 CookieCloud 同步
                    </Button>
                  </div>
                </div>
              ) : filteredPTInstances.length === 0 ? (
                <p className="py-10 text-center text-xs text-muted-foreground">没有符合筛选条件的 PT 站点</p>
              ) : (
                <div className="divide-y divide-border">
                  {filteredPTInstances.map(inst => {
                    const siteId = getExtraString(inst, "site_id").toLowerCase()
                    const cat = catalogById.get(siteId)
                    const ptDriver = getExtraString(inst, "driver") || (siteId === "mteam" ? "mteam_api" : "nexusphp")
                    const isApiKey = ptDriver === "mteam_api" || cat?.auth_type === "apikey"
                    const customRSS = getExtraString(inst, "rss_url")
                    const autoRSS = getExtraString(inst, "auto_rss_url")
                    const hasPasskey = Boolean(getExtraString(inst, "passkey"))
                    const effectiveRSS = customRSS || autoRSS
                    const canDiscoverRSS = !isApiKey && (Boolean(inst.token) || hasPasskey)
                    const displayURL = inst.base_url || cat?.base_url || siteId || inst.id
                    const abbr = (siteId || inst.name).replace(/[^a-zA-Z0-9]/g, "").slice(0, 2).toUpperCase() || "PT"

                    return (
                      <div
                        key={inst.id}
                        className="flex flex-wrap items-center justify-between gap-3 px-4 py-3 text-xs transition-colors hover:bg-muted/25"
                      >
                        <div className="flex min-w-0 flex-1 items-center gap-3">
                          <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-xl bg-indigo-500/12 text-xs font-bold text-indigo-600 dark:text-indigo-400">
                            {abbr}
                          </div>
                          <div className="min-w-0 flex-1">
                            <div className="flex flex-wrap items-center gap-1.5">
                              <span className="truncate text-[13px] font-semibold text-foreground">{inst.name}</span>
                              <Badge variant={isApiKey ? "warning" : "outline"} className="px-1.5 py-0 text-[10px]">
                                {isApiKey ? "API Key" : "Cookie"}
                              </Badge>
                              {cat?.hr_seed_hours ? (
                                <Badge variant="outline" className="px-1.5 py-0 text-[10px]">
                                  H&amp;R {cat.hr_seed_hours}h
                                </Badge>
                              ) : null}
                              {cat?.source === "custom" && (
                                <Badge variant="blue" className="px-1.5 py-0 text-[10px]">YAML</Badge>
                              )}
                              {!inst.enabled && (
                                <Badge variant="default" className="px-1.5 py-0 text-[10px]">已停用</Badge>
                              )}
                              {inst.enabled && feedDemandById.get(inst.id) && (
                                feedDemandById.get(inst.id)!.should_poll ? (
                                  <Badge
                                    variant="success"
                                    className="px-1.5 py-0 text-[10px]"
                                    title={feedDemandById.get(inst.id)!.reason_text}
                                  >
                                    RSS 巡检中
                                  </Badge>
                                ) : (
                                  <Badge
                                    variant="default"
                                    className="px-1.5 py-0 text-[10px]"
                                    title={feedDemandById.get(inst.id)!.reason_text}
                                  >
                                    自动休眠
                                  </Badge>
                                )
                              )}
                            </div>
                            <p className="mt-0.5 truncate text-[11px] text-muted-foreground" title={
                              inst.enabled && feedDemandById.get(inst.id)
                                ? `${displayURL} · ${feedDemandById.get(inst.id)!.reason_text}`
                                : displayURL
                            }>
                              {displayURL}
                              {inst.enabled && feedDemandById.get(inst.id) && !feedDemandById.get(inst.id)!.should_poll
                                ? ` · ${feedDemandById.get(inst.id)!.reason_text}`
                                : ""}
                            </p>
                          </div>
                        </div>

                        {/* Compact RSS Status Chip */}
                        <div className="flex items-center gap-1.5">
                          {isApiKey ? (
                            <span className="inline-flex h-7 items-center gap-1.5 rounded-lg border border-border bg-muted/30 px-2.5 text-[11px] text-muted-foreground">
                              <span className="h-1.5 w-1.5 rounded-full bg-emerald-500" />
                              API 轮询
                            </span>
                          ) : effectiveRSS ? (
                            <button
                              type="button"
                              onClick={() => void copyRSSLink(inst.id, effectiveRSS)}
                              title={`点击复制：${maskRSSURL(effectiveRSS)}`}
                              className="inline-flex h-7 items-center gap-1.5 rounded-lg border border-border bg-muted/30 px-2.5 text-[11px] text-foreground transition-colors hover:border-primary/40 hover:bg-muted/60 cursor-pointer"
                            >
                              <span className="h-1.5 w-1.5 rounded-full bg-emerald-500" />
                              <span>{customRSS ? "自定义 RSS" : "自动 RSS"}</span>
                              {copiedRSSKey === inst.id ? (
                                <Check className="h-3 w-3 text-emerald-500" />
                              ) : (
                                <Copy className="h-3 w-3 text-muted-foreground" />
                              )}
                            </button>
                          ) : canDiscoverRSS ? (
                            <button
                              type="button"
                              disabled={discoveringInstanceId === inst.id}
                              onClick={() => void discoverInstanceRSS(inst)}
                              className="inline-flex h-7 items-center gap-1.5 rounded-lg border border-amber-500/40 bg-amber-500/10 px-2.5 text-[11px] text-amber-700 dark:text-amber-300 transition-colors hover:bg-amber-500/15 cursor-pointer"
                            >
                              <span className="h-1.5 w-1.5 rounded-full bg-amber-500" />
                              <span>{discoveringInstanceId === inst.id ? "提取中..." : "待提取 RSS · 点击获取"}</span>
                            </button>
                          ) : (
                            <span className="inline-flex h-7 items-center gap-1.5 rounded-lg border border-border bg-muted/20 px-2.5 text-[11px] text-muted-foreground">
                              <span className="h-1.5 w-1.5 rounded-full bg-muted-foreground/40" />
                              未配置 RSS
                            </span>
                          )}
                        </div>

                        <div className="flex w-full flex-wrap items-center justify-end gap-1.5 sm:w-auto">
                          {canDiscoverRSS && effectiveRSS && (
                            <Button
                              size="sm"
                              variant="ghost"
                              className="h-7 px-2 text-xs text-muted-foreground"
                              disabled={discoveringInstanceId === inst.id}
                              onClick={() => void discoverInstanceRSS(inst)}
                              title="重新提取 Passkey & RSS"
                            >
                              <Rss className={`h-3.5 w-3.5 ${discoveringInstanceId === inst.id ? "animate-spin" : ""}`} />
                            </Button>
                          )}
                          <Button
                            size="sm"
                            variant="ghost"
                            className="h-7 px-2.5 text-xs"
                            disabled={diagTarget === inst.id}
                            onClick={() => void runDiagnose(inst)}
                          >
                            <Activity className="mr-1 h-3.5 w-3.5" />
                            {diagTarget === inst.id ? "体检中..." : "体检"}
                          </Button>
                          <Button
                            size="sm"
                            variant="outline"
                            className="h-7 px-2.5 text-xs"
                            onClick={() => openEditModal(inst)}
                          >
                            编辑
                          </Button>
                          <Switch
                            checked={inst.enabled}
                            disabled={togglingId === inst.id}
                            onCheckedChange={checked => void toggleInstanceEnabled(inst, checked)}
                            aria-label={`切换 ${inst.name} 启用状态`}
                          />
                          <Button
                            size="sm"
                            variant="ghost"
                            className="h-7 px-1.5 text-muted-foreground hover:text-rose-500"
                            onClick={() => void deleteInstance(inst)}
                            title="删除站点"
                          >
                            <Trash2 className="h-3.5 w-3.5" />
                          </Button>
                        </div>
                      </div>
                    )
                  })}
                </div>
              )}
            </CardContent>
          </Card>
        </div>
      )}

      {/* Add General Source Picker Modal */}
      <Dialog open={addPickerOpen} onOpenChange={setAddPickerOpen}>
        <DialogContent className="max-w-xl">
          <DialogHeader>
            <DialogTitle>添加资源源</DialogTitle>
            <DialogDescription>选择一种源类型并进入配置，PT 站点请切换到「PT 站点」标签页从内置库快速接入</DialogDescription>
          </DialogHeader>
          {generalPlugins.length === 0 ? (
            <p className="py-6 text-center text-xs text-muted-foreground">
              未发现外置资源源插件（请运行 <code className="rounded bg-muted px-1">make build-sources</code>）。
            </p>
          ) : (
            <div className="grid gap-3 sm:grid-cols-3">
              {generalPlugins.map(plug => {
                const meta = sourceTypeMeta(plug.id)
                return (
                  <button
                    key={plug.id}
                    type="button"
                    onClick={() => openCreateModal(plug)}
                    className="flex flex-col items-start justify-between rounded-xl border border-border bg-card p-3.5 text-left transition-all hover:border-primary hover:bg-primary/5 cursor-pointer"
                  >
                    <div>
                      <div className={`flex h-9 w-9 items-center justify-center rounded-xl text-xs font-bold ${meta.iconClass}`}>
                        {meta.short}
                      </div>
                      <div className="mt-2.5 text-xs font-semibold text-foreground">{meta.label}</div>
                      <p className="mt-1 text-[11px] leading-relaxed text-muted-foreground">{meta.desc}</p>
                    </div>
                    <div className="mt-3 flex items-center gap-1.5">
                      <span className={`h-1.5 w-1.5 rounded-full ${plug.running ? "bg-emerald-500" : "bg-amber-500"}`} />
                      <span className="text-[10px] text-muted-foreground">
                        {plug.running ? `v${plug.manifest.version || "1.0.0"}` : "待启动"}
                      </span>
                    </div>
                  </button>
                )
              })}
            </div>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setAddPickerOpen(false)}>取消</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Engine Status Inspector Dialog */}
      <Dialog open={engineModalOpen} onOpenChange={setEngineModalOpen}>
        <DialogContent className="max-w-lg">
          <DialogHeader>
            <DialogTitle className="flex items-center gap-2">
              <Cpu className="h-4 w-4 text-primary" />
              外置资源源插件引擎状态
            </DialogTitle>
            <DialogDescription>
              独立 Go UDS 进程隔离 · 宿主级漏桶抖动限流（零突发防风控）
            </DialogDescription>
          </DialogHeader>
          {plugins.length === 0 ? (
            <p className="py-6 text-center text-xs text-muted-foreground">
              未发现外置源插件二进制（请运行 <code className="rounded bg-muted px-1">make build-sources</code> 或将 <code className="rounded bg-muted px-1">hexgate-source-*</code> 放入 <code className="rounded bg-muted px-1">plugins/sources/</code>）。
            </p>
          ) : (
            <div className="divide-y divide-border overflow-hidden rounded-xl border border-border">
              {plugins.map(p => {
                const meta = sourceTypeMeta(p.id)
                return (
                  <div key={p.id} className="flex items-center justify-between gap-3 px-3.5 py-2.5 text-xs">
                    <div className="flex min-w-0 items-center gap-2.5">
                      <div className={`flex h-8 w-8 shrink-0 items-center justify-center rounded-lg text-[11px] font-bold ${meta.iconClass}`}>
                        {meta.short}
                      </div>
                      <div className="min-w-0">
                        <div className="truncate font-semibold text-foreground">{p.manifest.display_name || p.id}</div>
                        <div className="truncate text-[11px] text-muted-foreground">
                          hexgate-source-{p.id} · v{p.manifest.version || "0.1.0"}
                        </div>
                        {p.error && <div className="mt-0.5 text-[11px] text-rose-500">{p.error}</div>}
                      </div>
                    </div>
                    <Badge variant={p.running ? "success" : "warning"} className="shrink-0">
                      {p.running ? "运行中" : "待启动"}
                    </Badge>
                  </div>
                )
              })}
            </div>
          )}
          <DialogFooter>
            <Button variant="outline" size="sm" onClick={() => void loadSources()} disabled={loading}>
              <RefreshCw className={`mr-1.5 h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
              重新检测
            </Button>
            <Button size="sm" onClick={() => setEngineModalOpen(false)}>完成</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* PT Built-in Catalog Modal & Slide-over Policy Drawer */}
      <PTSiteCatalogModal
        open={ptCatalogOpen}
        onOpenChange={setPtCatalogOpen}
        sites={ptState.sites}
        siteConfigDir={ptState.siteConfigDir}
        loading={ptState.catalogLoading}
        onRefresh={() => void ptState.loadCatalog()}
        onSelectSitePreset={handleSelectPTSitePreset}
      />

      <PTPolicyDrawer
        open={ptPolicyDrawerOpen}
        onClose={() => setPtPolicyDrawerOpen(false)}
        ptState={ptState}
        onSynced={() => {
          void loadSources()
          onChanged?.()
        }}
      />

      <CustomSiteAdapterDialog
        open={customAdapterOpen}
        onOpenChange={setCustomAdapterOpen}
        onCreateInstanceFromAdapter={handleCreateInstanceFromAdapter}
      />

      {/* Create / Edit Source Instance Dialog */}
      <Dialog open={editOpen} onOpenChange={setEditOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{editingId ? "编辑资源源实例" : `新增 ${selectedPlugin?.manifest.display_name || "资源源"} 实例`}</DialogTitle>
            <DialogDescription>根据插件 Manifest 动态生成配置表单，所有凭据仅保存在本机配置中</DialogDescription>
          </DialogHeader>
          <div className="max-h-[60vh] space-y-3 overflow-y-auto pr-1 text-xs">
            <div className="grid gap-3 sm:grid-cols-2">
              <div className="space-y-1">
                <Label className="text-xs">实例名称</Label>
                <Input value={name} onChange={e => setName(e.target.value)} />
              </div>
              <div className="flex items-end pb-1.5">
                <label className="flex items-center gap-2">
                  <Switch checked={enabled} onCheckedChange={setEnabled} />
                  <span>启用该资源源</span>
                </label>
              </div>
            </div>

            {((selectedPlugin?.manifest.auth_flows && selectedPlugin.manifest.auth_flows.length > 0) ||
              selectedPlugin?.manifest.actions?.some(a => a.id === "list_channels")) && (
              <div className="space-y-2 rounded-md border border-border/80 bg-muted/35 p-3">
                <div className="flex items-center justify-between gap-2">
                  <span className="font-medium text-foreground">登录态与私密频道工具</span>
                  {(String(fieldValues.token ?? "").trim() !== "" || editingHasToken) && (
                    <Badge variant="success">已就绪登录会话</Badge>
                  )}
                </div>
                <p className="text-[11px] text-muted-foreground">
                  仅抓取公开频道无需登录；如需抓取私密邀请链接或关闭网页预览的频道，先填下方 API ID / API Hash（及代理）后扫码登录即可。
                </p>
                <div className="flex flex-wrap items-center gap-2">
                  {(selectedPlugin?.manifest.auth_flows || []).map(flow => (
                    <Button
                      key={flow.id}
                      type="button"
                      size="sm"
                      variant="outline"
                      className="h-7 px-2.5 text-xs"
                      onClick={() => openAuthWizard(flow)}
                    >
                      <QrCode className="mr-1.5 h-3.5 w-3.5" />
                      {flow.title}
                    </Button>
                  ))}
                  {selectedPlugin?.manifest.actions?.some(a => a.id === "list_channels") && (
                    <Button
                      type="button"
                      size="sm"
                      variant="outline"
                      className="h-7 px-2.5 text-xs"
                      disabled={loadingChannels}
                      onClick={() => void fetchJoinedChannels()}
                    >
                      <ListFilter className="mr-1.5 h-3.5 w-3.5" />
                      {loadingChannels ? "读取中..." : "读取已加入频道"}
                    </Button>
                  )}
                </div>
              </div>
            )}

            {selectedPlugin?.id === "pt" && String(fieldValues.driver ?? "nexusphp") !== "mteam_api" && (
              <div className="space-y-2 rounded-md border border-border/80 bg-muted/35 p-3">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <span className="flex items-center gap-1.5 font-medium text-foreground">
                    <Rss className="h-3.5 w-3.5 text-emerald-500" />
                    自动 Passkey 与 RSS 链接
                  </span>
                  {String(fieldValues.rss_url ?? "").trim() !== "" ? (
                    <Badge variant="success">使用自定义 RSS</Badge>
                  ) : editingAutoRSSURL ? (
                    <Badge variant="success">已自动生成 RSS</Badge>
                  ) : editingHasPasskey || String(fieldValues.passkey ?? "").trim() !== "" ? (
                    <Badge variant="success">已配置 Passkey</Badge>
                  ) : (
                    <Badge variant="outline">保存或点击提取后自动生成</Badge>
                  )}
                </div>
                <p className="text-[11px] text-muted-foreground">
                  填好 Cookie 后保存实例会自动从站点提取 Passkey 并生成标准 RSS 链接；也可以立即点击下方按钮预览提取结果。如需站点筛选 RSS，可在下方「自定义 RSS 订阅链接」覆盖。
                </p>
                {editingAutoRSSURL && (
                  <div className="flex items-center justify-between gap-2 rounded border border-border/70 bg-background/80 px-2 py-1.5 text-[11px]">
                    <span className="truncate font-mono text-foreground" title={maskRSSURL(editingAutoRSSURL)}>
                      {maskRSSURL(editingAutoRSSURL)}
                    </span>
                    <Button
                      type="button"
                      size="sm"
                      variant="ghost"
                      className="h-6 shrink-0 px-2 text-[11px]"
                      onClick={() => void copyRSSLink("modal-auto-rss", editingAutoRSSURL)}
                    >
                      {copiedRSSKey === "modal-auto-rss" ? (
                        <>
                          <Check className="mr-1 h-3 w-3 text-emerald-500" />
                          已复制
                        </>
                      ) : (
                        <>
                          <Copy className="mr-1 h-3 w-3" />
                          复制
                        </>
                      )}
                    </Button>
                  </div>
                )}
                <div className="flex flex-wrap items-center gap-2">
                  <Button
                    type="button"
                    size="sm"
                    variant="outline"
                    className="h-7 px-2.5 text-xs"
                    disabled={discoveringFormRSS}
                    onClick={() => void discoverFormRSS()}
                  >
                    <Rss className="mr-1.5 h-3.5 w-3.5" />
                    {discoveringFormRSS ? "提取中..." : "从 Cookie 自动提取 Passkey & RSS"}
                  </Button>
                </div>
              </div>
            )}

            {(selectedPlugin?.manifest.config_schema?.fields || []).map(f => (
              <div key={f.key} className="space-y-1">
                <div className="flex items-center justify-between gap-2">
                  <Label className="text-xs">
                    {f.label}
                    {f.required ? <span className="ml-1 text-rose-500">*</span> : null}
                  </Label>
                  {f.key === "token" && editingHasToken && String(fieldValues.token ?? "") === "" && (
                    <span className="text-[11px] text-emerald-600 dark:text-emerald-400">已保存会话（留空不变）</span>
                  )}
                  {f.key === "passkey" && editingHasPasskey && String(fieldValues.passkey ?? "") === "" && (
                    <span className="text-[11px] text-emerald-600 dark:text-emerald-400">已保存 Passkey（留空不变）</span>
                  )}
                </div>
                {f.type === "select" ? (
                  <select
                    className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                    value={String(fieldValues[f.key] ?? f.default ?? "")}
                    onChange={e => setFieldValues(prev => ({ ...prev, [f.key]: e.target.value }))}
                  >
                    {(f.options || []).map(opt => (
                      <option key={opt} value={opt}>{opt}</option>
                    ))}
                  </select>
                ) : f.type === "boolean" ? (
                  <div className="pt-1">
                    <Switch
                      checked={Boolean(fieldValues[f.key])}
                      onCheckedChange={checked => setFieldValues(prev => ({ ...prev, [f.key]: checked }))}
                    />
                  </div>
                ) : f.type === "textarea" ? (
                  <Textarea
                    rows={3}
                    className="min-h-[72px] font-mono text-xs"
                    placeholder={f.placeholder}
                    value={String(fieldValues[f.key] ?? "")}
                    onChange={e => setFieldValues(prev => ({ ...prev, [f.key]: e.target.value }))}
                  />
                ) : (
                  <Input
                    type={f.type === "password" ? "password" : f.type === "number" ? "number" : "text"}
                    placeholder={f.placeholder}
                    value={String(fieldValues[f.key] ?? "")}
                    onChange={e => setFieldValues(prev => ({ ...prev, [f.key]: e.target.value }))}
                  />
                )}
                {f.presets && f.presets.length > 0 && (
                  <div className="flex flex-wrap items-center gap-1.5 pt-1">
                    <span className="text-[11px] text-muted-foreground">推荐预设：</span>
                    {f.presets.map(preset => {
                      const active = String(fieldValues[f.key] ?? "").trim() === preset.value.trim()
                      return (
                        <Button
                          key={preset.label}
                          type="button"
                          size="sm"
                          variant={active ? "default" : "outline"}
                          className="h-6 px-2 text-[11px]"
                          title={preset.description || preset.value}
                          onClick={() => setFieldValues(prev => ({ ...prev, [f.key]: preset.value }))}
                        >
                          {preset.label}
                        </Button>
                      )
                    })}
                  </div>
                )}
                {f.help && <p className="text-[11px] text-muted-foreground">{f.help}</p>}
              </div>
            ))}

            <div className="grid gap-3 rounded-md border border-border/70 bg-muted/30 p-3 sm:grid-cols-2">
              <div className="space-y-1">
                <Label className="text-xs">最小请求间隔（秒，零突发漏桶）</Label>
                <Input type="number" step="0.5" min="0" value={minInterval} onChange={e => setMinInterval(e.target.value)} />
              </div>
              <div className="space-y-1">
                <Label className="text-xs">向上随机抖动比例（0–1）</Label>
                <Input type="number" step="0.05" min="0" max="1" value={jitterRatio} onChange={e => setJitterRatio(e.target.value)} />
              </div>
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setEditOpen(false)}>取消</Button>
            <Button onClick={() => void saveInstance()} disabled={saving}>
              {saving ? "保存中..." : "保存实例"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Diagnose Result Dialog */}
      <Dialog open={Boolean(diagResult)} onOpenChange={open => !open && setDiagResult(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>源站体检报告：{diagResult?.name}</DialogTitle>
            <DialogDescription>单次非破坏性探活（不触碰下载器或网盘写操作）</DialogDescription>
          </DialogHeader>
          {diagResult && (
            <div className="space-y-3 text-xs">
              <div className="flex items-center gap-2">
                <Badge variant={diagResult.data.ok ? "success" : "destructive"}>
                  {diagResult.data.ok ? "连通正常" : "异常"}
                </Badge>
                <span className="text-muted-foreground">耗时 {diagResult.data.latency_ms} ms</span>
                {diagResult.data.sample_count !== undefined && (
                  <span className="text-muted-foreground">· 样本 {diagResult.data.sample_count} 条</span>
                )}
              </div>
              {diagResult.data.message && <p className="text-foreground">{diagResult.data.message}</p>}
              {diagResult.data.checks && diagResult.data.checks.length > 0 && (
                <div className="space-y-1.5">
                  {diagResult.data.checks.map((chk, idx) => (
                    <div key={idx} className="flex items-center justify-between rounded border border-border/70 px-2.5 py-1.5">
                      <span className="font-medium">{chk.name}</span>
                      <span className={chk.ok ? "text-emerald-600 dark:text-emerald-400" : "text-rose-500"}>
                        {chk.message || (chk.ok ? "OK" : "FAIL")}
                      </span>
                    </div>
                  ))}
                </div>
              )}
            </div>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setDiagResult(null)}>关闭</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Interactive Auth Flow Modal (e.g. Telegram QR Login + 2FA) */}
      <PluginAuthModal
        open={Boolean(authModalFlow && selectedPlugin)}
        pluginId={selectedPlugin?.id || ""}
        flow={authModalFlow}
        startParams={{
          api_id: Number(fieldValues.api_id) || 0,
          api_hash: String(fieldValues.api_hash ?? "").trim(),
          proxy_url: String(fieldValues.proxy_url ?? "").trim(),
        }}
        onClose={() => setAuthModalFlow(null)}
        onCompleted={result => {
          const token = String(result.token || "")
          const account = String(result.account || "")
          if (token) {
            setFieldValues(prev => ({ ...prev, token }))
          }
          toast({
            variant: "success",
            text: account
              ? `Telegram 登录成功（${account}），会话已自动填入，记得保存实例`
              : "登录成功，会话已自动填入，记得保存实例",
          })
        }}
      />

      {/* Joined Channels Picker Dialog */}
      <Dialog open={channelPickerOpen} onOpenChange={setChannelPickerOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>从已加入的 Telegram 频道/群组勾选</DialogTitle>
            <DialogDescription>
              支持直接勾选私密频道（自动填入 -100... 数字 ID）与公开频道（填入用户名），点击确认后将去重追加到频道列表
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-3 text-xs">
            <div className="flex flex-wrap items-center gap-2">
              <Input
                className="h-8 flex-1 text-xs"
                placeholder="按频道名 / 用户名 / ID 过滤..."
                value={channelFilter}
                onChange={e => setChannelFilter(e.target.value)}
              />
              <label className="flex items-center gap-1.5 text-[11px] text-muted-foreground">
                <Switch checked={onlyPrivateChannels} onCheckedChange={setOnlyPrivateChannels} />
                <span>仅私密频道</span>
              </label>
            </div>
            <div className="max-h-[45vh] space-y-1.5 overflow-y-auto pr-1">
              {filteredJoinedChannels.length === 0 ? (
                <p className="py-6 text-center text-muted-foreground">没有匹配的频道或群组</p>
              ) : (
                filteredJoinedChannels.map(ch => {
                  const alreadyAdded = existingChannelSet.has(ch.target.toLowerCase())
                  const checked = pickedTargets.includes(ch.target)
                  return (
                    <label
                      key={ch.id}
                      className="flex cursor-pointer items-center justify-between gap-2 rounded-md border border-border/70 px-2.5 py-2 hover:bg-muted/40"
                    >
                      <div className="flex min-w-0 items-center gap-2">
                        <input
                          type="checkbox"
                          className="h-3.5 w-3.5 accent-primary"
                          checked={checked}
                          onChange={e => {
                            if (e.target.checked) {
                              setPickedTargets(prev => (prev.includes(ch.target) ? prev : [...prev, ch.target]))
                            } else {
                              setPickedTargets(prev => prev.filter(t => t !== ch.target))
                            }
                          }}
                        />
                        <div className="min-w-0">
                          <div className="flex items-center gap-1.5">
                            <span className="truncate font-medium text-foreground">{ch.title || ch.target}</span>
                            {ch.private ? (
                              <Badge variant="warning" className="gap-0.5 px-1.5 py-0 text-[10px]">
                                <Lock className="h-2.5 w-2.5" />
                                私密
                              </Badge>
                            ) : (
                              <Badge variant="outline" className="px-1.5 py-0 text-[10px]">公开</Badge>
                            )}
                            {alreadyAdded && (
                              <Badge variant="success" className="px-1.5 py-0 text-[10px]">已在列表</Badge>
                            )}
                          </div>
                          <p className="truncate font-mono text-[11px] text-muted-foreground">
                            {ch.username ? `@${ch.username} · ` : ""}{ch.id}
                          </p>
                        </div>
                      </div>
                    </label>
                  )
                })
              )}
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setChannelPickerOpen(false)}>取消</Button>
            <Button onClick={appendPickedChannels} disabled={pickedTargets.length === 0}>
              追加所选 ({pickedTargets.length})
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Local History Index & Backfill Manager Dialog */}
      <Dialog open={Boolean(historyTarget)} onOpenChange={open => !open && setHistoryTarget(null)}>
        <DialogContent className="max-w-xl">
          <DialogHeader>
            <DialogTitle className="flex items-center gap-2">
              <Database className="h-4 w-4 text-primary" />
              实时监听与历史索引库：{historyTarget?.name}
            </DialogTitle>
            <DialogDescription>
              查看 MTProto 秒级实时消息监听状态，并将所配 Telegram 频道历史消息回溯到本机 SQLite 供订阅旧片毫秒级命中
            </DialogDescription>
          </DialogHeader>

          {historyLoading && !historyData ? (
            <p className="py-8 text-center text-xs text-muted-foreground">正在读取实时监听与历史索引状态...</p>
          ) : (
            <div className="max-h-[65vh] space-y-3 overflow-y-auto pr-1 text-xs">
              {historyData?.realtime && (
                <div className="space-y-2 rounded-md border border-border/80 bg-muted/25 p-3">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <span className="flex items-center gap-1.5 font-medium text-foreground">
                      <Radio className="h-3.5 w-3.5 text-emerald-500" />
                      MTProto 秒级实时监听
                    </span>
                    <Badge variant={realtimeStateLabel(historyData.realtime.state).variant}>
                      {realtimeStateLabel(historyData.realtime.state).text}
                    </Badge>
                  </div>

                  {!historyData.realtime.enabled ? (
                    <p className="text-[11px] text-muted-foreground">
                      未开启实时监听。如需频道发消息秒级入库，请编辑该实例完成 Telegram 扫码登录并打开「已登录时开启 MTProto 秒级实时监听」。
                    </p>
                  ) : (
                    <>
                      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[11px] text-muted-foreground">
                        <span>范围：{historyData.realtime.scope === "all_joined" ? "账号全部已加入频道" : "仅当前配置频道"}</span>
                        <span>· 追踪频道：{historyData.realtime.tracked_channels}</span>
                        <span>· 已秒级捕获：{historyData.realtime.captured_items} 条资源</span>
                        <span>· 实时队列：{historyData.realtime.buffered_items} 条</span>
                        {historyData.realtime.reconnects > 0 && (
                          <span>· 重连：{historyData.realtime.reconnects} 次</span>
                        )}
                      </div>
                      {historyData.realtime.last_error && (
                        <p className="text-[11px] text-rose-500">最近连接提示：{historyData.realtime.last_error}</p>
                      )}
                      {historyData.realtime.recent_events && historyData.realtime.recent_events.length > 0 && (
                        <div className="space-y-1 pt-1">
                          <div className="text-[11px] font-medium text-muted-foreground">最近实时捕获</div>
                          <div className="max-h-32 space-y-1 overflow-y-auto pr-1">
                            {historyData.realtime.recent_events.map((ev, idx) => (
                              <div
                                key={`${ev.download_url}-${idx}`}
                                className="flex flex-col gap-1 rounded border border-border/60 bg-background/80 px-2 py-1.5 text-[11px] sm:flex-row sm:items-center sm:justify-between sm:gap-2"
                              >
                                <div className="flex min-w-0 items-center gap-1.5">
                                  <Badge variant="outline" className="shrink-0 px-1 py-0 text-[10px]">{ev.provider}</Badge>
                                  <span className="truncate text-foreground" title={ev.title}>{ev.title}</span>
                                  {ev.is_edit && (
                                    <Badge variant="warning" className="shrink-0 px-1 py-0 text-[10px]">编辑补链</Badge>
                                  )}
                                </div>
                                <span className="shrink-0 text-[10px] text-muted-foreground">
                                  @{ev.channel} · {formatUnixTime(ev.captured_at)}
                                </span>
                              </div>
                            ))}
                          </div>
                        </div>
                      )}
                    </>
                  )}
                </div>
              )}

              {!historyData?.enabled ? (
                <div className="rounded-md border border-amber-500/40 bg-amber-500/10 p-3 text-xs text-amber-700 dark:text-amber-300">
                  当前实例未启用本地历史索引库。请点击实例的「编辑」，打开「启用本地历史索引库」开关并保存。
                </div>
              ) : (
                <>
                  <div className="grid grid-cols-2 gap-2 sm:grid-cols-3">
                    <div className="rounded-md border border-border/70 bg-muted/30 p-2.5">
                      <div className="text-[11px] text-muted-foreground">已索引网盘资源</div>
                      <div className="mt-0.5 text-base font-semibold text-foreground">
                        {historyData.stats?.total_items ?? 0}
                      </div>
                    </div>
                    <div className="rounded-md border border-border/70 bg-muted/30 p-2.5">
                      <div className="text-[11px] text-muted-foreground">覆盖频道数</div>
                      <div className="mt-0.5 text-base font-semibold text-foreground">
                        {historyData.stats?.total_channels ?? 0}
                      </div>
                    </div>
                    <div className="col-span-2 rounded-md border border-border/70 bg-muted/30 p-2.5 sm:col-span-1">
                      <div className="text-[11px] text-muted-foreground">消息时间跨度</div>
                      <div className="mt-0.5 text-[11px] font-medium text-foreground">
                        {formatUnixDate(historyData.stats?.oldest_published_at)} ~ {formatUnixDate(historyData.stats?.newest_published_at)}
                      </div>
                    </div>
                  </div>

                  {historyData.stats?.provider_counts && Object.keys(historyData.stats.provider_counts).length > 0 && (
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="text-[11px] text-muted-foreground">网盘分布：</span>
                      {Object.entries(historyData.stats.provider_counts).map(([prov, cnt]) => (
                        <Badge key={prov} variant="outline" className="text-[11px]">
                          {prov}: {cnt}
                        </Badge>
                      ))}
                    </div>
                  )}

                  <div className="space-y-2.5 rounded-md border border-border/80 bg-muted/25 p-3">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <span className="font-medium text-foreground">历史回溯建库</span>
                      {historyData.backfill?.running ? (
                        <Badge variant="warning">回溯进行中</Badge>
                      ) : historyData.backfill?.done ? (
                        <Badge variant="success">
                          {historyData.backfill.canceled ? "已手动停止" : "上次已完成"}
                        </Badge>
                      ) : (
                        <Badge variant="outline">空闲</Badge>
                      )}
                    </div>

                    <div className="flex flex-wrap items-center gap-2">
                      <Label className="text-[11px] text-muted-foreground">每频道翻页数</Label>
                      <Input
                        type="number"
                        min="1"
                        max="200"
                        className="h-7 w-20 text-xs"
                        disabled={Boolean(historyData.backfill?.running)}
                        value={backfillPages}
                        onChange={e => setBackfillPages(e.target.value)}
                      />
                      {[20, 50, 100].map(preset => (
                        <Button
                          key={preset}
                          type="button"
                          size="sm"
                          variant={Number(backfillPages) === preset ? "default" : "outline"}
                          className="h-6 px-2 text-[11px]"
                          disabled={Boolean(historyData.backfill?.running)}
                          onClick={() => setBackfillPages(String(preset))}
                        >
                          {preset} 页
                        </Button>
                      ))}
                      <label className="ml-auto flex items-center gap-1.5 text-[11px] text-muted-foreground">
                        <Switch
                          checked={backfillReset}
                          disabled={Boolean(historyData.backfill?.running)}
                          onCheckedChange={setBackfillReset}
                        />
                        <span>从头重扫</span>
                      </label>
                    </div>

                    {historyData.backfill && (historyData.backfill.running || historyData.backfill.done) && (
                      <div className="space-y-1 rounded border border-border/60 bg-background/80 p-2 text-[11px]">
                        <div className="flex flex-wrap items-center justify-between gap-1 text-foreground">
                          <span>
                            频道进度：{historyData.backfill.completed_channels} / {historyData.backfill.total_channels}
                            {historyData.backfill.current_channel ? `（正在回溯 ${historyData.backfill.current_channel}）` : ""}
                          </span>
                          <span className="text-muted-foreground">
                            翻页 {historyData.backfill.pages_fetched} · 扫消息 {historyData.backfill.messages_scanned} · 新增 {historyData.backfill.items_indexed} 条
                          </span>
                        </div>
                        {historyData.backfill.total_channels > 0 && (
                          <div className="h-1.5 w-full overflow-hidden rounded-full bg-muted">
                            <div
                              className="h-full bg-primary transition-all"
                              style={{
                                width: `${Math.min(
                                  100,
                                  Math.round(
                                    (historyData.backfill.completed_channels / Math.max(1, historyData.backfill.total_channels)) * 100,
                                  ),
                                )}%`,
                              }}
                            />
                          </div>
                        )}
                        {historyData.backfill.last_error && (
                          <p className="text-rose-500">最近提示：{historyData.backfill.last_error}</p>
                        )}
                      </div>
                    )}

                    <div className="flex flex-wrap items-center gap-2 pt-0.5">
                      {historyData.backfill?.running ? (
                        <Button
                          type="button"
                          size="sm"
                          variant="destructive"
                          className="h-7 px-2.5 text-xs"
                          disabled={historyBusy}
                          onClick={() => void stopHistoryBackfill()}
                        >
                          <Square className="mr-1 h-3 w-3" />
                          停止回溯
                        </Button>
                      ) : (
                        <Button
                          type="button"
                          size="sm"
                          className="h-7 px-2.5 text-xs"
                          disabled={historyBusy}
                          onClick={() => void startHistoryBackfill()}
                        >
                          <Play className="mr-1 h-3 w-3" />
                          {backfillReset ? "从头回溯历史" : "开始 / 继续回溯"}
                        </Button>
                      )}
                      <Button
                        type="button"
                        size="sm"
                        variant="outline"
                        className="h-7 px-2.5 text-xs"
                        disabled={historyLoading}
                        onClick={() => historyTarget && void fetchHistoryStatus(historyTarget, false)}
                      >
                        <RefreshCw className={`mr-1 h-3 w-3 ${historyLoading ? "animate-spin" : ""}`} />
                        刷新状态
                      </Button>
                      <Button
                        type="button"
                        size="sm"
                        variant="ghost"
                        className="ml-auto h-7 px-2 text-xs text-rose-500"
                        disabled={historyBusy || Boolean(historyData.backfill?.running)}
                        onClick={() => void clearHistoryIndex()}
                      >
                        <Trash2 className="mr-1 h-3 w-3" />
                        清空索引
                      </Button>
                    </div>
                  </div>

                  {historyData.stats?.channels && historyData.stats.channels.length > 0 && (
                    <div className="space-y-1">
                      <div className="text-[11px] font-medium text-muted-foreground">各频道索引明细</div>
                      <div className="max-h-44 space-y-1 overflow-y-auto pr-1">
                        {historyData.stats.channels.map(ch => (
                          <div
                            key={ch.channel_key}
                            className="flex items-center justify-between gap-2 rounded border border-border/60 px-2.5 py-1.5 text-[11px]"
                          >
                            <div className="min-w-0">
                              <div className="flex items-center gap-1.5">
                                <span className="truncate font-medium text-foreground">{ch.channel_label}</span>
                                {ch.exhausted && <Badge variant="success" className="px-1.5 py-0 text-[10px]">已到底</Badge>}
                              </div>
                              {ch.last_error && <p className="truncate text-rose-500">{ch.last_error}</p>}
                            </div>
                            <div className="shrink-0 text-right text-muted-foreground">
                              <div>{ch.indexed_items} 条资源</div>
                              <div className="text-[10px]">已扫 {ch.scanned_messages} 消息</div>
                            </div>
                          </div>
                        ))}
                      </div>
                    </div>
                  )}
                </>
              )}
            </div>
          )}

          <DialogFooter>
            <Button variant="outline" onClick={() => setHistoryTarget(null)}>关闭</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
