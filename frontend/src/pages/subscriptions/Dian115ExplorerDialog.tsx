import { useCallback, useEffect, useMemo, useState } from "react"
import {
  AlertTriangle,
  ArrowLeft,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  ChevronUp,
  Copy,
  Download,
  ExternalLink,
  Film,
  Layers,
  ListVideo,
  Loader2,
  Lock,
  Package,
  PlusCircle,
  RefreshCw,
  Search,
  Sparkles,
  Tv,
  Unlock,
} from "lucide-react"
import { apiFetch, cn, copyText } from "@/lib/utils"
import { getErrorMessage } from "@/lib/config"
import { useToast } from "@/lib/toast"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Switch } from "@/components/ui/switch"
import { PREF_STORAGE_KEY } from "./mediaResourceSearchUtils"
import type { PluginInstance, SourceSearchMeta, SubscriptionSummary } from "./types"

type AccountEntitlements = {
  membership?: string
  membership_label?: string
  level?: number
  level_name?: string
  date?: string
  resets_at?: string
  unlock_daily_limit: number
  unlock_daily_used: number
  unlock_daily_remaining: number
  big_package_daily_limit: number
  big_package_daily_used: number
  big_package_daily_remaining: number
  api_daily_limit?: number
  api_daily_remaining?: number
}

type EntitlementsAccountItem = {
  account_key: string
  account_label: string
  email?: string
  is_primary?: boolean
  ok: boolean
  error?: string
  points?: number
  vip?: boolean
  nickname?: string
  auth_mode?: string
  in_risk_cooldown?: boolean
  today_unlocks?: number
  entitlements?: AccountEntitlements
  entitlements_error?: string
}

type EntitlementsSummary = {
  account_count: number
  available_account_count: number
  total_points: number
  total_unlock_remaining: number
  total_unlock_limit: number
  total_unlock_used: number
  has_unlimited_unlock: boolean
  total_big_package_remaining: number
  total_big_package_limit: number
  total_big_package_used: number
  has_unlimited_big_package: boolean
  daily_unlock_reserve: number
  today_spent_points: number
  daily_point_budget: number
  cached_unlocked_count: number
  accounts: EntitlementsAccountItem[]
}

type BigPackageListItem = {
  resource_id: number
  resource_key: string
  title: string
  description?: string
  poster_url?: string
  backdrop_url?: string
  min_unlock_cost: number
  max_size_bytes: number
  max_size_human?: string
  share_count: number
  has_chn_sub?: boolean
  is_unlocked?: boolean
  unlock_count?: number
  view_count?: number
  created_at?: string
  detail_url?: string
}

type TagDecoded = {
  resolution?: string
  source?: string
  video_codec?: string
  audio_codec?: string
  hdr?: string
  frame_rate?: string
  chn_sub?: string
}

type BigPackageShareItem = {
  share_id: number
  resource_id: number
  external_id: string
  source_kind: string
  provider: string
  share_kind?: string
  offline_type?: string
  title: string
  subtitle?: string
  unlock_cost: number
  is_unlocked: boolean
  cached_unlocked: boolean
  cached_url?: string
  cached_receive_code?: string
  total_size_bytes: number
  total_size_human?: string
  episode_count?: number
  file_extension?: string
  file_list?: string[]
  subtitle_label?: string
  has_chinese_subtitle?: boolean
  tag_decoded?: TagDecoded
  sharer_nickname?: string
  sharer_official?: boolean
  created_at?: string
  detail_url?: string
  is_big_package?: boolean
}

type BigPackageDetailData = {
  resource: {
    resource_id: number
    resource_key: string
    kind: string
    title: string
    description?: string
    poster_url?: string
    backdrop_url?: string
    default_unlock_cost: number
    is_unlocked: boolean
    unlock_count: number
    view_count: number
    created_at?: string
    detail_url?: string
  }
  shares: BigPackageShareItem[]
}

type CollectionSummaryItem = {
  id: number
  title: string
  description?: string
  cover_url?: string
  backdrop_url?: string
  item_count: number
  unlock_count: number
  follower_count: number
  owner_nickname?: string
  created_at?: string
  updated_at?: string
  detail_url?: string
}

type CollectionMediaSummary = {
  media_type: "movie" | "tv" | string
  tmdb_id: number
  title: string
  year?: number
  poster_url?: string
  overview?: string
  seasons?: number[]
  share_count: number
  min_unlock_cost: number
}

type CollectionShareItem = {
  item_id: number
  position: number
  resource_id: number
  share_id: number
  external_id: string
  tmdb_id?: number
  media_type?: string
  resource_title?: string
  display_title: string
  resource_year?: number
  resource_poster?: string
  season?: number
  seasons?: number[]
  seasons_csv?: string
  episode_count?: number
  total_episode_count?: number
  source_kind: string
  provider: string
  share_kind?: string
  offline_type?: string
  size_bytes?: number
  size_human?: string
  has_chinese_subtitle?: boolean
  subtitle_label?: string
  tag_decoded?: TagDecoded
  unlock_cost: number
  is_unlocked: boolean
  cached_unlocked: boolean
  cached_url?: string
  cached_receive_code?: string
  note?: string
  detail_url?: string
}

type CollectionDetailData = {
  collection: CollectionSummaryItem
  items: CollectionShareItem[]
  media_summary: CollectionMediaSummary[]
}

type UnlockConfirmTarget = {
  shareId: number
  resourceId: number
  title: string
  cost: number
  isBigPackage: boolean
  sourceKind: string
  mode: "transfer" | "copy"
  mediaHint?: {
    tmdb_id: number
    media_type: string
    title: string
    year?: number
    season_number?: number
  }
}

type Props = {
  instance: PluginInstance | null
  onClose: () => void
  onSubscriptionsChanged?: () => void
}

function formatQuotaNumber(v: number | undefined): string {
  if (v === undefined || v === null) return "-"
  return v < 0 ? "不限" : String(v)
}

function formatDateShort(raw?: string): string {
  if (!raw) return ""
  const idx = raw.indexOf("T")
  if (idx > 0) return raw.slice(0, idx)
  return raw.slice(0, 10)
}

function mediaSummaryKey(m: { media_type: string; tmdb_id: number }): string {
  return `${m.media_type === "tv" ? "tv" : "movie"}:${m.tmdb_id}`
}

export default function Dian115ExplorerDialog({
  instance,
  onClose,
  onSubscriptionsChanged,
}: Props) {
  const { toast } = useToast()
  const [tab, setTab] = useState<"big_packages" | "collections">("big_packages")

  // Quota & storage metadata
  const [entitlements, setEntitlements] = useState<EntitlementsSummary | null>(null)
  const [entLoading, setEntLoading] = useState(false)
  const [entError, setEntError] = useState("")
  const [accountsExpanded, setAccountsExpanded] = useState(false)
  const [searchMeta, setSearchMeta] = useState<SourceSearchMeta | null>(null)
  const [storageID, setStorageID] = useState(() => localStorage.getItem(PREF_STORAGE_KEY) || "")

  // Big packages list & detail state
  const [bpQuery, setBpQuery] = useState("")
  const [bpSort, setBpSort] = useState("new")
  const [bpUnlockState, setBpUnlockState] = useState("")
  const [bpCostRange, setBpCostRange] = useState("")
  const [bpSizeRange, setBpSizeRange] = useState("")
  const [bpPublishedDays, setBpPublishedDays] = useState("")
  const [bpPage, setBpPage] = useState(1)
  const [bpTotal, setBpTotal] = useState(0)
  const [bpSize] = useState(16)
  const [bpItems, setBpItems] = useState<BigPackageListItem[]>([])
  const [bpLoading, setBpLoading] = useState(false)
  const [bpError, setBpError] = useState("")
  const [bpDetail, setBpDetail] = useState<BigPackageDetailData | null>(null)
  const [bpDetailLoading, setBpDetailLoading] = useState(false)

  // Collections list & detail state
  const [colQuery, setColQuery] = useState("")
  const [colSort, setColSort] = useState("updated")
  const [colItemsRange, setColItemsRange] = useState("")
  const [colUpdatedDays, setColUpdatedDays] = useState("")
  const [colPage, setColPage] = useState(1)
  const [colTotal, setColTotal] = useState(0)
  const [colSize] = useState(30)
  const [colItems, setColItems] = useState<CollectionSummaryItem[]>([])
  const [colLoading, setColLoading] = useState(false)
  const [colError, setColError] = useState("")
  const [colDetail, setColDetail] = useState<CollectionDetailData | null>(null)
  const [colDetailLoading, setColDetailLoading] = useState(false)
  const [colSubView, setColSubView] = useState<"subscribe" | "items">("subscribe")

  // Subscriptions cross-reference & batch import
  const [existingSubKeys, setExistingSubKeys] = useState<Set<string>>(new Set())
  const [selectedMediaKeys, setSelectedMediaKeys] = useState<Set<string>>(new Set())
  const [searchImmediately, setSearchImmediately] = useState(false)
  const [batchSubBusy, setBatchSubBusy] = useState(false)
  const [batchSubProgress, setBatchSubProgress] = useState<{ done: number; total: number } | null>(null)

  // Unlock / transfer state
  const [unlockConfirm, setUnlockConfirm] = useState<UnlockConfirmTarget | null>(null)
  const [preferredAccount, setPreferredAccount] = useState("")
  const [busyShareKey, setBusyShareKey] = useState("")
  const [unlockedLinks, setUnlockedLinks] = useState<Record<number, { url: string; receiveCode: string }>>({})
  const [doneMessages, setDoneMessages] = useState<Record<number, string>>({})

  const callPluginAction = useCallback(
    async <T,>(action: string, params: Record<string, unknown> = {}): Promise<{ message: string; data: T }> => {
      if (!instance) {
        throw new Error("未选择颠影实例")
      }
      const res = await apiFetch(
        `/api/plugins/${encodeURIComponent(instance.type)}/instances/${encodeURIComponent(instance.id)}/actions/${encodeURIComponent(action)}`,
        {
          method: "POST",
          body: JSON.stringify({ params }),
        },
      )
      const json = await res.json().catch(() => ({}))
      if (!res.ok || json.ok === false) {
        throw new Error(json.error || json.message || `调用 ${action} 失败 (HTTP ${res.status})`)
      }
      return {
        message: String(json.message || ""),
        data: (json.data || {}) as T,
      }
    },
    [instance],
  )

  const loadEntitlements = useCallback(
    async (force = false) => {
      if (!instance) return
      setEntLoading(true)
      setEntError("")
      try {
        const { data } = await callPluginAction<EntitlementsSummary>("entitlements", { force })
        setEntitlements(data)
      } catch (err) {
        setEntError(getErrorMessage(err, "获取每日额度失败"))
      } finally {
        setEntLoading(false)
      }
    },
    [instance, callPluginAction],
  )

  const loadMetaAndSubscriptions = useCallback(async () => {
    try {
      const [metaRes, subsRes] = await Promise.all([
        apiFetch("/api/sources/search-meta").catch(() => null),
        apiFetch("/api/subscriptions").catch(() => null),
      ])
      if (metaRes && metaRes.ok) {
        const metaData = (await metaRes.json().catch(() => null)) as SourceSearchMeta | null
        if (metaData) setSearchMeta(metaData)
      }
      if (subsRes && subsRes.ok) {
        const subsData = await subsRes.json().catch(() => ({}))
        const list = (subsData.subscriptions || []) as SubscriptionSummary[]
        const next = new Set<string>()
        for (const s of list) {
          if (s.tmdb_id > 0) {
            next.add(`${s.kind === "tv" ? "tv" : "movie"}:${s.tmdb_id}`)
          }
        }
        setExistingSubKeys(next)
      }
    } catch {
      // Non-fatal
    }
  }, [])

  const loadBigPackages = useCallback(
    async (pageOverride?: number) => {
      if (!instance) return
      const targetPage = pageOverride ?? bpPage
      setBpLoading(true)
      setBpError("")
      try {
        const params: Record<string, unknown> = {
          page: targetPage,
          size: bpSize,
          sort: bpSort,
        }
        if (bpQuery.trim()) params.q = bpQuery.trim()
        if (bpUnlockState) params.unlock_state = bpUnlockState
        if (bpCostRange) params.cost_range = bpCostRange
        if (bpSizeRange) params.size_range = bpSizeRange
        if (bpPublishedDays) params.published_days = Number(bpPublishedDays)
        const { data } = await callPluginAction<{
          total: number
          page: number
          size: number
          items: BigPackageListItem[]
        }>("list_big_packages", params)
        setBpItems(Array.isArray(data.items) ? data.items : [])
        setBpTotal(Number(data.total || 0))
        setBpPage(Number(data.page || targetPage))
      } catch (err) {
        setBpError(getErrorMessage(err, "加载大包专区失败"))
      } finally {
        setBpLoading(false)
      }
    },
    [instance, callPluginAction, bpPage, bpSize, bpSort, bpQuery, bpUnlockState, bpCostRange, bpSizeRange, bpPublishedDays],
  )

  const loadCollections = useCallback(
    async (pageOverride?: number) => {
      if (!instance) return
      const targetPage = pageOverride ?? colPage
      setColLoading(true)
      setColError("")
      try {
        const params: Record<string, unknown> = {
          page: targetPage,
          size: colSize,
          sort: colSort,
        }
        if (colQuery.trim()) params.q = colQuery.trim()
        if (colItemsRange) params.items_range = colItemsRange
        if (colUpdatedDays) params.updated_days = Number(colUpdatedDays)
        const { data } = await callPluginAction<{
          total: number
          page: number
          size: number
          items: CollectionSummaryItem[]
        }>("list_collections", params)
        setColItems(Array.isArray(data.items) ? data.items : [])
        setColTotal(Number(data.total || 0))
        setColPage(Number(data.page || targetPage))
      } catch (err) {
        setColError(getErrorMessage(err, "加载片单列表失败"))
      } finally {
        setColLoading(false)
      }
    },
    [instance, callPluginAction, colPage, colSize, colSort, colQuery, colItemsRange, colUpdatedDays],
  )

  // Reset & initialize whenever opened for an instance
  useEffect(() => {
    if (!instance) return
    setTab("big_packages")
    setBpDetail(null)
    setColDetail(null)
    setUnlockedLinks({})
    setDoneMessages({})
    setAccountsExpanded(false)
    setBpPage(1)
    setColPage(1)
    void loadEntitlements(false)
    void loadMetaAndSubscriptions()
  }, [instance?.id])

  // Load current tab list when filters change
  useEffect(() => {
    if (!instance || tab !== "big_packages" || bpDetail) return
    void loadBigPackages(bpPage)
  }, [instance?.id, tab, bpSort, bpUnlockState, bpCostRange, bpSizeRange, bpPublishedDays, bpPage])

  useEffect(() => {
    if (!instance || tab !== "collections" || colDetail) return
    void loadCollections(colPage)
  }, [instance?.id, tab, colSort, colItemsRange, colUpdatedDays, colPage])

  const shareCapableStorages = useMemo(
    () => (searchMeta?.storages || []).filter(s => s.supports_share_transfer || s.supports_offline_download),
    [searchMeta],
  )

  const effectiveStorageID = useMemo(() => {
    const matchByIDOrAlias = (raw?: string) => {
      const t = (raw || "").trim().toLowerCase()
      if (!t) return ""
      const found = shareCapableStorages.find(
        s => s.id.toLowerCase() === t || s.name.toLowerCase() === t || s.aliases?.some(a => a.toLowerCase() === t),
      )
      return found?.id || ""
    }
    return matchByIDOrAlias(storageID) || matchByIDOrAlias(searchMeta?.defaults?.storage_id) || shareCapableStorages[0]?.id || ""
  }, [storageID, shareCapableStorages, searchMeta])

  const handleStorageChange = (val: string) => {
    setStorageID(val)
    try {
      localStorage.setItem(PREF_STORAGE_KEY, val)
    } catch {
      // ignore
    }
  }

  const openBigPackageDetail = async (item: BigPackageListItem) => {
    setBpDetailLoading(true)
    try {
      const { data } = await callPluginAction<BigPackageDetailData>("big_package_detail", {
        resource_id: item.resource_id,
      })
      setBpDetail(data)
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "加载大包详情失败") })
    } finally {
      setBpDetailLoading(false)
    }
  }

  const openCollectionDetail = async (col: CollectionSummaryItem) => {
    setColDetailLoading(true)
    setColSubView("subscribe")
    try {
      const { data } = await callPluginAction<CollectionDetailData>("collection_detail", {
        collection_id: col.id,
      })
      setColDetail(data)
      const nextSelected = new Set<string>()
      for (const m of data.media_summary || []) {
        const key = mediaSummaryKey(m)
        if (!existingSubKeys.has(key)) {
          nextSelected.add(key)
        }
      }
      setSelectedMediaKeys(nextSelected)
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "加载片单详情失败") })
    } finally {
      setColDetailLoading(false)
    }
  }

  const submitResolvedLink = async (
    url: string,
    receiveCode: string,
    title: string,
    sourceKind: string,
    mediaHint?: UnlockConfirmTarget["mediaHint"],
  ) => {
    const isOffline =
      sourceKind === "magnet" ||
      sourceKind === "ed2k" ||
      url.toLowerCase().startsWith("magnet:?") ||
      url.toLowerCase().startsWith("ed2k://")
    const target = isOffline ? "cloud_offline" : "share_transfer"
    const payload: Record<string, unknown> = {
      url,
      receive_code: receiveCode || undefined,
      title,
      target,
      storage_id: effectiveStorageID || undefined,
    }
    if (mediaHint) {
      payload.media_hint = mediaHint
    }
    const res = await apiFetch("/api/link/submit", {
      method: "POST",
      body: JSON.stringify(payload),
    })
    const json = await res.json().catch(() => ({}))
    if (!res.ok) {
      throw new Error(json.error || `提交转存失败 (HTTP ${res.status})`)
    }
    return String(json.message || (isOffline ? "已提交 115 云端离线" : "已提交 115 分享转存"))
  }

  const executeUnlockAndAction = async (target: UnlockConfirmTarget, accountFilter = "") => {
    const busyKey = `${target.shareId}:${target.mode}`
    setBusyShareKey(busyKey)
    try {
      let resolvedURL = unlockedLinks[target.shareId]?.url || ""
      let resolvedRC = unlockedLinks[target.shareId]?.receiveCode || ""

      if (!resolvedURL) {
        const params: Record<string, unknown> = {
          share_id: target.shareId,
          resource_id: target.resourceId,
          is_big_package: target.isBigPackage,
        }
        if (accountFilter) {
          params.account = accountFilter
        }
        const { message, data } = await callPluginAction<{
          url: string
          receive_code?: string
          cost_points?: number
          already?: boolean
          account_label?: string
        }>("unlock_share", params)
        resolvedURL = String(data.url || "")
        resolvedRC = String(data.receive_code || "")
        if (!resolvedURL) {
          throw new Error("解锁成功但未返回有效链接")
        }
        setUnlockedLinks(prev => ({
          ...prev,
          [target.shareId]: { url: resolvedURL, receiveCode: resolvedRC },
        }))
        if (target.mode === "copy") {
          const textToCopy =
            resolvedRC && !resolvedURL.toLowerCase().includes("password=")
              ? `${resolvedURL} 提取码: ${resolvedRC}`
              : resolvedURL
          await copyText(textToCopy)
          setDoneMessages(prev => ({ ...prev, [target.shareId]: "已复制" }))
          toast({ variant: "success", text: `${message || "解锁成功"}，已复制链接` })
          void loadEntitlements(true)
          return
        }
      }

      if (target.mode === "copy") {
        const textToCopy =
          resolvedRC && !resolvedURL.toLowerCase().includes("password=")
            ? `${resolvedURL} 提取码: ${resolvedRC}`
            : resolvedURL
        await copyText(textToCopy)
        setDoneMessages(prev => ({ ...prev, [target.shareId]: "已复制" }))
        toast({ variant: "success", text: "已复制分享链接到剪贴板" })
        return
      }

      const submitMsg = await submitResolvedLink(
        resolvedURL,
        resolvedRC,
        target.title,
        target.sourceKind,
        target.mediaHint,
      )
      setDoneMessages(prev => ({ ...prev, [target.shareId]: submitMsg }))
      toast({ variant: "success", text: submitMsg })
      void loadEntitlements(true)
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "解锁或转存失败") })
    } finally {
      setBusyShareKey("")
    }
  }

  const requestShareAction = (
    share: {
      share_id: number
      resource_id: number
      title: string
      unlock_cost: number
      is_unlocked: boolean
      cached_unlocked: boolean
      cached_url?: string
      cached_receive_code?: string
      source_kind: string
    },
    opts: {
      isBigPackage: boolean
      mode: "transfer" | "copy"
      mediaHint?: UnlockConfirmTarget["mediaHint"]
    },
  ) => {
    const cachedURL = unlockedLinks[share.share_id]?.url || share.cached_url || ""
    const cachedRC = unlockedLinks[share.share_id]?.receiveCode || share.cached_receive_code || ""
    if (cachedURL && !unlockedLinks[share.share_id]) {
      setUnlockedLinks(prev => ({ ...prev, [share.share_id]: { url: cachedURL, receiveCode: cachedRC } }))
    }
    const target: UnlockConfirmTarget = {
      shareId: share.share_id,
      resourceId: share.resource_id,
      title: share.title,
      cost: share.unlock_cost,
      isBigPackage: opts.isBigPackage,
      sourceKind: share.source_kind,
      mode: opts.mode,
      mediaHint: opts.mediaHint,
    }
    // Always show explicit confirmation before unlocking a big package or spending points
    if (!cachedURL && (opts.isBigPackage || (!share.is_unlocked && share.unlock_cost > 0))) {
      setPreferredAccount("")
      setUnlockConfirm(target)
      return
    }
    void executeUnlockAndAction(target)
  }

  const handleBatchSubscribe = async () => {
    if (!colDetail) return
    const candidates = (colDetail.media_summary || []).filter(m => selectedMediaKeys.has(mediaSummaryKey(m)))
    if (candidates.length === 0) {
      toast({ variant: "error", text: "请先勾选至少一部待订阅作品" })
      return
    }
    setBatchSubBusy(true)
    setBatchSubProgress({ done: 0, total: candidates.length })
    let created = 0
    let reused = 0
    let failed = 0
    const nextSubs = new Set(existingSubKeys)

    for (let idx = 0; idx < candidates.length; idx++) {
      const m = candidates[idx]
      const kind = m.media_type === "tv" ? "tv" : "movie"
      try {
        const res = await apiFetch("/api/subscriptions", {
          method: "POST",
          body: JSON.stringify({
            kind,
            tmdb_id: m.tmdb_id,
            seasons: kind === "tv" && Array.isArray(m.seasons) && m.seasons.length > 0 ? m.seasons : undefined,
            target_storage_id: effectiveStorageID || undefined,
            origin: "dian115_collection",
            search_immediately: searchImmediately,
          }),
        })
        const json = await res.json().catch(() => ({}))
        if (!res.ok) {
          failed++
        } else {
          if (json.reused) reused++
          else created++
          nextSubs.add(mediaSummaryKey(m))
        }
      } catch {
        failed++
      }
      setBatchSubProgress({ done: idx + 1, total: candidates.length })
    }

    setExistingSubKeys(nextSubs)
    setSelectedMediaKeys(prev => {
      const filtered = new Set<string>()
      prev.forEach(k => {
        if (!nextSubs.has(k)) filtered.add(k)
      })
      return filtered
    })
    setBatchSubBusy(false)
    setBatchSubProgress(null)

    const summary = `批量导入完成：新建 ${created} 部${reused > 0 ? `，已存在 ${reused} 部` : ""}${failed > 0 ? `，失败 ${failed} 部` : ""}`
    toast({ variant: failed > 0 && created === 0 ? "error" : "success", text: summary })
    if (created > 0) {
      onSubscriptionsChanged?.()
    }
  }

  const bpTotalPages = Math.max(1, Math.ceil(bpTotal / bpSize))
  const colTotalPages = Math.max(1, Math.ceil(colTotal / colSize))

  return (
    <>
      <Dialog open={Boolean(instance)} onOpenChange={open => !open && onClose()}>
        <DialogContent className="flex max-h-[90vh] max-w-5xl flex-col gap-0 overflow-hidden p-0">
          {/* Header */}
          <DialogHeader className="border-b border-border px-5 py-4">
            <div className="flex flex-wrap items-center justify-between gap-2 pr-6">
              <div>
                <DialogTitle className="flex items-center gap-2 text-base">
                  <Layers className="h-4 w-4 text-violet-500" />
                  颠影专区 · {instance?.name}
                </DialogTitle>
                <DialogDescription className="mt-0.5 text-xs">
                  实时同步号池每日解锁与大包额度 · 浏览大包专区手动转存 · 片单一键批量导入订阅
                </DialogDescription>
              </div>
              <div className="flex flex-wrap items-center gap-2">
                {shareCapableStorages.length > 0 && (
                  <label className="flex items-center gap-1.5 text-xs text-muted-foreground">
                    <span>115 目标</span>
                    <select
                      className="h-7 rounded-lg border border-border bg-background px-2 text-xs text-foreground"
                      value={effectiveStorageID}
                      onChange={e => handleStorageChange(e.target.value)}
                    >
                      {shareCapableStorages.map(s => (
                        <option key={s.id} value={s.id}>
                          {s.name}
                        </option>
                      ))}
                    </select>
                  </label>
                )}
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  className="h-7 px-2.5 text-xs"
                  disabled={entLoading}
                  onClick={() => void loadEntitlements(true)}
                >
                  <RefreshCw className={cn("mr-1 h-3.5 w-3.5", entLoading && "animate-spin")} />
                  刷新额度
                </Button>
              </div>
            </div>

            {/* Quota Strip */}
            <div className="mt-3 rounded-xl border border-border bg-muted/35 px-3.5 py-2.5 text-xs">
              {entLoading && !entitlements ? (
                <div className="flex items-center gap-2 text-muted-foreground">
                  <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  正在同步颠影号池实时额度...
                </div>
              ) : entError && !entitlements ? (
                <div className="flex items-center justify-between gap-2 text-rose-500">
                  <span>{entError}</span>
                  <Button size="sm" variant="ghost" className="h-6 px-2 text-xs" onClick={() => void loadEntitlements(true)}>
                    重试
                  </Button>
                </div>
              ) : entitlements ? (
                <div>
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <Badge variant="outline" className="gap-1 bg-background font-normal">
                        <Sparkles className="h-3 w-3 text-amber-500" />
                        总积分 <strong className="font-semibold text-foreground">{entitlements.total_points}</strong>
                      </Badge>
                      <Badge
                        variant={
                          entitlements.has_unlimited_unlock || entitlements.total_unlock_remaining > 0
                            ? "success"
                            : "destructive"
                        }
                        className="font-normal"
                      >
                        今日解锁余{" "}
                        <strong className="ml-1 font-semibold">
                          {entitlements.has_unlimited_unlock
                            ? "不限"
                            : `${entitlements.total_unlock_remaining}/${entitlements.total_unlock_limit}`}
                        </strong>
                      </Badge>
                      <Badge
                        variant={
                          entitlements.has_unlimited_big_package || entitlements.total_big_package_remaining > 0
                            ? "blue"
                            : "warning"
                        }
                        className="font-normal"
                      >
                        今日大包余{" "}
                        <strong className="ml-1 font-semibold">
                          {entitlements.has_unlimited_big_package
                            ? "不限"
                            : `${entitlements.total_big_package_remaining}/${entitlements.total_big_package_limit}`}
                        </strong>
                      </Badge>
                      {entitlements.daily_unlock_reserve > 0 && (
                        <span className="text-[11px] text-muted-foreground">
                          自动订阅单号预留 {entitlements.daily_unlock_reserve} 次
                        </span>
                      )}
                      <span className="text-[11px] text-muted-foreground">
                        可用账号 {entitlements.available_account_count}/{entitlements.account_count} · 每日 00:00 重置
                      </span>
                    </div>
                    {entitlements.accounts.length > 0 && (
                      <button
                        type="button"
                        onClick={() => setAccountsExpanded(v => !v)}
                        className="inline-flex items-center gap-1 text-[11px] text-primary hover:underline cursor-pointer"
                      >
                        {accountsExpanded ? "收起账号明细" : `账号明细 (${entitlements.accounts.length})`}
                        {accountsExpanded ? <ChevronUp className="h-3 w-3" /> : <ChevronDown className="h-3 w-3" />}
                      </button>
                    )}
                  </div>

                  {accountsExpanded && (
                    <div className="mt-2.5 grid gap-1.5 border-t border-border/70 pt-2 sm:grid-cols-2">
                      {entitlements.accounts.map(acc => (
                        <div
                          key={acc.account_key}
                          className="flex items-center justify-between gap-2 rounded-lg border border-border/70 bg-background/80 px-2.5 py-1.5 text-[11px]"
                        >
                          <div className="min-w-0">
                            <div className="flex items-center gap-1.5">
                              <span className="truncate font-medium text-foreground">{acc.account_label}</span>
                              {acc.entitlements?.level_name && (
                                <Badge variant="outline" className="px-1 py-0 text-[10px]">
                                  Lv.{acc.entitlements.level} {acc.entitlements.level_name}
                                </Badge>
                              )}
                              {acc.in_risk_cooldown && (
                                <Badge variant="warning" className="px-1 py-0 text-[10px]">
                                  冷却中
                                </Badge>
                              )}
                            </div>
                            {!acc.ok ? (
                              <div className="truncate text-rose-500">{acc.error || "不可用"}</div>
                            ) : (
                              <div className="text-muted-foreground">
                                积分 {acc.points ?? "-"} · 普通余{" "}
                                {acc.entitlements
                                  ? `${formatQuotaNumber(acc.entitlements.unlock_daily_remaining)}/${formatQuotaNumber(acc.entitlements.unlock_daily_limit)}`
                                  : "-"}{" "}
                                · 大包余{" "}
                                {acc.entitlements
                                  ? `${formatQuotaNumber(acc.entitlements.big_package_daily_remaining)}/${formatQuotaNumber(acc.entitlements.big_package_daily_limit)}`
                                  : "-"}
                              </div>
                            )}
                          </div>
                          <Badge variant={acc.ok ? "success" : "destructive"} className="shrink-0 px-1.5 py-0 text-[10px]">
                            {acc.ok ? "正常" : "异常"}
                          </Badge>
                        </div>
                      ))}
                    </div>
                  )}
                </div>
              ) : null}
            </div>

            {/* Tabs */}
            <div className="mt-3 flex items-center gap-2">
              <button
                type="button"
                onClick={() => setTab("big_packages")}
                className={cn(
                  "inline-flex h-8 items-center gap-1.5 rounded-lg border px-3 text-xs font-medium transition-colors cursor-pointer",
                  tab === "big_packages"
                    ? "border-primary/30 bg-primary/12 text-primary"
                    : "border-border bg-transparent text-muted-foreground hover:text-foreground",
                )}
              >
                <Package className="h-3.5 w-3.5" />
                大包专区
                {bpTotal > 0 && <span className="text-[11px] opacity-75">({bpTotal})</span>}
              </button>
              <button
                type="button"
                onClick={() => setTab("collections")}
                className={cn(
                  "inline-flex h-8 items-center gap-1.5 rounded-lg border px-3 text-xs font-medium transition-colors cursor-pointer",
                  tab === "collections"
                    ? "border-primary/30 bg-primary/12 text-primary"
                    : "border-border bg-transparent text-muted-foreground hover:text-foreground",
                )}
              >
                <ListVideo className="h-3.5 w-3.5" />
                公开片单
                {colTotal > 0 && <span className="text-[11px] opacity-75">({colTotal})</span>}
              </button>
            </div>
          </DialogHeader>

          {/* Scrollable Body */}
          <div className="flex-1 overflow-y-auto px-5 py-4">
            {/* TAB 1: BIG PACKAGES */}
            {tab === "big_packages" && (
              <>
                {bpDetailLoading ? (
                  <div className="flex items-center justify-center gap-2 py-16 text-xs text-muted-foreground">
                    <Loader2 className="h-4 w-4 animate-spin" />
                    正在加载大包详情与分享版本...
                  </div>
                ) : bpDetail ? (
                  <div className="space-y-4">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <Button
                        type="button"
                        size="sm"
                        variant="ghost"
                        className="h-7 px-2 text-xs"
                        onClick={() => setBpDetail(null)}
                      >
                        <ArrowLeft className="mr-1 h-3.5 w-3.5" />
                        返回大包列表
                      </Button>
                      {bpDetail.resource.detail_url && (
                        <a
                          href={bpDetail.resource.detail_url}
                          target="_blank"
                          rel="noreferrer"
                          className="inline-flex items-center gap-1 text-xs text-muted-foreground hover:text-primary"
                        >
                          在颠影网页查看
                          <ExternalLink className="h-3 w-3" />
                        </a>
                      )}
                    </div>

                    <div className="flex flex-col gap-3 rounded-xl border border-border bg-card p-4 sm:flex-row">
                      {bpDetail.resource.poster_url ? (
                        <img
                          src={bpDetail.resource.poster_url}
                          alt={bpDetail.resource.title}
                          className="h-32 w-24 shrink-0 rounded-lg object-cover border border-border"
                        />
                      ) : (
                        <div className="flex h-32 w-24 shrink-0 items-center justify-center rounded-lg border border-border bg-muted/50 text-muted-foreground">
                          <Package className="h-7 w-7" />
                        </div>
                      )}
                      <div className="min-w-0 flex-1 space-y-1.5">
                        <div className="flex flex-wrap items-center gap-2">
                          <h3 className="text-sm font-semibold text-foreground">{bpDetail.resource.title}</h3>
                          <Badge variant="blue" className="text-[10px]">大包专区</Badge>
                          {bpDetail.resource.is_unlocked && (
                            <Badge variant="success" className="text-[10px]">账号已解锁</Badge>
                          )}
                        </div>
                        {bpDetail.resource.description && (
                          <p className="text-xs leading-relaxed text-muted-foreground whitespace-pre-line">
                            {bpDetail.resource.description}
                          </p>
                        )}
                        <div className="flex flex-wrap items-center gap-3 pt-1 text-[11px] text-muted-foreground">
                          <span>默认积分：{bpDetail.resource.default_unlock_cost}</span>
                          <span>解锁热度：{bpDetail.resource.unlock_count}</span>
                          <span>浏览：{bpDetail.resource.view_count}</span>
                          <span>分享版本：{bpDetail.shares.length}</span>
                        </div>
                        <div className="rounded-lg border border-amber-500/25 bg-amber-500/8 px-2.5 py-1.5 text-[11px] text-amber-700 dark:text-amber-300">
                          大包默认直接转存到 115 收件箱（不附带单一影视 TMDB 整理提示），避免音乐合集或多部合集被误整理。
                        </div>
                      </div>
                    </div>

                    <div className="space-y-2.5">
                      {bpDetail.shares.length === 0 ? (
                        <p className="py-10 text-center text-xs text-muted-foreground">该大包暂无可用分享版本</p>
                      ) : (
                        bpDetail.shares.map(sh => {
                          const localUnlocked = Boolean(unlockedLinks[sh.share_id]?.url || sh.cached_url)
                          const isBusyTransfer = busyShareKey === `${sh.share_id}:transfer`
                          const isBusyCopy = busyShareKey === `${sh.share_id}:copy`
                          const doneMsg = doneMessages[sh.share_id]
                          return (
                            <div
                              key={sh.share_id}
                              className="flex flex-col justify-between gap-3 rounded-xl border border-border bg-card p-3.5 sm:flex-row sm:items-center"
                            >
                              <div className="min-w-0 flex-1 space-y-1">
                                <div className="flex flex-wrap items-center gap-1.5">
                                  <span className="text-xs font-semibold text-foreground">{sh.title}</span>
                                  {sh.total_size_human && (
                                    <Badge variant="outline" className="px-1.5 py-0 text-[10px]">
                                      {sh.total_size_human}
                                    </Badge>
                                  )}
                                  {sh.tag_decoded?.resolution && (
                                    <Badge variant="blue" className="px-1.5 py-0 text-[10px]">
                                      {sh.tag_decoded.resolution}
                                    </Badge>
                                  )}
                                  {sh.has_chinese_subtitle && (
                                    <Badge variant="success" className="px-1.5 py-0 text-[10px]">
                                      {sh.subtitle_label || "中字"}
                                    </Badge>
                                  )}
                                  {localUnlocked || sh.is_unlocked ? (
                                    <Badge variant="success" className="gap-0.5 px-1.5 py-0 text-[10px]">
                                      <Unlock className="h-2.5 w-2.5" />
                                      已解锁
                                    </Badge>
                                  ) : (
                                    <Badge variant="warning" className="gap-0.5 px-1.5 py-0 text-[10px]">
                                      <Lock className="h-2.5 w-2.5" />
                                      {sh.unlock_cost} 积分
                                    </Badge>
                                  )}
                                </div>
                                <div className="flex flex-wrap items-center gap-2 text-[11px] text-muted-foreground">
                                  <span>{sh.provider.toUpperCase()}</span>
                                  {sh.subtitle && <span>· {sh.subtitle}</span>}
                                  {sh.sharer_nickname && (
                                    <span>
                                      · 分享者：{sh.sharer_nickname}
                                      {sh.sharer_official ? "（官方）" : ""}
                                    </span>
                                  )}
                                  {sh.created_at && <span>· {formatDateShort(sh.created_at)}</span>}
                                </div>
                                {doneMsg && (
                                  <div className="flex items-center gap-1 text-[11px] text-emerald-600 dark:text-emerald-400">
                                    <CheckCircle2 className="h-3 w-3" />
                                    {doneMsg}
                                  </div>
                                )}
                              </div>
                              <div className="flex shrink-0 items-center gap-1.5">
                                <Button
                                  type="button"
                                  size="sm"
                                  variant="outline"
                                  className="h-7 px-2.5 text-xs"
                                  disabled={Boolean(busyShareKey)}
                                  onClick={() =>
                                    requestShareAction(sh, {
                                      isBigPackage: true,
                                      mode: "copy",
                                    })
                                  }
                                >
                                  {isBusyCopy ? (
                                    <Loader2 className="mr-1 h-3 w-3 animate-spin" />
                                  ) : (
                                    <Copy className="mr-1 h-3 w-3" />
                                  )}
                                  {localUnlocked ? "复制链接" : "解锁并复制"}
                                </Button>
                                <Button
                                  type="button"
                                  size="sm"
                                  className="h-7 px-2.5 text-xs"
                                  disabled={Boolean(busyShareKey) || !effectiveStorageID}
                                  onClick={() =>
                                    requestShareAction(sh, {
                                      isBigPackage: true,
                                      mode: "transfer",
                                    })
                                  }
                                >
                                  {isBusyTransfer ? (
                                    <Loader2 className="mr-1 h-3 w-3 animate-spin" />
                                  ) : (
                                    <Download className="mr-1 h-3 w-3" />
                                  )}
                                  {localUnlocked ? "转存 115" : "解锁并转存"}
                                </Button>
                              </div>
                            </div>
                          )
                        })
                      )}
                    </div>
                  </div>
                ) : (
                  <div className="space-y-3.5">
                    {/* Big package filters */}
                    <div className="flex flex-wrap items-center gap-2">
                      <form
                        className="relative flex min-w-[200px] flex-1 items-center gap-1.5"
                        onSubmit={e => {
                          e.preventDefault()
                          setBpPage(1)
                          void loadBigPackages(1)
                        }}
                      >
                        <Search className="pointer-events-none absolute left-2.5 h-3.5 w-3.5 text-muted-foreground" />
                        <Input
                          className="h-8 pl-8 text-xs"
                          placeholder="搜索大包标题、系列、导演、音乐..."
                          value={bpQuery}
                          onChange={e => setBpQuery(e.target.value)}
                        />
                        <Button type="submit" size="sm" variant="secondary" className="h-8 px-3 text-xs">
                          搜索
                        </Button>
                      </form>
                      <select
                        className="h-8 rounded-lg border border-border bg-background px-2 text-xs"
                        value={bpSort}
                        onChange={e => {
                          setBpSort(e.target.value)
                          setBpPage(1)
                        }}
                      >
                        <option value="new">最新发布</option>
                        <option value="hot">最热浏览</option>
                        <option value="unlock">解锁最多</option>
                        <option value="size_desc">体积最大</option>
                        <option value="size_asc">体积最小</option>
                        <option value="cost_asc">积分从低到高</option>
                        <option value="cost_desc">积分从高到低</option>
                      </select>
                      <select
                        className="h-8 rounded-lg border border-border bg-background px-2 text-xs"
                        value={bpUnlockState}
                        onChange={e => {
                          setBpUnlockState(e.target.value)
                          setBpPage(1)
                        }}
                      >
                        <option value="">全部状态</option>
                        <option value="locked">未解锁</option>
                        <option value="unlocked">已解锁</option>
                      </select>
                      <select
                        className="h-8 rounded-lg border border-border bg-background px-2 text-xs"
                        value={bpCostRange}
                        onChange={e => {
                          setBpCostRange(e.target.value)
                          setBpPage(1)
                        }}
                      >
                        <option value="">全部积分</option>
                        <option value="40-99">40–99 积分</option>
                        <option value="100-199">100–199 积分</option>
                        <option value="200-300">200–300 积分</option>
                        <option value="300+">300+ 积分</option>
                      </select>
                      <select
                        className="h-8 rounded-lg border border-border bg-background px-2 text-xs"
                        value={bpSizeRange}
                        onChange={e => {
                          setBpSizeRange(e.target.value)
                          setBpPage(1)
                        }}
                      >
                        <option value="">全部体积</option>
                        <option value="0-100">100 GB 以下</option>
                        <option value="100-500">100–500 GB</option>
                        <option value="500-1024">500 GB–1 TB</option>
                        <option value="1024+">1 TB 以上</option>
                      </select>
                      <select
                        className="h-8 rounded-lg border border-border bg-background px-2 text-xs"
                        value={bpPublishedDays}
                        onChange={e => {
                          setBpPublishedDays(e.target.value)
                          setBpPage(1)
                        }}
                      >
                        <option value="">全部时间</option>
                        <option value="7">近 7 天</option>
                        <option value="30">近 30 天</option>
                        <option value="90">近 90 天</option>
                        <option value="365">近 1 年</option>
                      </select>
                    </div>

                    {bpError && (
                      <div className="rounded-lg border border-rose-500/30 bg-rose-500/10 px-3 py-2 text-xs text-rose-600 dark:text-rose-400">
                        {bpError}
                      </div>
                    )}

                    {bpLoading ? (
                      <div className="flex items-center justify-center gap-2 py-14 text-xs text-muted-foreground">
                        <Loader2 className="h-4 w-4 animate-spin" />
                        正在加载大包列表...
                      </div>
                    ) : bpItems.length === 0 ? (
                      <p className="py-14 text-center text-xs text-muted-foreground">没有符合条件的大包资源</p>
                    ) : (
                      <div className="grid gap-3 sm:grid-cols-2">
                        {bpItems.map(item => (
                          <button
                            key={item.resource_id}
                            type="button"
                            onClick={() => void openBigPackageDetail(item)}
                            className="flex gap-3 rounded-xl border border-border bg-card p-3 text-left transition-colors hover:border-primary/50 hover:bg-muted/30 cursor-pointer"
                          >
                            {item.poster_url ? (
                              <img
                                src={item.poster_url}
                                alt={item.title}
                                className="h-24 w-16 shrink-0 rounded-lg object-cover border border-border"
                              />
                            ) : (
                              <div className="flex h-24 w-16 shrink-0 items-center justify-center rounded-lg border border-border bg-muted/50 text-muted-foreground">
                                <Package className="h-5 w-5" />
                              </div>
                            )}
                            <div className="min-w-0 flex-1">
                              <div className="line-clamp-2 text-xs font-semibold text-foreground">
                                {item.title}
                              </div>
                              {item.description && (
                                <p className="mt-1 line-clamp-2 text-[11px] text-muted-foreground">
                                  {item.description}
                                </p>
                              )}
                              <div className="mt-2 flex flex-wrap items-center gap-1.5">
                                {item.is_unlocked ? (
                                  <Badge variant="success" className="px-1.5 py-0 text-[10px]">
                                    已解锁
                                  </Badge>
                                ) : (
                                  <Badge variant="warning" className="px-1.5 py-0 text-[10px]">
                                    {item.min_unlock_cost} 积分
                                  </Badge>
                                )}
                                {item.max_size_human && (
                                  <Badge variant="outline" className="px-1.5 py-0 text-[10px]">
                                    {item.max_size_human}
                                  </Badge>
                                )}
                                {item.has_chn_sub && (
                                  <Badge variant="blue" className="px-1.5 py-0 text-[10px]">
                                    中字
                                  </Badge>
                                )}
                                <span className="text-[10px] text-muted-foreground">
                                  {item.share_count} 个版本 · {item.unlock_count ?? 0} 次解锁
                                </span>
                              </div>
                            </div>
                          </button>
                        ))}
                      </div>
                    )}

                    {/* Pagination */}
                    {bpTotalPages > 1 && (
                      <div className="flex items-center justify-between border-t border-border pt-3 text-xs text-muted-foreground">
                        <span>
                          共 {bpTotal} 条 · 第 {bpPage} / {bpTotalPages} 页
                        </span>
                        <div className="flex items-center gap-1.5">
                          <Button
                            size="sm"
                            variant="outline"
                            className="h-7 px-2 text-xs"
                            disabled={bpPage <= 1 || bpLoading}
                            onClick={() => setBpPage(p => Math.max(1, p - 1))}
                          >
                            <ChevronLeft className="h-3.5 w-3.5" />
                            上一页
                          </Button>
                          <Button
                            size="sm"
                            variant="outline"
                            className="h-7 px-2 text-xs"
                            disabled={bpPage >= bpTotalPages || bpLoading}
                            onClick={() => setBpPage(p => Math.min(bpTotalPages, p + 1))}
                          >
                            下一页
                            <ChevronRight className="h-3.5 w-3.5" />
                          </Button>
                        </div>
                      </div>
                    )}
                  </div>
                )}
              </>
            )}

            {/* TAB 2: COLLECTIONS */}
            {tab === "collections" && (
              <>
                {colDetailLoading ? (
                  <div className="flex items-center justify-center gap-2 py-16 text-xs text-muted-foreground">
                    <Loader2 className="h-4 w-4 animate-spin" />
                    正在加载片单详情与条目...
                  </div>
                ) : colDetail ? (
                  <div className="space-y-4">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <Button
                        type="button"
                        size="sm"
                        variant="ghost"
                        className="h-7 px-2 text-xs"
                        onClick={() => setColDetail(null)}
                      >
                        <ArrowLeft className="mr-1 h-3.5 w-3.5" />
                        返回片单列表
                      </Button>
                      {colDetail.collection.detail_url && (
                        <a
                          href={colDetail.collection.detail_url}
                          target="_blank"
                          rel="noreferrer"
                          className="inline-flex items-center gap-1 text-xs text-muted-foreground hover:text-primary"
                        >
                          在颠影网页查看
                          <ExternalLink className="h-3 w-3" />
                        </a>
                      )}
                    </div>

                    <div className="rounded-xl border border-border bg-card p-4">
                      <div className="flex flex-wrap items-start justify-between gap-3">
                        <div className="min-w-0 flex-1 space-y-1">
                          <h3 className="text-sm font-semibold text-foreground">{colDetail.collection.title}</h3>
                          {colDetail.collection.description && (
                            <p className="text-xs leading-relaxed text-muted-foreground">
                              {colDetail.collection.description}
                            </p>
                          )}
                          <div className="flex flex-wrap items-center gap-3 pt-1 text-[11px] text-muted-foreground">
                            {colDetail.collection.owner_nickname && (
                              <span>创建者：{colDetail.collection.owner_nickname}</span>
                            )}
                            <span>资源条目：{colDetail.items.length}</span>
                            <span>可订阅影视：{colDetail.media_summary.length} 部</span>
                            <span>关注：{colDetail.collection.follower_count}</span>
                            <span>解锁：{colDetail.collection.unlock_count}</span>
                          </div>
                        </div>
                        <div className="flex items-center gap-1.5">
                          <button
                            type="button"
                            onClick={() => setColSubView("subscribe")}
                            className={cn(
                              "h-7 rounded-lg border px-2.5 text-xs font-medium cursor-pointer",
                              colSubView === "subscribe"
                                ? "border-primary/30 bg-primary/12 text-primary"
                                : "border-border text-muted-foreground hover:text-foreground",
                            )}
                          >
                            批量导入订阅 ({colDetail.media_summary.length})
                          </button>
                          <button
                            type="button"
                            onClick={() => setColSubView("items")}
                            className={cn(
                              "h-7 rounded-lg border px-2.5 text-xs font-medium cursor-pointer",
                              colSubView === "items"
                                ? "border-primary/30 bg-primary/12 text-primary"
                                : "border-border text-muted-foreground hover:text-foreground",
                            )}
                          >
                            片单资源明细 ({colDetail.items.length})
                          </button>
                        </div>
                      </div>
                    </div>

                    {colSubView === "subscribe" ? (
                      <div className="space-y-3">
                        {colDetail.media_summary.length === 0 ? (
                          <p className="py-10 text-center text-xs text-muted-foreground">
                            该片单中暂无关联 TMDB ID 的影视条目，请切换到「片单资源明细」直接解锁转存。
                          </p>
                        ) : (
                          <>
                            <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-border bg-muted/35 px-3.5 py-2.5 text-xs">
                              <div className="flex flex-wrap items-center gap-2">
                                <Button
                                  type="button"
                                  size="sm"
                                  variant="outline"
                                  className="h-7 px-2.5 text-xs"
                                  disabled={batchSubBusy}
                                  onClick={() => {
                                    const all = new Set<string>()
                                    for (const m of colDetail.media_summary) {
                                      const k = mediaSummaryKey(m)
                                      if (!existingSubKeys.has(k)) all.add(k)
                                    }
                                    setSelectedMediaKeys(all)
                                  }}
                                >
                                  全选未订阅
                                </Button>
                                <Button
                                  type="button"
                                  size="sm"
                                  variant="ghost"
                                  className="h-7 px-2 text-xs"
                                  disabled={batchSubBusy}
                                  onClick={() => setSelectedMediaKeys(new Set())}
                                >
                                  清空选择
                                </Button>
                                <label className="ml-1 flex items-center gap-1.5 text-[11px] text-muted-foreground">
                                  <Switch
                                    checked={searchImmediately}
                                    onCheckedChange={setSearchImmediately}
                                    disabled={batchSubBusy}
                                  />
                                  <span>创建后立即搜源</span>
                                </label>
                              </div>
                              <Button
                                type="button"
                                size="sm"
                                className="h-7 px-3 text-xs"
                                disabled={batchSubBusy || selectedMediaKeys.size === 0}
                                onClick={() => void handleBatchSubscribe()}
                              >
                                {batchSubBusy ? (
                                  <>
                                    <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />
                                    正在导入 ({batchSubProgress?.done ?? 0}/{batchSubProgress?.total ?? 0})
                                  </>
                                ) : (
                                  <>
                                    <PlusCircle className="mr-1.5 h-3.5 w-3.5" />
                                    批量创建订阅（已选 {selectedMediaKeys.size} 部）
                                  </>
                                )}
                              </Button>
                            </div>

                            <div className="grid gap-2.5 sm:grid-cols-2">
                              {colDetail.media_summary.map(m => {
                                const key = mediaSummaryKey(m)
                                const alreadySub = existingSubKeys.has(key)
                                const checked = selectedMediaKeys.has(key)
                                return (
                                  <div
                                    key={key}
                                    onClick={() => {
                                      if (alreadySub || batchSubBusy) return
                                      setSelectedMediaKeys(prev => {
                                        const next = new Set(prev)
                                        if (next.has(key)) next.delete(key)
                                        else next.add(key)
                                        return next
                                      })
                                    }}
                                    className={cn(
                                      "flex items-center gap-3 rounded-xl border p-2.5 text-xs transition-colors",
                                      alreadySub
                                        ? "border-border bg-muted/30 opacity-75"
                                        : checked
                                          ? "border-primary/60 bg-primary/5 cursor-pointer"
                                          : "border-border bg-card hover:border-primary/40 cursor-pointer",
                                    )}
                                  >
                                    <div
                                      className={cn(
                                        "flex h-4 w-4 shrink-0 items-center justify-center rounded border",
                                        alreadySub
                                          ? "border-emerald-500/50 bg-emerald-500/15 text-emerald-600"
                                          : checked
                                            ? "border-primary bg-primary text-primary-foreground"
                                            : "border-muted-foreground/40",
                                      )}
                                    >
                                      {(checked || alreadySub) && <Check className="h-3 w-3" />}
                                    </div>
                                    {m.poster_url ? (
                                      <img
                                        src={m.poster_url}
                                        alt={m.title}
                                        className="h-14 w-10 shrink-0 rounded object-cover border border-border"
                                      />
                                    ) : (
                                      <div className="flex h-14 w-10 shrink-0 items-center justify-center rounded border border-border bg-muted/50 text-muted-foreground">
                                        {m.media_type === "tv" ? (
                                          <Tv className="h-4 w-4" />
                                        ) : (
                                          <Film className="h-4 w-4" />
                                        )}
                                      </div>
                                    )}
                                    <div className="min-w-0 flex-1">
                                      <div className="flex items-center gap-1.5">
                                        <span className="truncate font-semibold text-foreground">{m.title}</span>
                                        {m.year ? (
                                          <span className="shrink-0 text-[11px] text-muted-foreground">{m.year}</span>
                                        ) : null}
                                      </div>
                                      <div className="mt-1 flex flex-wrap items-center gap-1.5 text-[10px]">
                                        <Badge variant="outline" className="px-1.5 py-0 text-[10px]">
                                          {m.media_type === "tv" ? "剧集" : "电影"} · TMDB {m.tmdb_id}
                                        </Badge>
                                        {m.seasons && m.seasons.length > 0 && (
                                          <Badge variant="blue" className="px-1.5 py-0 text-[10px]">
                                            第 {m.seasons.join(",")} 季
                                          </Badge>
                                        )}
                                        {alreadySub ? (
                                          <Badge variant="success" className="px-1.5 py-0 text-[10px]">
                                            已订阅
                                          </Badge>
                                        ) : (
                                          <span className="text-muted-foreground">
                                            片单内 {m.share_count} 条资源 · 最低 {m.min_unlock_cost} 分
                                          </span>
                                        )}
                                      </div>
                                    </div>
                                  </div>
                                )
                              })}
                            </div>
                          </>
                        )}
                      </div>
                    ) : (
                      <div className="space-y-2.5">
                        {colDetail.items.map(it => {
                          const localUnlocked = Boolean(unlockedLinks[it.share_id]?.url || it.cached_url)
                          const isBusyTransfer = busyShareKey === `${it.share_id}:transfer`
                          const isBusyCopy = busyShareKey === `${it.share_id}:copy`
                          const doneMsg = doneMessages[it.share_id]
                          const mediaHint =
                            it.tmdb_id && it.tmdb_id > 0
                              ? {
                                  tmdb_id: it.tmdb_id,
                                  media_type: it.media_type === "tv" ? "tv" : "movie",
                                  title: it.resource_title || it.display_title,
                                  year: it.resource_year || undefined,
                                  season_number: it.season && it.season > 0 ? it.season : undefined,
                                }
                              : undefined
                          return (
                            <div
                              key={`${it.item_id}-${it.share_id}`}
                              className="flex flex-col justify-between gap-3 rounded-xl border border-border bg-card p-3 sm:flex-row sm:items-center"
                            >
                              <div className="flex min-w-0 flex-1 items-start gap-2.5">
                                {it.resource_poster ? (
                                  <img
                                    src={it.resource_poster}
                                    alt={it.resource_title || it.display_title}
                                    className="h-14 w-10 shrink-0 rounded object-cover border border-border"
                                  />
                                ) : null}
                                <div className="min-w-0 flex-1 space-y-1">
                                  <div className="flex flex-wrap items-center gap-1.5">
                                    <span className="text-xs font-semibold text-foreground">{it.display_title}</span>
                                    {it.size_human && (
                                      <Badge variant="outline" className="px-1.5 py-0 text-[10px]">
                                        {it.size_human}
                                      </Badge>
                                    )}
                                    {it.tag_decoded?.resolution && (
                                      <Badge variant="blue" className="px-1.5 py-0 text-[10px]">
                                        {it.tag_decoded.resolution}
                                      </Badge>
                                    )}
                                    {it.has_chinese_subtitle && (
                                      <Badge variant="success" className="px-1.5 py-0 text-[10px]">
                                        {it.subtitle_label || "中字"}
                                      </Badge>
                                    )}
                                    {localUnlocked || it.is_unlocked ? (
                                      <Badge variant="success" className="px-1.5 py-0 text-[10px]">
                                        已解锁
                                      </Badge>
                                    ) : (
                                      <Badge variant={it.unlock_cost > 0 ? "warning" : "outline"} className="px-1.5 py-0 text-[10px]">
                                        {it.unlock_cost > 0 ? `${it.unlock_cost} 积分` : "免费"}
                                      </Badge>
                                    )}
                                  </div>
                                  <div className="flex flex-wrap items-center gap-2 text-[11px] text-muted-foreground">
                                    {it.resource_title && (
                                      <span>
                                        {it.resource_title}
                                        {it.resource_year ? ` (${it.resource_year})` : ""}
                                      </span>
                                    )}
                                    {it.seasons_csv && <span>· {it.seasons_csv}</span>}
                                    {it.episode_count ? <span>· {it.episode_count} 集</span> : null}
                                    {it.note && <span>· 备注：{it.note}</span>}
                                  </div>
                                  {doneMsg && (
                                    <div className="flex items-center gap-1 text-[11px] text-emerald-600 dark:text-emerald-400">
                                      <CheckCircle2 className="h-3 w-3" />
                                      {doneMsg}
                                    </div>
                                  )}
                                </div>
                              </div>
                              {it.share_id > 0 && (
                                <div className="flex shrink-0 items-center gap-1.5">
                                  <Button
                                    type="button"
                                    size="sm"
                                    variant="outline"
                                    className="h-7 px-2.5 text-xs"
                                    disabled={Boolean(busyShareKey)}
                                    onClick={() =>
                                      requestShareAction(
                                        {
                                          share_id: it.share_id,
                                          resource_id: it.resource_id,
                                          title: it.display_title,
                                          unlock_cost: it.unlock_cost,
                                          is_unlocked: it.is_unlocked,
                                          cached_unlocked: it.cached_unlocked,
                                          cached_url: it.cached_url,
                                          cached_receive_code: it.cached_receive_code,
                                          source_kind: it.source_kind,
                                        },
                                        { isBigPackage: false, mode: "copy", mediaHint },
                                      )
                                    }
                                  >
                                    {isBusyCopy ? (
                                      <Loader2 className="mr-1 h-3 w-3 animate-spin" />
                                    ) : (
                                      <Copy className="mr-1 h-3 w-3" />
                                    )}
                                    {localUnlocked ? "复制" : "解锁复制"}
                                  </Button>
                                  <Button
                                    type="button"
                                    size="sm"
                                    className="h-7 px-2.5 text-xs"
                                    disabled={Boolean(busyShareKey) || !effectiveStorageID}
                                    onClick={() =>
                                      requestShareAction(
                                        {
                                          share_id: it.share_id,
                                          resource_id: it.resource_id,
                                          title: it.display_title,
                                          unlock_cost: it.unlock_cost,
                                          is_unlocked: it.is_unlocked,
                                          cached_unlocked: it.cached_unlocked,
                                          cached_url: it.cached_url,
                                          cached_receive_code: it.cached_receive_code,
                                          source_kind: it.source_kind,
                                        },
                                        { isBigPackage: false, mode: "transfer", mediaHint },
                                      )
                                    }
                                  >
                                    {isBusyTransfer ? (
                                      <Loader2 className="mr-1 h-3 w-3 animate-spin" />
                                    ) : (
                                      <Download className="mr-1 h-3 w-3" />
                                    )}
                                    {localUnlocked ? "转存 115" : "解锁转存"}
                                  </Button>
                                </div>
                              )}
                            </div>
                          )
                        })}
                      </div>
                    )}
                  </div>
                ) : (
                  <div className="space-y-3.5">
                    {/* Collections filters */}
                    <div className="flex flex-wrap items-center gap-2">
                      <form
                        className="relative flex min-w-[200px] flex-1 items-center gap-1.5"
                        onSubmit={e => {
                          e.preventDefault()
                          setColPage(1)
                          void loadCollections(1)
                        }}
                      >
                        <Search className="pointer-events-none absolute left-2.5 h-3.5 w-3.5 text-muted-foreground" />
                        <Input
                          className="h-8 pl-8 text-xs"
                          placeholder="搜索片单标题或简介..."
                          value={colQuery}
                          onChange={e => setColQuery(e.target.value)}
                        />
                        <Button type="submit" size="sm" variant="secondary" className="h-8 px-3 text-xs">
                          搜索
                        </Button>
                      </form>
                      <select
                        className="h-8 rounded-lg border border-border bg-background px-2 text-xs"
                        value={colSort}
                        onChange={e => {
                          setColSort(e.target.value)
                          setColPage(1)
                        }}
                      >
                        <option value="updated">最近更新</option>
                        <option value="new">最新创建</option>
                        <option value="items">条目最多</option>
                        <option value="followers">关注最多</option>
                        <option value="unlocks">解锁最多</option>
                      </select>
                      <select
                        className="h-8 rounded-lg border border-border bg-background px-2 text-xs"
                        value={colItemsRange}
                        onChange={e => {
                          setColItemsRange(e.target.value)
                          setColPage(1)
                        }}
                      >
                        <option value="">全部规模</option>
                        <option value="1-9">1–9 条</option>
                        <option value="10-29">10–29 条</option>
                        <option value="30+">30 条以上</option>
                      </select>
                      <select
                        className="h-8 rounded-lg border border-border bg-background px-2 text-xs"
                        value={colUpdatedDays}
                        onChange={e => {
                          setColUpdatedDays(e.target.value)
                          setColPage(1)
                        }}
                      >
                        <option value="">全部时间</option>
                        <option value="7">近 7 天更新</option>
                        <option value="30">近 30 天更新</option>
                        <option value="365">近 1 年更新</option>
                      </select>
                    </div>

                    {colError && (
                      <div className="rounded-lg border border-rose-500/30 bg-rose-500/10 px-3 py-2 text-xs text-rose-600 dark:text-rose-400">
                        {colError}
                      </div>
                    )}

                    {colLoading ? (
                      <div className="flex items-center justify-center gap-2 py-14 text-xs text-muted-foreground">
                        <Loader2 className="h-4 w-4 animate-spin" />
                        正在加载片单列表...
                      </div>
                    ) : colItems.length === 0 ? (
                      <p className="py-14 text-center text-xs text-muted-foreground">没有符合条件的公开片单</p>
                    ) : (
                      <div className="grid gap-3 sm:grid-cols-2">
                        {colItems.map(col => (
                          <button
                            key={col.id}
                            type="button"
                            onClick={() => void openCollectionDetail(col)}
                            className="flex gap-3 rounded-xl border border-border bg-card p-3.5 text-left transition-colors hover:border-primary/50 hover:bg-muted/30 cursor-pointer"
                          >
                            {col.cover_url ? (
                              <img
                                src={col.cover_url}
                                alt={col.title}
                                className="h-20 w-16 shrink-0 rounded-lg object-cover border border-border"
                              />
                            ) : (
                              <div className="flex h-20 w-16 shrink-0 items-center justify-center rounded-lg border border-border bg-muted/50 text-muted-foreground">
                                <ListVideo className="h-5 w-5" />
                              </div>
                            )}
                            <div className="min-w-0 flex-1">
                              <div className="line-clamp-1 text-xs font-semibold text-foreground">{col.title}</div>
                              {col.description && (
                                <p className="mt-1 line-clamp-2 text-[11px] text-muted-foreground">
                                  {col.description}
                                </p>
                              )}
                              <div className="mt-2 flex flex-wrap items-center gap-2 text-[10px] text-muted-foreground">
                                <Badge variant="outline" className="px-1.5 py-0 text-[10px]">
                                  {col.item_count} 条资源
                                </Badge>
                                {col.owner_nickname && <span>by {col.owner_nickname}</span>}
                                <span>关注 {col.follower_count}</span>
                                <span>解锁 {col.unlock_count}</span>
                                {col.updated_at && <span>更新 {formatDateShort(col.updated_at)}</span>}
                              </div>
                            </div>
                          </button>
                        ))}
                      </div>
                    )}

                    {colTotalPages > 1 && (
                      <div className="flex items-center justify-between border-t border-border pt-3 text-xs text-muted-foreground">
                        <span>
                          共 {colTotal} 个片单 · 第 {colPage} / {colTotalPages} 页
                        </span>
                        <div className="flex items-center gap-1.5">
                          <Button
                            size="sm"
                            variant="outline"
                            className="h-7 px-2 text-xs"
                            disabled={colPage <= 1 || colLoading}
                            onClick={() => setColPage(p => Math.max(1, p - 1))}
                          >
                            <ChevronLeft className="h-3.5 w-3.5" />
                            上一页
                          </Button>
                          <Button
                            size="sm"
                            variant="outline"
                            className="h-7 px-2 text-xs"
                            disabled={colPage >= colTotalPages || colLoading}
                            onClick={() => setColPage(p => Math.min(colTotalPages, p + 1))}
                          >
                            下一页
                            <ChevronRight className="h-3.5 w-3.5" />
                          </Button>
                        </div>
                      </div>
                    )}
                  </div>
                )}
              </>
            )}
          </div>
        </DialogContent>
      </Dialog>

      {/* Explicit Unlock Confirmation Modal (Big Packages & Paid Shares) */}
      <Dialog open={Boolean(unlockConfirm)} onOpenChange={open => !open && setUnlockConfirm(null)}>
        <DialogContent className="max-w-md">
          <DialogHeader>
            <DialogTitle className="flex items-center gap-2 text-sm">
              <AlertTriangle className="h-4 w-4 text-amber-500" />
              {unlockConfirm?.isBigPackage ? "确认解锁大包资源" : "确认消耗积分解锁"}
            </DialogTitle>
            <DialogDescription className="text-xs">
              解锁成功后会缓存到本地，同一分享再次使用不会重复扣分。
            </DialogDescription>
          </DialogHeader>
          {unlockConfirm && (
            <div className="space-y-3 text-xs">
              <div className="rounded-lg border border-border bg-muted/40 p-3">
                <div className="font-medium text-foreground">{unlockConfirm.title}</div>
                <div className="mt-1.5 flex flex-wrap items-center gap-2">
                  <Badge variant="warning">消耗 {unlockConfirm.cost} 积分</Badge>
                  {unlockConfirm.isBigPackage && <Badge variant="blue">消耗 1 次今日大包额度</Badge>}
                </div>
              </div>
              {unlockConfirm.isBigPackage && (
                <p className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-700 dark:text-amber-300">
                  大包解锁同时占用 1 次今日普通解锁次数与 1 次今日大包解锁额度（多数账号每日大包仅 1 次，网页/API/TG 共享）。
                </p>
              )}
              {entitlements && entitlements.accounts.length > 1 && (
                <div className="space-y-1">
                  <label className="text-[11px] font-medium text-foreground">执行解锁的账号</label>
                  <select
                    className="h-8 w-full rounded-lg border border-border bg-background px-2.5 text-xs"
                    value={preferredAccount}
                    onChange={e => setPreferredAccount(e.target.value)}
                  >
                    <option value="">自动负载均衡选择（推荐，自动避开额度耗尽账号）</option>
                    {entitlements.accounts.map(acc => (
                      <option key={acc.account_key} value={acc.account_key} disabled={!acc.ok}>
                        {acc.account_label} · 积分 {acc.points ?? "-"} ·{" "}
                        {unlockConfirm.isBigPackage
                          ? `大包余 ${formatQuotaNumber(acc.entitlements?.big_package_daily_remaining)}`
                          : `普通余 ${formatQuotaNumber(acc.entitlements?.unlock_daily_remaining)}`}
                      </option>
                    ))}
                  </select>
                </div>
              )}
            </div>
          )}
          <DialogFooter>
            <Button type="button" variant="outline" size="sm" onClick={() => setUnlockConfirm(null)}>
              取消
            </Button>
            <Button
              type="button"
              size="sm"
              onClick={() => {
                if (!unlockConfirm) return
                const target = unlockConfirm
                const chosenAcc = preferredAccount
                setUnlockConfirm(null)
                void executeUnlockAndAction(target, chosenAcc)
              }}
            >
              确认解锁{unlockConfirm?.mode === "transfer" ? "并转存 115" : "并复制"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}
