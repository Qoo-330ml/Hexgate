import { useCallback, useEffect, useMemo, useState } from "react"
import { useNavigate } from "react-router-dom"
import {
  AlertTriangle,
  ArrowDown,
  ArrowUp,
  ArrowUpCircle,
  Brain,
  CheckCircle2,
  Clock,
  Film,
  FlaskConical,
  Link2,
  Pause,
  Pencil,
  Play,
  Plus,
  RefreshCw,
  RotateCcw,
  Search,
  ShieldAlert,
  SlidersHorizontal,
  Sparkles,
  Trash2,
  Tv,
  Zap,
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
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { EmptyState } from "@/components/ui/empty-state"
import { SegmentedControl } from "@/components/ui/segmented-control"
import SlidePanel from "@/components/SlidePanel"
import CandidatesPanel from "./subscriptions/CandidatesPanel"
import type {
  CandidateEvalMatch,
  DiscoverCard,
  HealthReport,
  PinnedShare,
  PrepareSeasonSummary,
  PrepareSubscriptionResult,
  RuleSetView,
  SmartMemoryView,
  SmartPolicy,
  StorageOption,
  SubscriptionActivity,
  SubscriptionDetail,
  SubscriptionSummary,
} from "./subscriptions/types"

const DEFAULT_DELIVERY_ORDER = [
  "pinned_share",
  "cloud_share",
  "hexpool_rapid",
  "cloud_offline",
  "pt_upload",
]

const DEFAULT_SMART_POLICY: SmartPolicy = {
  target_resolution: "2160p",
  target_source: "web-dl",
  strict_resolution: false,
  allow_upgrade: true,
  watchable_languages: ["zh"],
  movie_wait_hours: 12,
  episode_wait_hours: 4,
  exclude_dv_p5: true,
}

function parseWaitHoursInput(raw: string): number {
  if (raw.trim() === "") return 0
  const n = Math.floor(Number(raw))
  return Number.isFinite(n) && n >= 0 ? n : 0
}

const DELIVERY_LABELS: Record<string, string> = {
  pinned_share: "L1 分享追更",
  cloud_share: "L2 云分享直存",
  hexpool_rapid: "L3 HexPool 秒传",
  cloud_offline: "L4 云离线",
  pt_upload: "L5 PT 暂存入云",
}

const TMDB_IMAGE_BASE = "https://image.tmdb.org/t/p/w342"

function formatCountdown(iso?: string) {
  if (!iso) return ""
  const target = new Date(iso).getTime()
  if (Number.isNaN(target)) return ""
  const diffMin = Math.round((target - Date.now()) / 60000)
  const clock = new Date(target).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })
  if (diffMin <= 0) return `即将触发 (${clock})`
  if (diffMin < 60) return `约 ${diffMin} 分钟后 (${clock})`
  const h = Math.floor(diffMin / 60)
  const m = diffMin % 60
  return `约 ${h}h${m > 0 ? `${m}m` : ""} 后 (${clock})`
}

function statusBadge(status: string) {
  switch (status) {
    case "active":
      return <Badge className="bg-emerald-500/15 text-emerald-600 dark:text-emerald-400 border-emerald-500/30">追更中</Badge>
    case "paused":
      return <Badge variant="default">已暂停</Badge>
    case "completed":
      return <Badge className="bg-sky-500/15 text-sky-600 dark:text-sky-400 border-sky-500/30">已收齐</Badge>
    default:
      return <Badge variant="outline">{status}</Badge>
  }
}

function wantedCellClass(status: string, inScope: boolean) {
  if (!inScope) return "bg-muted/40 text-muted-foreground/60 border-border/50"
  switch (status) {
    case "fulfilled":
      return "bg-emerald-500/20 text-emerald-700 dark:text-emerald-300 border-emerald-500/40"
    case "waiting":
    case "awaiting_subtitles":
      return "bg-amber-500/20 text-amber-700 dark:text-amber-300 border-amber-500/40"
    case "grabbed":
    case "downloading":
    case "uploading":
    case "organizing":
      return "bg-sky-500/20 text-sky-700 dark:text-sky-300 border-sky-500/40"
    case "failed":
      return "bg-rose-500/20 text-rose-700 dark:text-rose-300 border-rose-500/40"
    default:
      return "bg-secondary/60 text-foreground border-border"
  }
}

export default function SubscriptionsPage({ embedded = false }: { embedded?: boolean } = {}) {
  const { toast } = useToast()
  const navigate = useNavigate()

  const [activeTab, setActiveTab] = useState<"subs" | "candidates">("subs")
  const [health, setHealth] = useState<HealthReport | null>(null)
  const [healthExpanded, setHealthExpanded] = useState(false)
  const [subscriptions, setSubscriptions] = useState<SubscriptionSummary[]>([])
  const [statusFilter, setStatusFilter] = useState<string>("all")
  const [loading, setLoading] = useState(true)
  const [storages, setStorages] = useState<StorageOption[]>([])
  const [rules, setRules] = useState<RuleSetView[]>([])
  const [schedulerEnabled, setSchedulerEnabled] = useState(true)
  const [schedulerSaving, setSchedulerSaving] = useState(false)

  // Detail Phase 2 actions (search now, pinned share watch, wanted grab now)
  const [searchingSub, setSearchingSub] = useState(false)
  const [watchingShare, setWatchingShare] = useState(false)
  const [newShareURL, setNewShareURL] = useState("")
  const [newShareCode, setNewShareCode] = useState("")
  const [grabbingWantedId, setGrabbingWantedId] = useState<number>(0)
  const [reselectingWantedId, setReselectingWantedId] = useState<number>(0)
  const [restoringDeletionId, setRestoringDeletionId] = useState<number>(0)

  // Discover search state
  const [searchQuery, setSearchQuery] = useState("")
  const [searchKind, setSearchKind] = useState<string>("multi")
  const [searching, setSearching] = useState(false)
  const [discoverResults, setDiscoverResults] = useState<DiscoverCard[]>([])

  // Prepare / Create modal state
  const [prepareOpen, setPrepareOpen] = useState(false)
  const [preparing, setPreparing] = useState(false)
  const [prepareData, setPrepareData] = useState<PrepareSubscriptionResult | null>(null)
  const [createMode, setCreateMode] = useState<"smart" | "rule">("smart")
  const [createRuleId, setCreateRuleId] = useState<number>(0)
  const [createSeasons, setCreateSeasons] = useState<number[]>([])
  const [createFollowFuture, setCreateFollowFuture] = useState(true)
  const [createUpgrade, setCreateUpgrade] = useState(true)
  const [createStorageId, setCreateStorageId] = useState("")
  const [createSubmitting, setCreateSubmitting] = useState(false)

  // Detail slide panel
  const [detailOpen, setDetailOpen] = useState(false)
  const [detailLoading, setDetailLoading] = useState(false)
  const [detail, setDetail] = useState<SubscriptionDetail | null>(null)
  const [activities, setActivities] = useState<SubscriptionActivity[]>([])

  // Edit Subscription dialog
  const [editOpen, setEditOpen] = useState(false)
  const [editLoading, setEditLoading] = useState(false)
  const [editSubmitting, setEditSubmitting] = useState(false)
  const [editTarget, setEditTarget] = useState<SubscriptionDetail | null>(null)
  const [editMode, setEditMode] = useState<"smart" | "rule">("smart")
  const [editRuleId, setEditRuleId] = useState<number>(0)
  const [editSmartPolicy, setEditSmartPolicy] = useState<SmartPolicy>(DEFAULT_SMART_POLICY)
  const [editLangInput, setEditLangInput] = useState("zh")
  const [editSeasons, setEditSeasons] = useState<number[]>([])
  const [editFollowFuture, setEditFollowFuture] = useState(true)
  const [editUpgrade, setEditUpgrade] = useState(true)
  const [editStorageId, setEditStorageId] = useState("")
  const [editDeliveryOrder, setEditDeliveryOrder] = useState<string[]>(DEFAULT_DELIVERY_ORDER)

  // Smart Memory dialog
  const [memoryOpen, setMemoryOpen] = useState(false)
  const [memory, setMemory] = useState<SmartMemoryView | null>(null)
  const [memorySaving, setMemorySaving] = useState(false)
  const [langInput, setLangInput] = useState("zh")

  // Rule Sets dialog
  const [rulesOpen, setRulesOpen] = useState(false)
  const [newRuleName, setNewRuleName] = useState("")
  const [newRuleKind, setNewRuleKind] = useState("")
  const [newRuleCountries, setNewRuleCountries] = useState("")
  const [newRuleGenres, setNewRuleGenres] = useState("")
  const [newRuleRes, setNewRuleRes] = useState("2160p,1080p")
  const [newRuleHDR, setNewRuleHDR] = useState("HDR10,DV,SDR")
  const [newRuleExcludeDVP5, setNewRuleExcludeDVP5] = useState(true)
  const [newRuleFreeOnly, setNewRuleFreeOnly] = useState(false)
  const [newRuleExcludeHR, setNewRuleExcludeHR] = useState(true)

  // Matcher playground dialog
  const [evalOpen, setEvalOpen] = useState(false)
  const [evalTitle, setEvalTitle] = useState("")
  const [evalSubtitle, setEvalSubtitle] = useState("")
  const [evalSourceKind, setEvalSourceKind] = useState("cloud_share")
  const [evalMatches, setEvalMatches] = useState<CandidateEvalMatch[] | null>(null)
  const [evalLoading, setEvalLoading] = useState(false)

  const notify = useCallback((variant: "success" | "error", text: string) => {
    toast({ variant, text })
  }, [toast])

  const loadBase = useCallback(async () => {
    setLoading(true)
    try {
      const [subRes, healthRes, ruleRes, storageRes, settingsRes] = await Promise.all([
        apiFetch(`/api/subscriptions?status=${encodeURIComponent(statusFilter)}`),
        apiFetch("/api/subscriptions/health"),
        apiFetch("/api/subscription-rules"),
        apiFetch("/api/storages"),
        apiFetch("/api/subscriptions/settings"),
      ])
      if (subRes.ok) {
        const d = await subRes.json()
        setSubscriptions(Array.isArray(d.subscriptions) ? d.subscriptions : [])
      }
      if (healthRes.ok) {
        setHealth(await healthRes.json())
      }
      if (ruleRes.ok) {
        const d = await ruleRes.json()
        setRules(Array.isArray(d.rules) ? d.rules : [])
      }
      if (settingsRes.ok) {
        const d = await settingsRes.json()
        if (typeof d?.data?.scheduler_enabled === "boolean") {
          setSchedulerEnabled(d.data.scheduler_enabled)
        }
      }
      if (storageRes.ok) {
        const d = await storageRes.json()
        const raw = Array.isArray(d.storages) ? d.storages : Array.isArray(d.data) ? d.data : []
        setStorages(
          raw.map((s: Record<string, unknown>) => ({
            id: String(s.id || s.name || ""),
            name: String(s.name || s.id || ""),
            type: String(s.type || "storage"),
            enabled: Boolean(s.enabled ?? true),
          })).filter((s: StorageOption) => s.id && s.enabled)
        )
      }
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setLoading(false)
    }
  }, [notify, statusFilter])

  useEffect(() => {
    void loadBase()
  }, [loadBase])

  const handleDiscover = async (e?: React.FormEvent) => {
    e?.preventDefault()
    const q = searchQuery.trim()
    if (!q) return
    setSearching(true)
    try {
      const res = await apiFetch(`/api/discover/search?q=${encodeURIComponent(q)}&kind=${encodeURIComponent(searchKind)}`)
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "检索失败")
      setDiscoverResults(Array.isArray(data.results) ? data.results : [])
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setSearching(false)
    }
  }

  const openPrepare = async (kind: "movie" | "tv", tmdbID: number) => {
    setPrepareOpen(true)
    setPreparing(true)
    setPrepareData(null)
    try {
      const res = await apiFetch("/api/subscriptions/prepare", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ kind, tmdb_id: tmdbID }),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "预检失败")
      const prep = data as PrepareSubscriptionResult
      setPrepareData(prep)
      setCreateMode("smart")
      setCreateRuleId(prep.matched_rule_set_id || (rules[0]?.id ?? 0))
      setCreateSeasons(prep.seasons.map(s => s.season_number))
      setCreateFollowFuture(prep.kind === "tv")
      setCreateUpgrade(prep.smart_policy?.allow_upgrade ?? true)
      setCreateStorageId(prep.default_storage_id || storages[0]?.id || "")
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
      setPrepareOpen(false)
    } finally {
      setPreparing(false)
    }
  }

  const submitCreateSubscription = async () => {
    if (!prepareData) return
    setCreateSubmitting(true)
    try {
      const res = await apiFetch("/api/subscriptions", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          kind: prepareData.kind,
          tmdb_id: prepareData.tmdb_id,
          selection_mode: createMode,
          rule_set_id: createMode === "rule" && createRuleId > 0 ? createRuleId : undefined,
          smart_policy: createMode === "smart" ? prepareData.smart_policy : undefined,
          seasons: prepareData.kind === "tv" ? createSeasons : undefined,
          follow_future: prepareData.kind === "tv" ? createFollowFuture : false,
          target_storage_id: createStorageId,
          delivery_order: prepareData.default_delivery_order,
          upgrade_enabled: createUpgrade,
        }),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "创建订阅失败")
      notify("success", data.reused ? `已复用现有订阅《${prepareData.title}》` : `已创建订阅《${prepareData.title}》`)
      setPrepareOpen(false)
      setDiscoverResults([])
      await loadBase()
      if (data.subscription?.id) {
        void openDetail(data.subscription.id)
      }
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setCreateSubmitting(false)
    }
  }

  const openDetail = async (id: number) => {
    setDetailOpen(true)
    setDetailLoading(true)
    try {
      const [detRes, actRes] = await Promise.all([
        apiFetch(`/api/subscriptions/${id}`),
        apiFetch(`/api/subscriptions/${id}/activities?limit=30`),
      ])
      if (!detRes.ok) {
        const errData = await detRes.json().catch(() => ({}))
        setDetailOpen(false)
        throw new Error(errData.error || `加载订阅详情失败 (HTTP ${detRes.status})`)
      }
      const d = await detRes.json()
      setDetail(d.subscription || null)
      if (actRes.ok) {
        const a = await actRes.json()
        setActivities(Array.isArray(a.activities) ? a.activities : [])
      }
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setDetailLoading(false)
    }
  }

  const hydrateEditForm = useCallback((sub: SubscriptionDetail) => {
    setEditTarget(sub)
    setEditMode(sub.selection_mode === "rule" ? "rule" : "smart")
    setEditRuleId(sub.rule_set_id || (rules[0]?.id ?? 0))
    const basePol: SmartPolicy = {
      ...DEFAULT_SMART_POLICY,
      ...(memory?.defaults || {}),
      ...(sub.smart_policy || {}),
      allow_upgrade: sub.upgrade_enabled,
    }
    setEditSmartPolicy(basePol)
    const langs = basePol.watchable_languages && basePol.watchable_languages.length > 0
      ? basePol.watchable_languages
      : ["zh"]
    setEditLangInput(langs.join(","))
    setEditSeasons(Array.isArray(sub.seasons) ? [...sub.seasons].sort((a, b) => a - b) : [])
    setEditFollowFuture(Boolean(sub.follow_future))
    setEditUpgrade(Boolean(sub.upgrade_enabled))
    setEditStorageId(sub.target_storage_id || "")
    const order = Array.isArray(sub.delivery_order) && sub.delivery_order.length > 0
      ? [...sub.delivery_order]
      : [...DEFAULT_DELIVERY_ORDER]
    setEditDeliveryOrder(order)
  }, [memory, rules])

  const openEditSubscription = async (subOrId: SubscriptionDetail | number) => {
    setEditOpen(true)
    if (typeof subOrId !== "number") {
      setEditLoading(false)
      hydrateEditForm(subOrId)
      return
    }
    setEditLoading(true)
    setEditTarget(null)
    try {
      const res = await apiFetch(`/api/subscriptions/${subOrId}`)
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "加载订阅配置失败")
      if (!data.subscription) throw new Error("订阅不存在")
      hydrateEditForm(data.subscription as SubscriptionDetail)
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
      setEditOpen(false)
    } finally {
      setEditLoading(false)
    }
  }

  const moveEditDeliveryStep = (index: number, delta: -1 | 1) => {
    setEditDeliveryOrder(prev => {
      const nextIdx = index + delta
      if (nextIdx < 0 || nextIdx >= prev.length) return prev
      const copy = [...prev]
      const [item] = copy.splice(index, 1)
      copy.splice(nextIdx, 0, item)
      return copy
    })
  }

  const submitEditSubscription = async () => {
    if (!editTarget) return
    setEditSubmitting(true)
    try {
      const langs = editLangInput.split(",").map(s => s.trim()).filter(Boolean)
      const payload: Record<string, unknown> = {
        selection_mode: editMode,
        target_storage_id: editStorageId,
        delivery_order: editDeliveryOrder,
        upgrade_enabled: editUpgrade,
      }
      if (editMode === "rule") {
        if (editRuleId > 0) {
          payload.rule_set_id = editRuleId
        }
      } else {
        payload.smart_policy = {
          ...editSmartPolicy,
          allow_upgrade: editUpgrade,
          watchable_languages: langs.length > 0 ? langs : ["zh"],
        }
      }
      if (editTarget.kind === "tv") {
        payload.seasons = editSeasons
        payload.follow_future = editFollowFuture
      }

      const res = await apiFetch(`/api/subscriptions/${editTarget.id}`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "更新订阅失败")
      notify("success", `已更新订阅《${editTarget.title}》配置并重新对账`)
      setEditOpen(false)
      if (detail?.id === editTarget.id && data.subscription) {
        setDetail(data.subscription)
        const actRes = await apiFetch(`/api/subscriptions/${editTarget.id}/activities?limit=30`)
        if (actRes.ok) {
          const a = await actRes.json()
          setActivities(Array.isArray(a.activities) ? a.activities : [])
        }
      }
      await loadBase()
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setEditSubmitting(false)
    }
  }

  const editAvailableSeasons = useMemo<PrepareSeasonSummary[]>(() => {
    if (!editTarget || editTarget.kind !== "tv") return []
    if (editTarget.available_seasons && editTarget.available_seasons.length > 0) {
      return editTarget.available_seasons
    }
    const seasonSet = new Map<number, PrepareSeasonSummary>()
    for (const sn of editTarget.seasons || []) {
      if (sn > 0) {
        seasonSet.set(sn, { season_number: sn, name: `第 ${sn} 季`, episode_count: 0, aired_count: 0, emby_owned: 0 })
      }
    }
    for (const w of editTarget.wanted_items || []) {
      if (w.season_number <= 0) continue
      const existing = seasonSet.get(w.season_number) || {
        season_number: w.season_number,
        name: `第 ${w.season_number} 季`,
        episode_count: 0,
        aired_count: 0,
        emby_owned: 0,
      }
      existing.episode_count += 1
      if (w.emby_synced) existing.emby_owned += 1
      seasonSet.set(w.season_number, existing)
    }
    return Array.from(seasonSet.values()).sort((a, b) => a.season_number - b.season_number)
  }, [editTarget])

  const togglePause = async (sub: SubscriptionSummary) => {
    const action = sub.status === "paused" ? "resume" : "pause"
    try {
      const res = await apiFetch(`/api/subscriptions/${sub.id}/${action}`, { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "操作失败")
      notify("success", action === "pause" ? "已暂停订阅" : "已恢复订阅")
      await loadBase()
      if (detail?.id === sub.id) {
        void openDetail(sub.id)
      }
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    }
  }

  const handleDeleteSub = async (id: number) => {
    try {
      const res = await apiFetch(`/api/subscriptions/${id}`, { method: "DELETE" })
      if (!res.ok) {
        const data = await res.json()
        throw new Error(data.error || "删除失败")
      }
      notify("success", "订阅已删除")
      if (detail?.id === id) {
        setDetailOpen(false)
        setDetail(null)
      }
      await loadBase()
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    }
  }

  const handleEpisodeFloor = async (subId: number, seasonNumber: number, floor: number, dismiss: boolean) => {
    try {
      const res = await apiFetch(`/api/subscriptions/${subId}/episode-floor`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ season_number: seasonNumber, floor, dismiss }),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "操作失败")
      notify("success", dismiss ? "已忽略提示" : `已将第 ${seasonNumber} 季扩展至至少 ${floor} 集`)
      setDetail(data.subscription)
      await loadBase()
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    }
  }

  const openSmartMemory = async () => {
    setMemoryOpen(true)
    try {
      const res = await apiFetch("/api/subscriptions/smart-memory")
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "加载智能记忆失败")
      setMemory(data)
      setLangInput((data.watchable_languages || ["zh"]).join(","))
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    }
  }

  const saveSmartMemory = async () => {
    if (!memory) return
    setMemorySaving(true)
    try {
      const langs = langInput.split(",").map(s => s.trim()).filter(Boolean)
      const payload: SmartMemoryView = {
        ...memory,
        watchable_languages: langs.length > 0 ? langs : ["zh"],
      }
      const res = await apiFetch("/api/subscriptions/smart-memory", {
        method: "PATCH",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "保存失败")
      setMemory(data)
      notify("success", `智能记忆已保存（修订 v${data.revision}）`)
      setMemoryOpen(false)
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setMemorySaving(false)
    }
  }

  const handleCreateRule = async () => {
    if (!newRuleName.trim()) {
      notify("error", "请填写规则组名称")
      return
    }
    try {
      const scope: RuleSetView["scope"] = {}
      if (newRuleKind) scope.kinds = [newRuleKind]
      const countries = newRuleCountries.split(",").map(s => s.trim().toUpperCase()).filter(Boolean)
      if (countries.length) scope.origin_countries = countries
      const genres = newRuleGenres.split(",").map(s => Number(s.trim())).filter(n => Number.isFinite(n) && n > 0)
      if (genres.length) scope.genre_ids = genres

      const res = await apiFetch("/api/subscription-rules", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          name: newRuleName.trim(),
          priority: 20,
          scope,
          spec: {
            resolutions: newRuleRes.split(",").map(s => s.trim()).filter(Boolean),
            hdr_allowed: newRuleHDR.split(",").map(s => s.trim()).filter(Boolean),
            exclude_dv_p5: newRuleExcludeDVP5,
            free_only: newRuleFreeOnly,
            exclude_hr: newRuleExcludeHR,
          },
          upgrade_enabled: true,
          upgrade_ladder: ["resolution", "source"],
        }),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "创建规则组失败")
      notify("success", `规则组「${newRuleName.trim()}」已保存`)
      setNewRuleName("")
      await loadBase()
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    }
  }

  const handleDeleteRule = async (id: number) => {
    try {
      const res = await apiFetch(`/api/subscription-rules/${id}`, { method: "DELETE" })
      if (!res.ok) throw new Error("删除规则组失败")
      notify("success", "规则组已删除")
      await loadBase()
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    }
  }

  const handleEvaluateCandidate = async () => {
    if (!evalTitle.trim()) return
    setEvalLoading(true)
    try {
      const res = await apiFetch("/api/subscriptions/candidates/evaluate", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          source_kind: evalSourceKind,
          provider: evalSourceKind === "torrent" ? "pt-demo" : "115",
          title: evalTitle.trim(),
          subtitle: evalSubtitle.trim(),
        }),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "匹配演练失败")
      setEvalMatches(Array.isArray(data.matches) ? data.matches : [])
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setEvalLoading(false)
    }
  }

  const handleSearchSubscriptionNow = async (subId: number) => {
    setSearchingSub(true)
    try {
      const res = await apiFetch(`/api/subscriptions/${subId}/search-now`, { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "立即搜源失败")
      notify(
        "success",
        `已检索 ${data.queried_sources || 0} 个源（${data.fetched_items || 0} 条结果，命中 ${data.matched_items || 0} 条），投递 ${data.dispatched_units || 0} 单元`
      )
      await Promise.all([openDetail(subId), loadBase()])
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setSearchingSub(false)
    }
  }

  const handleWatchSharesNow = async (subId: number) => {
    setWatchingShare(true)
    try {
      const res = await apiFetch(`/api/subscriptions/${subId}/share-watch-now`, { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "固定分享追更失败")
      notify(
        "success",
        `已检查 ${data.checked_shares || 0} 条分享链，增量秒存 ${data.transferred_units || 0} 单元${data.relinked_shares ? `（自动换链 ${data.relinked_shares} 条）` : ""}`
      )
      await Promise.all([openDetail(subId), loadBase()])
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setWatchingShare(false)
    }
  }

  const handleSavePinnedShares = async (subId: number, nextShares: PinnedShare[]) => {
    try {
      const res = await apiFetch(`/api/subscriptions/${subId}`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ pinned_shares: nextShares }),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "更新固定分享失败")
      notify("success", "固定分享追更列表已更新")
      await openDetail(subId)
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    }
  }

  const handleAddPinnedShare = async () => {
    if (!detail || !newShareURL.trim()) return
    const current = detail.pinned_shares || []
    const next: PinnedShare[] = [
      ...current,
      { url: newShareURL.trim(), receive_code: newShareCode.trim(), status: "active" },
    ]
    await handleSavePinnedShares(detail.id, next)
    setNewShareURL("")
    setNewShareCode("")
  }

  const handleGrabWantedNow = async (subId: number, wantedId: number) => {
    setGrabbingWantedId(wantedId)
    try {
      const res = await apiFetch(`/api/subscriptions/${subId}/wanted/${wantedId}/grab-now`, { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "单集抓取失败")
      notify("success", `单集抓取完成：命中 ${data.matched_items || 0} 条，投递 ${data.dispatched_units || 0} 单元`)
      await Promise.all([openDetail(subId), loadBase()])
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setGrabbingWantedId(0)
    }
  }

  const handleReselectWanted = async (subId: number, wantedId: number) => {
    setReselectingWantedId(wantedId)
    try {
      const res = await apiFetch(`/api/subscriptions/${subId}/wanted/${wantedId}/reselect`, { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "重选失败")
      notify("success", "已拉黑旧候选并重置工单为待选状态")
      if (data.subscription) setDetail(data.subscription)
      await loadBase()
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setReselectingWantedId(0)
    }
  }

  const handleToggleScheduler = async (nextEnabled: boolean) => {
    setSchedulerSaving(true)
    try {
      const res = await apiFetch("/api/subscriptions/settings", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ scheduler_enabled: nextEnabled }),
      })
      const data = await res.json().catch(() => ({}))
      if (!res.ok) throw new Error(data.error || "更新后台巡检状态失败")
      setSchedulerEnabled(Boolean(data?.data?.scheduler_enabled ?? nextEnabled))
      notify(
        "success",
        nextEnabled
          ? "已开启后台自动巡检（PT 完成入云、RSS 轮询与定时补搜将在 1 分钟内生效）"
          : "已暂停后台自动巡检（仅保留手动触发）"
      )
      const healthRes = await apiFetch("/api/subscriptions/health")
      if (healthRes.ok) {
        setHealth(await healthRes.json())
      }
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setSchedulerSaving(false)
    }
  }

  const handleToggleUpgrade = async (sub: SubscriptionDetail, enabled: boolean) => {
    try {
      const res = await apiFetch(`/api/subscriptions/${sub.id}`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ upgrade_enabled: enabled }),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "更新洗版策略失败")
      notify("success", enabled ? "已开启无痛洗版（旧文件进延迟回收站）" : "已关闭自动洗版")
      if (data.subscription) setDetail(data.subscription)
      await loadBase()
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    }
  }

  const handleRestoreUpgradeDeletion = async (deletionId: number) => {
    setRestoringDeletionId(deletionId)
    try {
      const res = await apiFetch(`/api/deletions/pending/${deletionId}/restore`, { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "恢复失败")
      notify("success", `已从延迟回收站恢复旧云端文件 (#${deletionId})，取消自动清理`)
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setRestoringDeletionId(0)
    }
  }

  const waitingOrUpgradingItems = useMemo(() => {
    if (!detail) return []
    return detail.wanted_items.filter(
      w =>
        w.in_scope &&
        (w.status === "waiting" ||
          w.status === "awaiting_subtitles" ||
          w.selection_state?.upgrade_pending ||
          Boolean(w.selection_state?.pending_deletion_id))
    )
  }, [detail])

  const groupedWanted = useMemo(() => {
    if (!detail) return []
    const map = new Map<number, typeof detail.wanted_items>()
    for (const w of detail.wanted_items) {
      const list = map.get(w.season_number) || []
      list.push(w)
      map.set(w.season_number, list)
    }
    return Array.from(map.entries()).sort((a, b) => a[0] - b[0])
  }, [detail])

  return (
    <div className="space-y-5">
      {/* Header / Compact Action Strip */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        {embedded ? (
          <p className="text-xs text-muted-foreground">
            五级云优先（分享追更 / 多源网盘 / HexPool 秒传 / 云离线 / PT 兜底）· 所有 STRM 均指向云端网盘
          </p>
        ) : (
          <div>
            <h1 className="text-xl font-semibold tracking-tight text-foreground">资源订阅</h1>
            <p className="mt-1 text-xs text-muted-foreground">
              Cloud-First 五级云优先（分享追更 / 多源网盘 / HexPool 秒传 / 云离线 / PT 兜底）· 所有 STRM 永远指向云端网盘
            </p>
          </div>
        )}
        <div className="flex flex-wrap items-center gap-2">
          <div
            className={`flex items-center gap-2 rounded-full border px-2.5 py-1 text-xs ${
              schedulerEnabled
                ? "border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300"
                : "border-amber-500/35 bg-amber-500/10 text-amber-700 dark:text-amber-300"
            }`}
            title="控制订阅后台每分钟巡检：PT 下载完成自动上传整理、RSS/TG 被动源轮询、固定分享追更与定时补搜"
          >
            <span
              className={`h-1.5 w-1.5 rounded-full ${
                schedulerEnabled ? "bg-emerald-500" : "bg-amber-500"
              }`}
            />
            <span className="font-medium">{schedulerEnabled ? "自动巡检中" : "自动巡检已暂停"}</span>
            <Switch
              checked={schedulerEnabled}
              disabled={schedulerSaving}
              onCheckedChange={checked => void handleToggleScheduler(checked)}
            />
          </div>
          <Button variant="outline" size="xs" onClick={() => setEvalOpen(true)}>
            <FlaskConical className="h-3.5 w-3.5" />
            匹配演练
          </Button>
          <Button variant="outline" size="xs" onClick={() => void openSmartMemory()}>
            <Brain className="h-3.5 w-3.5" />
            智能记忆
          </Button>
          <Button variant="outline" size="xs" onClick={() => setRulesOpen(true)}>
            <SlidersHorizontal className="h-3.5 w-3.5" />
            规则组 ({rules.length})
          </Button>
          <Button variant="ghost" size="xs" onClick={() => void loadBase()} disabled={loading}>
            <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
          </Button>
        </div>
      </div>

      {/* Pipeline Health Strip */}
      {health && (
        <div
          className={`rounded-2xl border px-4 py-3 text-xs transition-colors ${
            health.status === "error"
              ? "border-destructive/30 bg-destructive/8"
              : health.status === "warn"
                ? "border-warning/30 bg-warning/10"
                : "border-success/25 bg-success/8"
          }`}
        >
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex items-center gap-2">
              {health.status === "ok" ? (
                <CheckCircle2 className="h-4 w-4 text-emerald-500 shrink-0" />
              ) : health.status === "warn" ? (
                <AlertTriangle className="h-4 w-4 text-amber-500 shrink-0" />
              ) : (
                <ShieldAlert className="h-4 w-4 text-rose-500 shrink-0" />
              )}
              <span className="font-medium text-foreground">全链路联合体检：</span>
              <span className="text-muted-foreground">{health.narrative}</span>
            </div>
            <Button variant="ghost" size="sm" className="h-7 px-2 text-xs" onClick={() => setHealthExpanded(v => !v)}>
              {healthExpanded ? "收起明细" : `查看 ${health.checks.length} 项检查`}
            </Button>
          </div>
          {healthExpanded && (
            <div className="mt-3 grid gap-2 border-t border-border/60 pt-3 sm:grid-cols-2">
              {health.checks.map(chk => (
                <div key={chk.key} className="flex items-start justify-between gap-2 rounded-md border border-border/60 bg-background/80 p-2.5">
                  <div>
                    <div className="flex items-center gap-1.5 font-medium text-foreground">
                      <span
                        className={`h-2 w-2 rounded-full ${
                          chk.status === "ok" ? "bg-emerald-500" : chk.status === "warn" ? "bg-amber-500" : "bg-rose-500"
                        }`}
                      />
                      {chk.label}
                    </div>
                    <p className="mt-1 text-[11px] text-muted-foreground">{chk.detail}</p>
                  </div>
                  {chk.fix_section && (
                    <Button
                      variant="outline"
                      size="sm"
                      className="h-6 px-2 text-[11px] shrink-0"
                      onClick={() => {
                        if (chk.fix_section === "sources" || chk.fix_section === "downloaders") {
                          navigate("/settings/extensions")
                        } else if (chk.fix_section === "account") {
                          navigate("/settings/storage")
                        } else {
                          navigate("/settings/general")
                        }
                      }}
                    >
                      去配置
                    </Button>
                  )}
                </div>
              ))}
            </div>
          )}
        </div>
      )}

      {/* Workspace Sub-Navigation Tabs */}
      <div className="flex flex-wrap items-center justify-between gap-2">
        <SegmentedControl<"subs" | "candidates">
          value={activeTab}
          onChange={setActiveTab}
          options={[
            { value: "subs", label: `订阅列表 (${subscriptions.length})` },
            { value: "candidates", label: "候选池与投喂" },
          ]}
        />
      </div>

      {activeTab === "candidates" ? (
        <CandidatesPanel onDispatched={() => void loadBase()} />
      ) : (
      <>
      {/* Discover Search Bar */}
      <Card>
        <CardHeader className="pb-3">
          <CardTitle className="text-sm font-semibold">发现与新建订阅</CardTitle>
          <CardDescription className="text-xs">
            输入中英文片名、TMDB ID（如 <code className="rounded bg-muted px-1">tv:1399</code>）或豆瓣链接，自动收敛至 TMDB 锚点并与 Emby 影子库对账
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-4">
          <form onSubmit={handleDiscover} className="flex flex-col gap-2 sm:flex-row">
            <div className="flex gap-2 sm:contents">
              <select
                className="h-9 shrink-0 rounded-md border border-input bg-background px-2.5 text-xs text-foreground"
                value={searchKind}
                onChange={e => setSearchKind(e.target.value)}
              >
                <option value="multi">全部类型</option>
                <option value="tv">剧集</option>
                <option value="movie">电影</option>
              </select>
              <Button type="submit" className="flex-1 sm:order-last sm:flex-initial" disabled={searching || !searchQuery.trim()}>
                <Search className="mr-1.5 h-4 w-4" />
                {searching ? "检索中..." : "搜索"}
              </Button>
            </div>
            <Input
              className="w-full sm:flex-1"
              placeholder="搜索片名、TMDB ID 或粘贴豆瓣链接..."
              value={searchQuery}
              onChange={e => setSearchQuery(e.target.value)}
            />
          </form>

          {discoverResults.length > 0 && (
            <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
              {discoverResults.slice(0, 9).map(item => (
                <div key={`${item.kind}-${item.tmdb_id}`} className="flex gap-3 rounded-lg border border-border bg-card/60 p-3">
                  <div className="h-24 w-16 shrink-0 overflow-hidden rounded bg-muted">
                    {item.poster_path ? (
                      <img src={`${TMDB_IMAGE_BASE}${item.poster_path}`} alt={item.title} className="h-full w-full object-cover" />
                    ) : (
                      <div className="flex h-full w-full items-center justify-center text-muted-foreground">
                        {item.kind === "movie" ? <Film className="h-5 w-5" /> : <Tv className="h-5 w-5" />}
                      </div>
                    )}
                  </div>
                  <div className="flex min-w-0 flex-1 flex-col justify-between">
                    <div>
                      <div className="flex items-center gap-1.5">
                        <Badge variant="outline" className="text-[10px]">
                          {item.kind === "movie" ? "电影" : "剧集"}
                        </Badge>
                        {item.year > 0 && <span className="text-[11px] text-muted-foreground">{item.year}</span>}
                        {item.original_language && (
                          <span className="text-[10px] uppercase text-muted-foreground">{item.original_language}</span>
                        )}
                      </div>
                      <h4 className="mt-1 truncate text-sm font-medium text-foreground" title={item.title}>
                        {item.title}
                      </h4>
                      {item.emby_episode_count ? (
                        <p className="mt-0.5 text-[11px] text-emerald-600 dark:text-emerald-400">
                          Emby 影子库已有 {item.emby_episode_count} 集
                        </p>
                      ) : null}
                    </div>
                    <div className="mt-2">
                      {item.subscribed && item.subscription_id ? (
                        <Button size="sm" variant="secondary" className="h-7 w-full text-xs" onClick={() => void openDetail(item.subscription_id!)}>
                          已订阅 · 查看详情
                        </Button>
                      ) : (
                        <Button size="sm" className="h-7 w-full text-xs" onClick={() => void openPrepare(item.kind, item.tmdb_id)}>
                          <Plus className="mr-1 h-3 w-3" />
                          订阅预检
                        </Button>
                      )}
                    </div>
                  </div>
                </div>
              ))}
            </div>
          )}
        </CardContent>
      </Card>

      {/* Subscriptions List */}
      <div className="space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex flex-wrap items-center gap-1.5">
            {[
              { key: "all", label: "全部" },
              { key: "active", label: "追更中" },
              { key: "paused", label: "已暂停" },
              { key: "completed", label: "已收齐" },
            ].map(tab => (
              <Button
                key={tab.key}
                size="sm"
                variant={statusFilter === tab.key ? "default" : "ghost"}
                className="h-7 px-3 text-xs"
                onClick={() => setStatusFilter(tab.key)}
              >
                {tab.label}
              </Button>
            ))}
          </div>
          <span className="text-xs text-muted-foreground">共 {subscriptions.length} 条订阅</span>
        </div>

        {subscriptions.length === 0 && !loading ? (
          <EmptyState
            icon={<Sparkles className="h-6 w-6" />}
            title="暂无资源订阅"
            description="在上方搜索任意电影或剧集（支持片名 / TMDB ID / 豆瓣链接）即可创建 Cloud-First 自动追更订阅。"
          />
        ) : (
          <div className="grid gap-3 md:grid-cols-2 xl:grid-cols-3">
            {subscriptions.map(sub => {
              const pct = sub.total_units > 0 ? Math.round((sub.fulfilled_units / sub.total_units) * 100) : 0
              return (
                <Card
                  key={sub.id}
                  className="cursor-pointer transition-colors hover:border-primary/50"
                  onClick={() => void openDetail(sub.id)}
                >
                  <CardContent className="flex gap-3 p-3.5 sm:p-4">
                    <div className="h-24 w-16 sm:h-28 sm:w-20 shrink-0 overflow-hidden rounded-md bg-muted">
                      {sub.poster_path ? (
                        <img src={`${TMDB_IMAGE_BASE}${sub.poster_path}`} alt={sub.title} className="h-full w-full object-cover" />
                      ) : (
                        <div className="flex h-full w-full items-center justify-center text-muted-foreground">
                          {sub.kind === "movie" ? <Film className="h-6 w-6" /> : <Tv className="h-6 w-6" />}
                        </div>
                      )}
                    </div>
                    <div className="flex min-w-0 flex-1 flex-col justify-between">
                      <div>
                        <div className="flex items-start justify-between gap-1.5">
                          <div className="flex flex-wrap items-center gap-1 min-w-0">
                            {statusBadge(sub.status)}
                            <Badge variant="outline" className="max-w-[120px] truncate text-[10px]">
                              {sub.selection_mode === "smart" ? "智能模式" : sub.rule_set_name || "规则组"}
                            </Badge>
                          </div>
                          <span className="text-[11px] text-muted-foreground shrink-0">{sub.year || ""}</span>
                        </div>
                        <h3 className="mt-1.5 truncate text-sm font-semibold text-foreground">{sub.title}</h3>
                        <p className="mt-0.5 truncate text-[11px] text-muted-foreground">
                          云盘：{sub.target_storage_id || "未指定"} · {sub.fulfilled_units}/{sub.total_units} 已入库
                        </p>
                        {sub.waiting_units > 0 && sub.next_expected_import_at && (
                          <p className="mt-1 flex items-center gap-1 text-[11px] font-medium text-sky-600 dark:text-sky-400">
                            <Clock className="h-3 w-3 shrink-0" />
                            <span className="truncate">预计入库：{formatCountdown(sub.next_expected_import_at)}</span>
                          </p>
                        )}
                        {sub.upgrading_units ? (
                          <p className="mt-1 flex items-center gap-1 text-[11px] font-medium text-violet-600 dark:text-violet-400">
                            <ArrowUpCircle className="h-3 w-3 shrink-0" />
                            <span>正在无痛洗版 {sub.upgrading_units} 单元</span>
                          </p>
                        ) : null}
                        {sub.pending_hints && sub.pending_hints.length > 0 && (
                          <p className="mt-1 text-[11px] font-medium text-amber-600 dark:text-amber-400">
                            检测到超集证据（建议扩展至 {sub.pending_hints[0].suggested} 集）
                          </p>
                        )}
                      </div>
                      <div className="mt-2 space-y-1.5">
                        <div className="h-1.5 w-full overflow-hidden rounded-full bg-muted">
                          <div className="h-full bg-emerald-500 transition-all" style={{ width: `${pct}%` }} />
                        </div>
                        <div className="flex items-center justify-between text-[11px] text-muted-foreground">
                          <span>缺口 {sub.missing_units} · 等待 {sub.waiting_units}</span>
                          <div className="flex items-center gap-1" onClick={e => e.stopPropagation()}>
                            <Button
                              variant="ghost"
                              size="icon-sm"
                              className="h-7.5 w-7.5 sm:h-6 sm:w-6"
                              title="编辑订阅"
                              onClick={() => void openEditSubscription(sub.id)}
                            >
                              <Pencil className="h-3.5 w-3.5 sm:h-3 sm:w-3" />
                            </Button>
                            <Button
                              variant="ghost"
                              size="icon-sm"
                              className="h-7.5 w-7.5 sm:h-6 sm:w-6"
                              title={sub.status === "paused" ? "恢复订阅" : "暂停订阅"}
                              onClick={() => void togglePause(sub)}
                            >
                              {sub.status === "paused" ? <Play className="h-3.5 w-3.5 sm:h-3 sm:w-3" /> : <Pause className="h-3.5 w-3.5 sm:h-3 sm:w-3" />}
                            </Button>
                            <Button
                              variant="ghost"
                              size="icon-sm"
                              className="h-7.5 w-7.5 sm:h-6 sm:w-6 text-rose-500 hover:text-rose-600"
                              title="删除订阅"
                              onClick={() => void handleDeleteSub(sub.id)}
                            >
                              <Trash2 className="h-3.5 w-3.5 sm:h-3 sm:w-3" />
                            </Button>
                          </div>
                        </div>
                      </div>
                    </div>
                  </CardContent>
                </Card>
              )
            })}
          </div>
        )}
      </div>
      </>
      )}

      {/* Prepare & Create Subscription Dialog */}
      <Dialog open={prepareOpen} onOpenChange={setPrepareOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{prepareData ? `新建订阅：${prepareData.title}` : "正在预检 TMDB 与 Emby 影子库..."}</DialogTitle>
            <DialogDescription>
              所有资源将按 Cloud-First 级联落盘至所选云盘实例并产出 Cloud STRM
            </DialogDescription>
          </DialogHeader>

          {preparing || !prepareData ? (
            <div className="py-8 text-center text-xs text-muted-foreground">正在拉取季集与 Emby 对账信息...</div>
          ) : (
            <div className="space-y-4 text-xs">
              <div className="rounded-md border border-emerald-500/30 bg-emerald-500/10 p-3">
                <div className="font-medium text-foreground">智能模式自动推导</div>
                <p className="mt-1 text-muted-foreground">{prepareData.smart_explanation}</p>
                {prepareData.emby_owned_total > 0 && (
                  <p className="mt-1 text-emerald-600 dark:text-emerald-400">
                    Emby 影子库已检测到 {prepareData.emby_owned_total} 集，建单后自动标为已入库不重复抓取。
                  </p>
                )}
              </div>

              <div className="grid gap-3 sm:grid-cols-2">
                <div className="space-y-1.5">
                  <Label className="text-xs">选片模式</Label>
                  <select
                    className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                    value={createMode}
                    onChange={e => setCreateMode(e.target.value as "smart" | "rule")}
                  >
                    <option value="smart">智能选择（防生肉 + 同季跟组 + 等待预算）</option>
                    <option value="rule">适用范围规则组（进阶）</option>
                  </select>
                </div>
                {createMode === "rule" ? (
                  <div className="space-y-1.5">
                    <Label className="text-xs">规则组</Label>
                    <select
                      className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                      value={createRuleId}
                      onChange={e => setCreateRuleId(Number(e.target.value))}
                    >
                      {rules.map(r => (
                        <option key={r.id} value={r.id}>
                          {r.name} {r.id === prepareData.matched_rule_set_id ? "（作用域命中）" : ""}
                        </option>
                      ))}
                    </select>
                  </div>
                ) : (
                  <div className="space-y-1.5">
                    <Label className="text-xs">目标云盘实例</Label>
                    <select
                      className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                      value={createStorageId}
                      onChange={e => setCreateStorageId(e.target.value)}
                    >
                      <option value="">默认云盘</option>
                      {storages.map(st => (
                        <option key={st.id} value={st.id}>
                          {st.name} ({st.type})
                        </option>
                      ))}
                    </select>
                  </div>
                )}
              </div>

              {createMode === "rule" && (
                <div className="space-y-1.5">
                  <Label className="text-xs">目标云盘实例</Label>
                  <select
                    className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                    value={createStorageId}
                    onChange={e => setCreateStorageId(e.target.value)}
                  >
                    <option value="">默认云盘</option>
                    {storages.map(st => (
                      <option key={st.id} value={st.id}>
                        {st.name} ({st.type})
                      </option>
                    ))}
                  </select>
                </div>
              )}

              {prepareData.kind === "tv" && prepareData.seasons.length > 0 && (
                <div className="space-y-2">
                  <Label className="text-xs">追踪季数（统一期望集合 E）</Label>
                  <div className="flex flex-wrap gap-2">
                    {prepareData.seasons.map(s => {
                      const active = createSeasons.includes(s.season_number)
                      return (
                        <button
                          key={s.season_number}
                          type="button"
                          onClick={() =>
                            setCreateSeasons(prev =>
                              prev.includes(s.season_number)
                                ? prev.filter(n => n !== s.season_number)
                                : [...prev, s.season_number].sort((a, b) => a - b)
                            )
                          }
                          className={`rounded-md border px-2.5 py-1.5 text-left text-xs transition-colors ${
                            active
                              ? "border-primary bg-primary/10 text-foreground"
                              : "border-border bg-background text-muted-foreground"
                          }`}
                        >
                          <div className="font-medium">
                            S{String(s.season_number).padStart(2, "0")} · {s.name || `第 ${s.season_number} 季`}
                          </div>
                          <div className="text-[10px] text-muted-foreground">
                            共 {s.episode_count} 集 · Emby 已有 {s.emby_owned} 集
                          </div>
                        </button>
                      )
                    })}
                  </div>
                </div>
              )}

              <div className="flex flex-wrap items-center gap-6 pt-1">
                {prepareData.kind === "tv" && (
                  <label className="flex items-center gap-2">
                    <Switch checked={createFollowFuture} onCheckedChange={setCreateFollowFuture} />
                    <span>持续追新季 / 未来播出集</span>
                  </label>
                )}
                <label className="flex items-center gap-2">
                  <Switch checked={createUpgrade} onCheckedChange={setCreateUpgrade} />
                  <span>允许洗版（旧文件进延迟回收站）</span>
                </label>
              </div>

              <div className="space-y-1">
                <Label className="text-xs">默认五级 Cloud-First 获取顺序</Label>
                <div className="flex flex-wrap gap-1.5">
                  {(prepareData.default_delivery_order || []).map((step, i) => (
                    <Badge key={step} variant="default" className="text-[10px]">
                      {i + 1}. {DELIVERY_LABELS[step] || step}
                    </Badge>
                  ))}
                </div>
              </div>
            </div>
          )}

          <DialogFooter>
            <Button variant="outline" onClick={() => setPrepareOpen(false)}>取消</Button>
            <Button onClick={() => void submitCreateSubscription()} disabled={preparing || !prepareData || createSubmitting}>
              {createSubmitting ? "创建中..." : "确认创建订阅"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Subscription Detail SlidePanel */}
      <SlidePanel
        open={detailOpen}
        onClose={() => setDetailOpen(false)}
        title={detail ? `${detail.title} (${detail.year || "-"})` : "订阅详情"}
        description={detail ? `TMDB #${detail.tmdb_id} · 目标云盘：${detail.target_storage_id || "默认"}` : undefined}
      >
        {detailLoading || !detail ? (
          <div className="py-10 text-center text-xs text-muted-foreground">加载中...</div>
        ) : (
          <div className="space-y-5 text-xs">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-2">
                {statusBadge(detail.status)}
                <Badge variant="outline">{detail.selection_mode === "smart" ? "智能模式" : detail.rule_set_name || "规则组"}</Badge>
                {detail.follow_future && <Badge variant="teal">追新开启</Badge>}
                <label className="flex items-center gap-1.5 rounded border border-border px-2 py-0.5 text-[11px]">
                  <Switch
                    checked={detail.upgrade_enabled}
                    onCheckedChange={v => void handleToggleUpgrade(detail, v)}
                  />
                  <span>无痛洗版</span>
                </label>
              </div>
              <div className="flex flex-wrap items-center gap-2">
                <Button
                  size="sm"
                  onClick={() => void handleSearchSubscriptionNow(detail.id)}
                  disabled={searchingSub}
                >
                  <Zap className="mr-1 h-3.5 w-3.5" />
                  {searchingSub ? "搜源中..." : "立即搜源"}
                </Button>
                <Button size="sm" variant="outline" onClick={() => void openEditSubscription(detail)}>
                  <Pencil className="mr-1 h-3.5 w-3.5" />
                  编辑订阅
                </Button>
                <Button size="sm" variant="outline" onClick={() => void togglePause(detail)}>
                  {detail.status === "paused" ? "恢复订阅" : "暂停订阅"}
                </Button>
                <Button size="sm" variant="destructive" onClick={() => void handleDeleteSub(detail.id)}>
                  删除
                </Button>
              </div>
            </div>

            {/* Current Policy Summary Strip */}
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-border/70 bg-muted/25 px-3 py-2 text-[11px] text-muted-foreground">
              <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
                {detail.selection_mode === "smart" && detail.smart_policy ? (
                  <>
                    <span>
                      目标画质：<strong className="font-medium text-foreground">{detail.smart_policy.target_resolution} {detail.smart_policy.target_source.toUpperCase()}</strong>
                      {detail.smart_policy.strict_resolution ? "（严格）" : ""}
                    </span>
                    <span>
                      等待预算：
                      <strong className="font-medium text-foreground">
                        {(detail.kind === "movie" ? detail.smart_policy.movie_wait_hours : detail.smart_policy.episode_wait_hours) > 0
                          ? `${detail.kind === "movie" ? detail.smart_policy.movie_wait_hours : detail.smart_policy.episode_wait_hours}h（老片免等）`
                          : "不等待"}
                      </strong>
                    </span>
                    <span>
                      语言：<strong className="font-medium text-foreground">{(detail.smart_policy.watchable_languages || ["zh"]).join("/")}</strong>
                    </span>
                  </>
                ) : (
                  <span>
                    规则组：<strong className="font-medium text-foreground">{detail.rule_set_name || "默认规则组"}</strong>
                  </span>
                )}
                {detail.kind === "tv" && detail.seasons.length > 0 && (
                  <span>
                    追踪季：<strong className="font-medium text-foreground">{detail.seasons.map(s => `S${String(s).padStart(2, "0")}`).join(", ")}</strong>
                  </span>
                )}
              </div>
              <Button variant="ghost" size="sm" className="h-6 px-2 text-[11px]" onClick={() => void openEditSubscription(detail)}>
                修改策略
              </Button>
            </div>

            {/* L1 Pinned Share Incremental Watch */}
            <div className="space-y-2.5 rounded-md border border-border bg-card/50 p-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex items-center gap-1.5 font-semibold text-foreground">
                  <Link2 className="h-3.5 w-3.5 text-primary" />
                  L1 固定分享增量追更（{detail.pinned_shares?.length || 0}）
                </div>
                <Button
                  size="sm"
                  variant="outline"
                  className="h-7 px-2.5 text-xs"
                  disabled={watchingShare || !(detail.pinned_shares && detail.pinned_shares.length > 0)}
                  onClick={() => void handleWatchSharesNow(detail.id)}
                >
                  {watchingShare ? "追更中..." : "立即追更"}
                </Button>
              </div>
              {detail.pinned_shares && detail.pinned_shares.length > 0 ? (
                <div className="space-y-1.5">
                  {detail.pinned_shares.map((sh, idx) => (
                    <div key={`${sh.url}-${idx}`} className="flex items-center justify-between gap-2 rounded border border-border/70 bg-background/80 px-2.5 py-1.5">
                      <div className="min-w-0">
                        <div className="flex items-center gap-1.5">
                          <Badge variant={sh.status === "expired" || sh.status === "banned" ? "destructive" : "success"} className="text-[10px]">
                            {sh.status || "active"}
                          </Badge>
                          {sh.provider && <Badge variant="outline" className="text-[10px]">{sh.provider}</Badge>}
                          {sh.last_file_count ? <span className="text-[10px] text-muted-foreground">{sh.last_file_count} 文件</span> : null}
                        </div>
                        <p className="mt-0.5 truncate text-[11px] text-muted-foreground">{sh.url}</p>
                      </div>
                      <Button
                        size="icon-sm"
                        variant="ghost"
                        className="h-6 w-6 text-rose-500 shrink-0"
                        onClick={() => {
                          const next = (detail.pinned_shares || []).filter((_, i) => i !== idx)
                          void handleSavePinnedShares(detail.id, next)
                        }}
                      >
                        <Trash2 className="h-3 w-3" />
                      </Button>
                    </div>
                  ))}
                </div>
              ) : (
                <p className="text-[11px] text-muted-foreground">
                  可绑定一条或多条网盘分享链接（主链+备用链），定时仅挑缺集增量秒存，失效时自动换链。
                </p>
              )}
              <div className="flex flex-wrap gap-1.5 pt-1">
                <Input
                  className="h-8 flex-1 min-w-[180px] text-xs"
                  placeholder="粘贴 115 分享链接（如 https://115cdn.com/s/xxxx?password=yyyy）"
                  value={newShareURL}
                  onChange={e => setNewShareURL(e.target.value)}
                />
                <Input
                  className="h-8 w-24 text-xs"
                  placeholder="提取码"
                  value={newShareCode}
                  onChange={e => setNewShareCode(e.target.value)}
                />
                <Button size="sm" className="h-8 px-2.5 text-xs" disabled={!newShareURL.trim()} onClick={() => void handleAddPinnedShare()}>
                  绑定
                </Button>
              </div>
            </div>

            {/* Domestic Drama Episode Floor Hints */}
            {detail.pending_hints && detail.pending_hints.length > 0 && (
              <div className="space-y-2 rounded-md border border-amber-500/40 bg-amber-500/10 p-3">
                <div className="font-medium text-amber-700 dark:text-amber-300">TMDB 集数少录提醒（集数下限纠偏）</div>
                {detail.pending_hints.map(hint => (
                  <div key={hint.season_number} className="flex flex-wrap items-center justify-between gap-2">
                    <span>
                      第 {hint.season_number} 季 TMDB 仅录 {hint.known_count} 集，但候选资源已出现第 {hint.suggested} 集
                    </span>
                    <div className="flex items-center gap-1.5">
                      <Button size="sm" className="h-7 px-2 text-xs" onClick={() => void handleEpisodeFloor(detail.id, hint.season_number, hint.suggested, false)}>
                        扩展至 {hint.suggested} 集
                      </Button>
                      <Button size="sm" variant="ghost" className="h-7 px-2 text-xs" onClick={() => void handleEpisodeFloor(detail.id, hint.season_number, hint.suggested, true)}>
                        忽略
                      </Button>
                    </div>
                  </div>
                ))}
              </div>
            )}

            {/* Smart Waiting Release Predictions & Painless Upgrade Status */}
            {waitingOrUpgradingItems.length > 0 && (
              <div className="space-y-2 rounded-md border border-sky-500/30 bg-sky-500/5 p-3">
                <div className="flex items-center gap-1.5 font-semibold text-foreground">
                  <Clock className="h-3.5 w-3.5 text-sky-500" />
                  智能等待预测与洗版状态（{waitingOrUpgradingItems.length}）
                </div>
                <div className="space-y-2">
                  {waitingOrUpgradingItems.map(w => {
                    const sel = w.selection_state
                    const label =
                      detail.kind === "movie"
                        ? "电影正片"
                        : `S${String(w.season_number).padStart(2, "0")}E${String(w.episode_number).padStart(2, "0")}`
                    return (
                      <div key={w.id} className="rounded border border-border/70 bg-background/80 p-2.5 space-y-1.5">
                        <div className="flex flex-wrap items-center justify-between gap-2">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span className="font-medium text-foreground">{label}</span>
                            {w.status === "awaiting_subtitles" && <Badge variant="outline" className="text-[10px] border-amber-500/40 text-amber-600">防生肉等字幕</Badge>}
                            {w.status === "waiting" && <Badge variant="outline" className="text-[10px] border-sky-500/40 text-sky-600">智能等待最优源</Badge>}
                            {sel?.upgrade_pending && <Badge variant="outline" className="text-[10px] border-violet-500/40 text-violet-600">无痛洗版中</Badge>}
                            {sel?.pending_deletion_id ? (
                              <Badge variant="outline" className="text-[10px] border-emerald-500/40 text-emerald-600">
                                旧文件已入回收站 #{sel.pending_deletion_id}
                              </Badge>
                            ) : null}
                            {sel?.prediction && (
                              <Badge variant="default" className="text-[10px]">
                                历史准时 {sel.prediction.on_time_samples}/{sel.prediction.mature_samples}
                              </Badge>
                            )}
                          </div>
                          <div className="flex items-center gap-1">
                            {(w.status === "waiting" || w.status === "awaiting_subtitles") && (
                              <Button
                                size="sm"
                                variant="outline"
                                className="h-6 px-2 text-[11px]"
                                disabled={grabbingWantedId === w.id}
                                onClick={() => void handleGrabWantedNow(detail.id, w.id)}
                              >
                                <Zap className="mr-1 h-3 w-3" />
                                跳过等待
                              </Button>
                            )}
                            {sel?.pending_deletion_id ? (
                              <Button
                                size="sm"
                                variant="outline"
                                className="h-6 px-2 text-[11px]"
                                disabled={restoringDeletionId === sel.pending_deletion_id}
                                onClick={() => void handleRestoreUpgradeDeletion(sel.pending_deletion_id!)}
                              >
                                <RotateCcw className="mr-1 h-3 w-3" />
                                恢复旧文件
                              </Button>
                            ) : null}
                            <Button
                              size="sm"
                              variant="ghost"
                              className="h-6 px-2 text-[11px]"
                              disabled={reselectingWantedId === w.id}
                              onClick={() => void handleReselectWanted(detail.id, w.id)}
                            >
                              重选
                            </Button>
                          </div>
                        </div>
                        {sel?.reason && <p className="text-[11px] text-muted-foreground">{sel.reason}</p>}
                        <div className="flex flex-wrap gap-3 text-[10px] text-muted-foreground">
                          {sel?.wait_until && <span>等待截止：{formatCountdown(sel.wait_until)}</span>}
                          {sel?.expected_import_at && <span>预计入库：{formatCountdown(sel.expected_import_at)}</span>}
                          {w.locked_series_key && <span>同季跟组：{w.locked_series_key}</span>}
                        </div>
                      </div>
                    )
                  })}
                </div>
              </div>
            )}

            {/* Episode Gap Matrix */}
            <div className="space-y-3">
              <div className="flex flex-wrap items-center justify-between gap-1.5">
                <h3 className="font-semibold text-foreground">单集缺口矩阵</h3>
                <span className="text-[11px] text-muted-foreground">
                  绿=已入库 · 蓝=进行中 · 黄=等待 · 灰=缺集
                </span>
              </div>
              {groupedWanted.map(([seasonNum, items]) => (
                <div key={seasonNum} className="space-y-1.5 rounded-md border border-border p-3">
                  <div className="text-xs font-medium text-foreground">
                    {detail.kind === "movie" ? "电影本体" : `第 ${seasonNum} 季`}（{items.filter(i => i.in_scope && i.status === "fulfilled").length}/{items.filter(i => i.in_scope).length}）
                  </div>
                  <div className="flex flex-wrap gap-1.5">
                    {items.map(w => {
                      const canGrab = w.in_scope && (w.status === "wanted" || w.status === "waiting" || w.status === "awaiting_subtitles")
                      const qualLabel = w.current_quality?.resolution ? ` · ${w.current_quality.resolution}` : ""
                      const waitTip = w.selection_state?.reason ? ` · ${w.selection_state.reason}` : ""
                      const groupTip = w.locked_series_key ? ` · 跟组:${w.locked_series_key}` : ""
                      return (
                        <button
                          key={w.id}
                          type="button"
                          disabled={!canGrab || grabbingWantedId === w.id}
                          onClick={() => canGrab && void handleGrabWantedNow(detail.id, w.id)}
                          title={`${detail.kind === "movie" ? "正片" : `S${String(w.season_number).padStart(2, "0")}E${String(w.episode_number).padStart(2, "0")}`} · ${w.status}${qualLabel}${w.emby_synced ? " (Emby 对齐)" : ""}${w.air_date ? ` · ${w.air_date}` : ""}${groupTip}${waitTip}${canGrab ? " · 点击立即抓取" : ""}`}
                          className={`rounded border px-2 py-1 text-[11px] font-medium transition-opacity ${wantedCellClass(w.status, w.in_scope)} ${canGrab ? "cursor-pointer hover:opacity-80" : "cursor-default"}`}
                        >
                          {grabbingWantedId === w.id ? "..." : detail.kind === "movie" ? "正片" : `E${String(w.episode_number).padStart(2, "0")}`}
                        </button>
                      )
                    })}
                  </div>
                </div>
              ))}
            </div>

            {/* Explainable Activity Timeline */}
            <div className="space-y-2">
              <h3 className="font-semibold text-foreground">可解释活动时间线</h3>
              {activities.length === 0 ? (
                <p className="text-muted-foreground">暂无活动记录</p>
              ) : (
                <div className="space-y-2">
                  {activities.map(act => (
                    <div key={act.id} className="rounded-md border border-border/70 bg-card/50 p-2.5">
                      <div className="flex flex-wrap items-center justify-between gap-1.5">
                        <div className="flex flex-wrap items-center gap-1.5">
                          <Badge variant="outline" className="text-[10px]">{act.event_type}</Badge>
                          {act.repeat_count > 1 && (
                            <Badge variant="default" className="text-[10px]">×{act.repeat_count}（24h 折叠）</Badge>
                          )}
                        </div>
                        <span className="text-[10px] text-muted-foreground">
                          {new Date(act.updated_at).toLocaleString()}
                        </span>
                      </div>
                      <p className="mt-1 text-foreground">{act.summary}</p>
                    </div>
                  ))}
                </div>
              )}
            </div>
          </div>
        )}
      </SlidePanel>

      {/* Smart Memory Dialog */}
      <Dialog open={memoryOpen} onOpenChange={setMemoryOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>智能选择偏好与记忆</DialogTitle>
            <DialogDescription>防生肉语言、默认画质目标与等待预算（带乐观锁 revision 保护）</DialogDescription>
          </DialogHeader>
          {memory && (
            <div className="space-y-3 text-xs">
              <div className="space-y-1">
                <Label className="text-xs">看得懂的语言（逗号分隔 BCP-47，如 zh,en）</Label>
                <Input value={langInput} onChange={e => setLangInput(e.target.value)} />
              </div>
              <div className="grid gap-3 sm:grid-cols-2">
                <div className="space-y-1">
                  <Label className="text-xs">默认目标分辨率</Label>
                  <select
                    className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                    value={memory.defaults.target_resolution}
                    onChange={e => setMemory({ ...memory, defaults: { ...memory.defaults, target_resolution: e.target.value } })}
                  >
                    <option value="2160p">2160p (4K)</option>
                    <option value="1080p">1080p</option>
                  </select>
                </div>
                <div className="space-y-1">
                  <Label className="text-xs">默认目标片源</Label>
                  <select
                    className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                    value={memory.defaults.target_source}
                    onChange={e => setMemory({ ...memory, defaults: { ...memory.defaults, target_source: e.target.value } })}
                  >
                    <option value="web-dl">WEB-DL</option>
                    <option value="blu-ray">Blu-Ray</option>
                    <option value="remux">REMUX</option>
                  </select>
                </div>
                <div className="space-y-1">
                  <Label className="text-xs">电影等待预算（小时，0 = 不等待）</Label>
                  <Input
                    type="number"
                    min={0}
                    value={memory.defaults.movie_wait_hours}
                    onChange={e => setMemory({ ...memory, defaults: { ...memory.defaults, movie_wait_hours: parseWaitHoursInput(e.target.value) } })}
                  />
                </div>
                <div className="space-y-1">
                  <Label className="text-xs">剧集等待预算（小时，0 = 不等待）</Label>
                  <Input
                    type="number"
                    min={0}
                    value={memory.defaults.episode_wait_hours}
                    onChange={e => setMemory({ ...memory, defaults: { ...memory.defaults, episode_wait_hours: parseWaitHoursInput(e.target.value) } })}
                  />
                </div>
              </div>
              <p className="text-[11px] text-muted-foreground">
                默认剧集 4 小时、电影 12 小时；同剧有历史发布规律时会自动进一步缩短。已播出超 7 天的剧集或上映超 30 天的老片将跳过等待、直接抓最优可看源，后续由无痛洗版自动升级。
              </p>
              <div className="flex flex-wrap gap-6 pt-1">
                <label className="flex items-center gap-2">
                  <Switch
                    checked={memory.defaults.exclude_dv_p5}
                    onCheckedChange={v => setMemory({ ...memory, defaults: { ...memory.defaults, exclude_dv_p5: v } })}
                  />
                  <span>排除无 HDR10 回退层的 DV P5</span>
                </label>
                <label className="flex items-center gap-2">
                  <Switch
                    checked={memory.defaults.allow_upgrade}
                    onCheckedChange={v => setMemory({ ...memory, defaults: { ...memory.defaults, allow_upgrade: v } })}
                  />
                  <span>默认允许洗版</span>
                </label>
              </div>
            </div>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setMemoryOpen(false)}>取消</Button>
            <Button onClick={() => void saveSmartMemory()} disabled={memorySaving || !memory}>
              {memorySaving ? "保存中..." : "保存记忆"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Rule Sets Management Dialog */}
      <Dialog open={rulesOpen} onOpenChange={setRulesOpen}>
        <DialogContent className="max-w-3xl">
          <DialogHeader>
            <DialogTitle>适用范围规则组（进阶）</DialogTitle>
            <DialogDescription>
              支持按类型、地区、题材自动命中（多条件 AND、特异性高者优先），HDR 过滤与排序严格分离
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-4 text-xs">
            <div className="space-y-2">
              {rules.map(r => (
                <div key={r.id} className="flex items-center justify-between gap-2 rounded-md border border-border p-3">
                  <div className="space-y-1">
                    <div className="flex items-center gap-2">
                      <span className="font-medium text-foreground">{r.name}</span>
                      {r.is_default && <Badge variant="teal" className="text-[10px]">默认兜底</Badge>}
                      <Badge variant="outline" className="text-[10px]">优先级 {r.priority}</Badge>
                    </div>
                    <div className="text-[11px] text-muted-foreground">
                      范围：{r.scope.kinds?.join("/") || "不限类型"} · {r.scope.origin_countries?.join("/") || "不限地区"} · 分辨率：{r.spec.resolutions?.join("/") || "不限"} · HDR：{r.spec.hdr_allowed?.join("/") || "不限"}
                      {r.spec.exclude_dv_p5 ? " · 排 DV P5" : ""}
                      {r.spec.free_only ? " · 仅 Free" : ""}
                      {r.spec.exclude_hr ? " · 排 H&R" : ""}
                    </div>
                  </div>
                  {!r.is_default && (
                    <Button variant="ghost" size="icon-sm" className="text-rose-500" onClick={() => void handleDeleteRule(r.id)}>
                      <Trash2 className="h-3.5 w-3.5" />
                    </Button>
                  )}
                </div>
              ))}
            </div>

            <div className="space-y-3 rounded-md border border-border/70 bg-muted/20 p-3">
              <div className="font-medium text-foreground">新增适用范围规则组</div>
              <div className="grid gap-2 sm:grid-cols-2">
                <Input placeholder="规则组名称（如：日漫 1080p 专用）" value={newRuleName} onChange={e => setNewRuleName(e.target.value)} />
                <select
                  className="h-9 rounded-md border border-input bg-background px-2.5 text-xs"
                  value={newRuleKind}
                  onChange={e => setNewRuleKind(e.target.value)}
                >
                  <option value="">不限类型</option>
                  <option value="tv">仅剧集 (tv)</option>
                  <option value="movie">仅电影 (movie)</option>
                </select>
                <Input placeholder="地区代码（如 JP,CN，留空不限）" value={newRuleCountries} onChange={e => setNewRuleCountries(e.target.value)} />
                <Input placeholder="TMDB 题材 ID（如 16=动画，留空不限）" value={newRuleGenres} onChange={e => setNewRuleGenres(e.target.value)} />
                <Input placeholder="允许分辨率（如 2160p,1080p）" value={newRuleRes} onChange={e => setNewRuleRes(e.target.value)} />
                <Input placeholder="HDR 白名单（如 HDR10,DV,SDR）" value={newRuleHDR} onChange={e => setNewRuleHDR(e.target.value)} />
              </div>
              <div className="flex flex-wrap items-center gap-5">
                <label className="flex items-center gap-1.5">
                  <Switch checked={newRuleExcludeDVP5} onCheckedChange={setNewRuleExcludeDVP5} />
                  <span>排除 DV P5</span>
                </label>
                <label className="flex items-center gap-1.5">
                  <Switch checked={newRuleFreeOnly} onCheckedChange={setNewRuleFreeOnly} />
                  <span>PT 仅 Free</span>
                </label>
                <label className="flex items-center gap-1.5">
                  <Switch checked={newRuleExcludeHR} onCheckedChange={setNewRuleExcludeHR} />
                  <span>排除 H&R</span>
                </label>
              </div>
              <Button size="sm" onClick={() => void handleCreateRule()}>
                <Plus className="mr-1 h-3.5 w-3.5" />
                保存规则组
              </Button>
            </div>
          </div>
        </DialogContent>
      </Dialog>

      {/* Edit Subscription Dialog */}
      <Dialog open={editOpen} onOpenChange={setEditOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{editTarget ? `编辑订阅：${editTarget.title}` : "加载订阅配置..."}</DialogTitle>
            <DialogDescription>
              修改选片模式、单条画质与等待预算、追踪季数、目标云盘或获取通道顺序，保存后即时重对账并刷新等待中工单
            </DialogDescription>
          </DialogHeader>

          {editLoading || !editTarget ? (
            <div className="py-8 text-center text-xs text-muted-foreground">正在加载订阅详情...</div>
          ) : (
            <div className="space-y-4 text-xs">
              <div className="grid gap-3 sm:grid-cols-2">
                <div className="space-y-1.5">
                  <Label className="text-xs">选片模式</Label>
                  <select
                    className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                    value={editMode}
                    onChange={e => setEditMode(e.target.value as "smart" | "rule")}
                  >
                    <option value="smart">智能选择（防生肉 + 同季跟组 + 等待预算）</option>
                    <option value="rule">适用范围规则组（进阶）</option>
                  </select>
                </div>

                {editMode === "rule" ? (
                  <div className="space-y-1.5">
                    <Label className="text-xs">规则组</Label>
                    <select
                      className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                      value={editRuleId}
                      onChange={e => setEditRuleId(Number(e.target.value))}
                    >
                      {rules.map(r => (
                        <option key={r.id} value={r.id}>
                          {r.name}
                        </option>
                      ))}
                    </select>
                  </div>
                ) : (
                  <div className="space-y-1.5">
                    <Label className="text-xs">目标云盘实例</Label>
                    <select
                      className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                      value={editStorageId}
                      onChange={e => setEditStorageId(e.target.value)}
                    >
                      <option value="">默认云盘</option>
                      {storages.map(st => (
                        <option key={st.id} value={st.id}>
                          {st.name} ({st.type})
                        </option>
                      ))}
                    </select>
                  </div>
                )}
              </div>

              {editMode === "rule" && (
                <div className="space-y-1.5">
                  <Label className="text-xs">目标云盘实例</Label>
                  <select
                    className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                    value={editStorageId}
                    onChange={e => setEditStorageId(e.target.value)}
                  >
                    <option value="">默认云盘</option>
                    {storages.map(st => (
                      <option key={st.id} value={st.id}>
                        {st.name} ({st.type})
                      </option>
                    ))}
                  </select>
                </div>
              )}

              {editMode === "smart" && (
                <div className="space-y-3 rounded-md border border-border/70 bg-muted/20 p-3">
                  <div className="font-medium text-foreground">单条订阅智能策略</div>
                  <div className="grid gap-3 sm:grid-cols-2">
                    <div className="space-y-1">
                      <Label className="text-xs">目标分辨率</Label>
                      <select
                        className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                        value={editSmartPolicy.target_resolution}
                        onChange={e => setEditSmartPolicy(prev => ({ ...prev, target_resolution: e.target.value }))}
                      >
                        <option value="2160p">2160p (4K)</option>
                        <option value="1080p">1080p</option>
                      </select>
                    </div>
                    <div className="space-y-1">
                      <Label className="text-xs">目标片源</Label>
                      <select
                        className="h-9 w-full rounded-md border border-input bg-background px-2.5 text-xs"
                        value={editSmartPolicy.target_source}
                        onChange={e => setEditSmartPolicy(prev => ({ ...prev, target_source: e.target.value }))}
                      >
                        <option value="web-dl">WEB-DL</option>
                        <option value="blu-ray">Blu-Ray</option>
                        <option value="remux">REMUX</option>
                      </select>
                    </div>
                    <div className="space-y-1">
                      <Label className="text-xs">
                        {editTarget.kind === "movie" ? "电影等待预算（小时，0 = 不等待）" : "剧集等待预算（小时，0 = 不等待）"}
                      </Label>
                      <Input
                        type="number"
                        min={0}
                        value={editTarget.kind === "movie" ? editSmartPolicy.movie_wait_hours : editSmartPolicy.episode_wait_hours}
                        onChange={e => {
                          const v = parseWaitHoursInput(e.target.value)
                          setEditSmartPolicy(prev =>
                            editTarget.kind === "movie"
                              ? { ...prev, movie_wait_hours: v }
                              : { ...prev, episode_wait_hours: v }
                          )
                        }}
                      />
                    </div>
                    <div className="space-y-1">
                      <Label className="text-xs">看得懂的语言（逗号分隔，如 zh,en）</Label>
                      <Input value={editLangInput} onChange={e => setEditLangInput(e.target.value)} />
                    </div>
                  </div>
                  <div className="flex flex-wrap items-center gap-5 pt-0.5">
                    <label className="flex items-center gap-2">
                      <Switch
                        checked={editSmartPolicy.exclude_dv_p5}
                        onCheckedChange={v => setEditSmartPolicy(prev => ({ ...prev, exclude_dv_p5: v }))}
                      />
                      <span>排除 DV P5</span>
                    </label>
                    <label className="flex items-center gap-2">
                      <Switch
                        checked={editSmartPolicy.strict_resolution}
                        onCheckedChange={v => setEditSmartPolicy(prev => ({ ...prev, strict_resolution: v }))}
                      />
                      <span>严格匹配目标分辨率</span>
                    </label>
                  </div>
                  <p className="text-[11px] text-muted-foreground">
                    设为 0 表示抓到可看源立即入云不等待；已播出的老剧（超 7 天）和老片（超 30 天）会自动跳过等待。
                  </p>
                </div>
              )}

              {editTarget.kind === "tv" && editAvailableSeasons.length > 0 && (
                <div className="space-y-2">
                  <Label className="text-xs">追踪季数（修改后按 diff 增删范围，已入库集不会丢失）</Label>
                  <div className="flex flex-wrap gap-2">
                    {editAvailableSeasons.map(s => {
                      const active = editSeasons.includes(s.season_number)
                      return (
                        <button
                          key={s.season_number}
                          type="button"
                          onClick={() =>
                            setEditSeasons(prev =>
                              prev.includes(s.season_number)
                                ? prev.filter(n => n !== s.season_number)
                                : [...prev, s.season_number].sort((a, b) => a - b)
                            )
                          }
                          className={`rounded-md border px-2.5 py-1.5 text-left text-xs transition-colors ${
                            active
                              ? "border-primary bg-primary/10 text-foreground"
                              : "border-border bg-background text-muted-foreground"
                          }`}
                        >
                          <div className="font-medium">
                            S{String(s.season_number).padStart(2, "0")} · {s.name || `第 ${s.season_number} 季`}
                          </div>
                          <div className="text-[10px] text-muted-foreground">
                            共 {s.episode_count} 集 · Emby 已有 {s.emby_owned} 集
                          </div>
                        </button>
                      )
                    })}
                  </div>
                </div>
              )}

              <div className="flex flex-wrap items-center gap-6 pt-1">
                {editTarget.kind === "tv" && (
                  <label className="flex items-center gap-2">
                    <Switch checked={editFollowFuture} onCheckedChange={setEditFollowFuture} />
                    <span>持续追新季 / 未来播出集</span>
                  </label>
                )}
                <label className="flex items-center gap-2">
                  <Switch checked={editUpgrade} onCheckedChange={setEditUpgrade} />
                  <span>允许无痛洗版（旧文件进延迟回收站）</span>
                </label>
              </div>

              <div className="space-y-1.5">
                <Label className="text-xs">五级 Cloud-First 获取顺序（可调整优先级）</Label>
                <div className="space-y-1">
                  {editDeliveryOrder.map((step, idx) => (
                    <div
                      key={step}
                      className="flex items-center justify-between gap-2 rounded-md border border-border/70 bg-background/80 px-2.5 py-1.5"
                    >
                      <span className="font-medium text-foreground">
                        {idx + 1}. {DELIVERY_LABELS[step] || step}
                      </span>
                      <div className="flex items-center gap-1">
                        <Button
                          type="button"
                          variant="ghost"
                          size="icon-sm"
                          className="h-6 w-6"
                          disabled={idx === 0}
                          onClick={() => moveEditDeliveryStep(idx, -1)}
                          title="上移"
                        >
                          <ArrowUp className="h-3 w-3" />
                        </Button>
                        <Button
                          type="button"
                          variant="ghost"
                          size="icon-sm"
                          className="h-6 w-6"
                          disabled={idx === editDeliveryOrder.length - 1}
                          onClick={() => moveEditDeliveryStep(idx, 1)}
                          title="下移"
                        >
                          <ArrowDown className="h-3 w-3" />
                        </Button>
                      </div>
                    </div>
                  ))}
                </div>
              </div>
            </div>
          )}

          <DialogFooter>
            <Button variant="outline" onClick={() => setEditOpen(false)}>取消</Button>
            <Button onClick={() => void submitEditSubscription()} disabled={editLoading || !editTarget || editSubmitting}>
              {editSubmitting ? "保存中..." : "保存修改"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Matcher Playground Dialog */}
      <Dialog open={evalOpen} onOpenChange={setEvalOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>纯函数匹配内核在线演练</DialogTitle>
            <DialogDescription>
              输入任意 PT 种子名或网盘分享标题，即时验证覆盖率身份匹配、HDR 语义与防生肉判定
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-3 text-xs">
            <div className="flex gap-2">
              <select
                className="h-9 rounded-md border border-input bg-background px-2.5 text-xs"
                value={evalSourceKind}
                onChange={e => setEvalSourceKind(e.target.value)}
              >
                <option value="cloud_share">网盘分享</option>
                <option value="hexpool">HexPool 秒传</option>
                <option value="torrent">PT 种子</option>
              </select>
              <Input
                className="flex-1"
                placeholder="主标题，如 Dune.Part.Two.2024.2160p.WEB-DL.DV.HEVC-GRP"
                value={evalTitle}
                onChange={e => setEvalTitle(e.target.value)}
              />
            </div>
            <Input
              placeholder="副标题（可选），如 沙丘2 官方中英双字"
              value={evalSubtitle}
              onChange={e => setEvalSubtitle(e.target.value)}
            />
            <Button size="sm" onClick={() => void handleEvaluateCandidate()} disabled={evalLoading || !evalTitle.trim()}>
              {evalLoading ? "演练中..." : "执行匹配评估"}
            </Button>
            {evalMatches !== null && (
              <div className="space-y-2 border-t border-border pt-3">
                {evalMatches.length === 0 ? (
                  <p className="text-muted-foreground">未命中任何当前活跃订阅（已按保守策略拦截或无对应订阅）。</p>
                ) : (
                  evalMatches.map(m => (
                    <div key={m.subscription_id} className="rounded-md border border-border p-2.5 space-y-1">
                      <div className="flex items-center justify-between">
                        <span className="font-medium text-foreground">命中订阅：《{m.media_title}》</span>
                        <Badge variant="outline" className="text-[10px]">
                          {m.identity.matched_by} · 覆盖率 {Math.round((m.identity.coverage || 0) * 100)}%
                        </Badge>
                      </div>
                      <p className="text-[11px] text-muted-foreground">
                        解析：{m.parsed.resolution || "-"} / {m.parsed.source_tier || "-"} / {m.parsed.video_codec || "-"} / HDR:{m.parsed.hdr_formats?.join("+") || "SDR"} / 字幕:{m.parsed.subtitle_languages?.join(",") || "无"}
                      </p>
                      <p className="text-[11px]">
                        {m.verdict
                          ? m.verdict.accepted
                            ? `规则组通过（总分 ${m.verdict.score.toFixed(1)}）`
                            : `规则组拒绝：${m.verdict.reject_reason}`
                          : `智能模式：${m.smart_eligible ? "品质合格" : `拒绝(${m.smart_reason})`} · ${m.watchable ? "满足看得懂语言" : "外语生肉(将等字幕)"}`}
                      </p>
                    </div>
                  ))
                )}
              </div>
            )}
          </div>
        </DialogContent>
      </Dialog>
    </div>
  )
}
