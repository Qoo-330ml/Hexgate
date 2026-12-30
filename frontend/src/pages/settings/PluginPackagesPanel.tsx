import { type ChangeEvent, type DragEvent, type ReactNode, useCallback, useEffect, useMemo, useRef, useState } from "react"
import { useNavigate, useSearchParams } from "react-router-dom"
import {
  AlertTriangle,
  ArrowUpCircle,
  CheckCircle2,
  Download,
  Globe,
  HardDrive,
  Link2,
  Loader2,
  Package,
  Plus,
  RefreshCw,
  Search,
  Settings2,
  ShieldCheck,
  Store,
  Trash2,
  Upload,
} from "lucide-react"
import { apiFetch, cn } from "@/lib/utils"
import { getErrorMessage, type PluginManifest } from "@/lib/config"
import { useToast } from "@/lib/toast"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"

type HostEnvInfo = {
  os: string
  arch: string
  platform: string
  install_enabled: boolean
  install_root: string
}

type InstalledMeta = {
  id: string
  category: string
  display_name?: string
  version?: string
  binary_name: string
  binary_path: string
  sha256: string
  size?: number
  install_method: "upload" | "url" | "manifest_url" | string
  source_url?: string
  installed_at: string
  updated_at: string
}

type PluginPackageItem = {
  id: string
  category?: string
  display_name?: string
  version?: string
  description?: string
  running: boolean
  ready?: boolean
  installed?: boolean
  enabled?: boolean
  disabled?: boolean
  configured?: boolean
  instance_count?: number
  active_instance_count?: number
  core?: boolean
  builtin?: boolean
  embedded?: boolean
  socket_path?: string
  binary_path?: string
  source?: "builtin" | "external" | "override" | "socket" | "catalog" | "store" | string
  status?: "ready" | "unconfigured" | "disabled" | "stopped" | "not_installed" | string
  removable?: boolean
  has_builtin_fallback?: boolean
  compatible_editions?: string[]
  compatible?: boolean
  manifest: PluginManifest
  error?: string
  install_meta?: InstalledMeta
  can_upgrade?: boolean
}

type PackageListPayload = {
  edition?: string
  host: HostEnvInfo
  store_urls?: string[]
  default_store_url?: string
  packages: PluginPackageItem[]
}

type StorePluginItem = {
  id: string
  category: string
  display_name: string
  description?: string
  version?: string
  installed_version?: string
  latest_version?: string
  has_update?: boolean
  installed: boolean
  enabled: boolean
  disabled?: boolean
  configured?: boolean
  instance_count?: number
  active_instance_count?: number
  core?: boolean
  builtin?: boolean
  embedded?: boolean
  removable?: boolean
  has_builtin_fallback?: boolean
  source?: string
  status?: string
  compatible_editions?: string[]
  compatible: boolean
  platforms?: string[]
  platform_supported?: boolean
  remote_available?: boolean
  manifest_url?: string
  artifact_sha256?: string
  registry_source?: string
  can_upgrade?: boolean
}

type StoreListPayload = {
  edition?: string
  host?: HostEnvInfo
  store_urls?: string[]
  default_store_url?: string
  errors?: Array<{ url: string; error: string }>
  plugins: StorePluginItem[]
}

type StoreSourcesPayload = {
  store_urls: string[]
  effective_store_urls: string[]
  default_store_url: string
  max_sources?: number
}

type RegistryEntry = {
  id: string
  category?: string
  display_name?: string
  version?: string
  description?: string
  manifest_url: string
  installed?: boolean
  installed_version?: string
  installed_source?: string
  has_update?: boolean
}

type InspectURLPayload = {
  kind: "manifest" | "registry" | "artifact"
  url: string
  host_platform: string
  platform_supported: boolean
  available_platforms?: string[]
  manifest?: {
    id: string
    category?: string
    display_name?: string
    version?: string
    description?: string
    released_at?: string
  }
  matched_artifact?: {
    url: string
    sha256?: string
    size?: number
  }
  registry?: {
    name?: string
    updated_at?: string
    plugins: RegistryEntry[]
  }
  filename?: string
  content_length?: number
  existing?: boolean
  existing_version?: string
  existing_source?: string
  has_update?: boolean
}

type ConflictInfo = {
  plugin_id: string
  existing_version?: string
  incoming_version?: string
  existing_source?: string
  message: string
}

type Props = {
  tabBar?: ReactNode
  onCountChange?: (count: number) => void
  onChanged?: () => void
}

type CategoryFilter = "all" | "storage" | "source" | "downloader"
type LibraryView = "installed" | "store"

function parseCategoryFilter(raw: string | null): CategoryFilter {
  if (raw === "storage" || raw === "source" || raw === "downloader") return raw
  return "all"
}

function parseLibraryView(raw: string | null): LibraryView {
  return raw === "store" ? "store" : "installed"
}

function formatCategoryLabel(cat?: string): string {
  switch ((cat || "").toLowerCase()) {
    case "source":
      return "资源源"
    case "downloader":
      return "下载器"
    default:
      return "网盘存储"
  }
}

function formatSourceBadge(
  source?: string,
  core?: boolean,
): { label: string; variant: "default" | "blue" | "outline" | "success" | "warning" } {
  switch (source) {
    case "external":
      return { label: "外置安装", variant: "success" }
    case "override":
      return { label: "外置覆盖", variant: "warning" }
    case "socket":
      return { label: "外部挂载", variant: "blue" }
    case "catalog":
      return { label: "官方目录", variant: "blue" }
    case "builtin":
      return { label: core ? "核心内置" : "内置", variant: "outline" }
    default:
      return { label: "插件商店", variant: "outline" }
  }
}

function formatMethodLabel(method?: string): string {
  switch (method) {
    case "manifest_url":
      return "清单链接"
    case "url":
      return "直链安装"
    case "upload":
      return "手动上传"
    default:
      return "外置"
  }
}

function formatBytes(n?: number): string {
  if (!n || n <= 0) return ""
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`
  return `${(n / (1024 * 1024)).toFixed(1)} MB`
}

function configTargetForCategory(category?: string): string {
  switch ((category || "").toLowerCase()) {
    case "source":
      return "/settings/extensions?tab=sources"
    case "downloader":
      return "/downloaders?tab=config"
    default:
      return "/storage"
  }
}

export default function PluginPackagesPanel({ tabBar, onCountChange, onChanged }: Props) {
  const { toast } = useToast()
  const navigate = useNavigate()
  const [searchParams, setSearchParams] = useSearchParams()
  const fileInputRef = useRef<HTMLInputElement | null>(null)

  const [viewMode, setViewMode] = useState<LibraryView>(() => parseLibraryView(searchParams.get("view")))
  const [categoryFilter, setCategoryFilter] = useState<CategoryFilter>(() =>
    parseCategoryFilter(searchParams.get("category")),
  )
  const [searchText, setSearchText] = useState("")

  const [edition, setEdition] = useState("hexgate")
  const [host, setHost] = useState<HostEnvInfo | null>(null)
  const [packages, setPackages] = useState<PluginPackageItem[]>([])
  const [loading, setLoading] = useState(true)

  // Plugin Store state
  const [storePlugins, setStorePlugins] = useState<StorePluginItem[]>([])
  const [storeErrors, setStoreErrors] = useState<Array<{ url: string; error: string }>>([])
  const [storeLoading, setStoreLoading] = useState(false)
  const [storeLoaded, setStoreLoaded] = useState(false)
  const [installingStoreId, setInstallingStoreId] = useState("")
  const [togglingId, setTogglingId] = useState("")

  // Store Sources dialog state
  const [sourcesOpen, setSourcesOpen] = useState(false)
  const [sourcesLoading, setSourcesLoading] = useState(false)
  const [sourcesSaving, setSourcesSaving] = useState(false)
  const [storeSourceUrls, setStoreSourceUrls] = useState<string[]>([])
  const [defaultStoreUrl, setDefaultStoreUrl] = useState("")
  const [newSourceUrl, setNewSourceUrl] = useState("")

  // Upload dialog state
  const [uploadOpen, setUploadOpen] = useState(false)
  const [uploadFile, setUploadFile] = useState<File | null>(null)
  const [uploadSHA, setUploadSHA] = useState("")
  const [uploading, setUploading] = useState(false)
  const [uploadConflict, setUploadConflict] = useState<ConflictInfo | null>(null)
  const [dragOver, setDragOver] = useState(false)

  // URL install dialog state
  const [urlOpen, setUrlOpen] = useState(false)
  const [remoteURL, setRemoteURL] = useState("")
  const [remoteSHA, setRemoteSHA] = useState("")
  const [remoteAuth, setRemoteAuth] = useState("")
  const [remoteUseProxy, setRemoteUseProxy] = useState(false)
  const [inspecting, setInspecting] = useState(false)
  const [inspectResult, setInspectResult] = useState<InspectURLPayload | null>(null)
  const [installingURL, setInstallingURL] = useState(false)
  const [installingPluginId, setInstallingPluginId] = useState("")
  const [urlConflict, setUrlConflict] = useState<(ConflictInfo & { targetPluginId?: string }) | null>(null)

  // Upgrade & uninstall state
  const [checkingId, setCheckingId] = useState("")
  const [upgradingId, setUpgradingId] = useState("")
  const [updateMap, setUpdateMap] = useState<Record<string, { latest: string; hasUpdate: boolean }>>({})
  const [uninstallTarget, setUninstallTarget] = useState<PluginPackageItem | null>(null)
  const [uninstallDeleteInstances, setUninstallDeleteInstances] = useState(false)
  const [uninstallDeleteState, setUninstallDeleteState] = useState(false)
  const [uninstalling, setUninstalling] = useState(false)

  useEffect(() => {
    const paramView = searchParams.get("view")
    if (paramView) setViewMode(parseLibraryView(paramView))
    const paramCat = searchParams.get("category")
    if (paramCat) setCategoryFilter(parseCategoryFilter(paramCat))
  }, [searchParams])

  const switchView = (next: LibraryView) => {
    setViewMode(next)
    const nextParams = new URLSearchParams(searchParams)
    nextParams.set("tab", "packages")
    if (next === "store") {
      nextParams.set("view", "store")
    } else {
      nextParams.delete("view")
    }
    setSearchParams(nextParams, { replace: true })
  }

  const loadPackages = useCallback(async () => {
    setLoading(true)
    try {
      const res = await apiFetch("/api/plugins/packages")
      const data = (await res.json().catch(() => ({}))) as Partial<PackageListPayload> & { error?: string }
      if (!res.ok) {
        throw new Error(data.error || `加载插件库失败 (HTTP ${res.status})`)
      }
      const list = Array.isArray(data.packages) ? data.packages : []
      setHost(data.host || null)
      if (data.edition) setEdition(data.edition)
      if (data.default_store_url) setDefaultStoreUrl(data.default_store_url)
      setPackages(list)
      const installedCount = list.filter(p => p.installed !== false).length
      onCountChange?.(installedCount)
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "加载插件库失败") })
    } finally {
      setLoading(false)
    }
  }, [onCountChange, toast])

  const loadStore = useCallback(
    async (refresh = false) => {
      setStoreLoading(true)
      try {
        const qs = refresh ? "?refresh=1" : ""
        const res = await apiFetch(`/api/plugins/store${qs}`)
        const data = (await res.json().catch(() => ({}))) as Partial<StoreListPayload> & { error?: string }
        if (!res.ok) {
          throw new Error(data.error || `加载插件商店失败 (HTTP ${res.status})`)
        }
        setStorePlugins(Array.isArray(data.plugins) ? data.plugins : [])
        setStoreErrors(Array.isArray(data.errors) ? data.errors : [])
        if (data.edition) setEdition(data.edition)
        if (data.default_store_url) setDefaultStoreUrl(data.default_store_url)
        setStoreLoaded(true)
      } catch (err) {
        toast({ variant: "error", text: getErrorMessage(err, "加载插件商店失败") })
      } finally {
        setStoreLoading(false)
      }
    },
    [toast],
  )

  useEffect(() => {
    void loadPackages()
  }, [loadPackages])

  useEffect(() => {
    if (viewMode === "store" && !storeLoaded && !storeLoading) {
      void loadStore(false)
    }
  }, [viewMode, storeLoaded, storeLoading, loadStore])

  const installedPackages = useMemo(
    () => packages.filter(p => p.installed !== false),
    [packages],
  )

  const storeById = useMemo(() => {
    const map = new Map<string, StorePluginItem>()
    for (const item of storePlugins) map.set(item.id, item)
    return map
  }, [storePlugins])

  const filteredInstalled = useMemo(() => {
    const q = searchText.trim().toLowerCase()
    return installedPackages.filter(pkg => {
      const cat = (pkg.category || pkg.manifest?.category || "storage").toLowerCase()
      if (categoryFilter !== "all" && cat !== categoryFilter) return false
      if (!q) return true
      const hay = `${pkg.id} ${pkg.display_name || pkg.manifest?.display_name || ""} ${pkg.description || pkg.manifest?.description || ""}`.toLowerCase()
      return hay.includes(q)
    })
  }, [installedPackages, categoryFilter, searchText])

  const filteredStore = useMemo(() => {
    const q = searchText.trim().toLowerCase()
    return storePlugins
      .filter(item => {
        const cat = (item.category || "storage").toLowerCase()
        if (categoryFilter !== "all" && cat !== categoryFilter) return false
        if (!q) return true
        const hay = `${item.id} ${item.display_name || ""} ${item.description || ""}`.toLowerCase()
        return hay.includes(q)
      })
      .sort((a, b) => {
        // Show updatable first, then not-installed, then installed
        const rank = (x: StorePluginItem) => {
          if (x.has_update) return 0
          if (!x.installed) return 1
          return 2
        }
        return rank(a) - rank(b)
      })
  }, [storePlugins, categoryFilter, searchText])

  const enabledCount = useMemo(
    () => installedPackages.filter(p => p.enabled).length,
    [installedPackages],
  )

  const updatableCount = useMemo(
    () => storePlugins.filter(p => p.has_update).length,
    [storePlugins],
  )

  const handleToggleEnabled = async (pkg: PluginPackageItem, nextEnabled: boolean) => {
    if (nextEnabled && !pkg.configured) {
      toast({
        variant: "info",
        text: `「${pkg.display_name || pkg.manifest?.display_name || pkg.id}」尚未配置，请先点击配置添加实例`,
      })
      return
    }
    setTogglingId(pkg.id)
    try {
      const res = await apiFetch(`/api/plugins/packages/${encodeURIComponent(pkg.id)}/enabled`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ enabled: nextEnabled }),
      })
      const data = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(data.error || `切换插件状态失败 (HTTP ${res.status})`)
      }
      toast({
        variant: "success",
        text: nextEnabled
          ? `已启用插件「${pkg.display_name || pkg.manifest?.display_name || pkg.id}」`
          : `已停用插件「${pkg.display_name || pkg.manifest?.display_name || pkg.id}」`,
      })
      await loadPackages()
      if (storeLoaded) void loadStore(false)
      onChanged?.()
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "切换插件状态失败") })
    } finally {
      setTogglingId("")
    }
  }

  const handleInstallFromStore = async (item: StorePluginItem) => {
    setInstallingStoreId(item.id)
    try {
      const res = await apiFetch(`/api/plugins/packages/${encodeURIComponent(item.id)}/install`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          manifest_url: item.remote_available && item.manifest_url ? item.manifest_url : undefined,
          sha256: item.artifact_sha256 || undefined,
          allow_overwrite: item.installed,
        }),
      })
      const data = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(data.error || `安装插件失败 (HTTP ${res.status})`)
      }
      const modeHint =
        data.install_mode === "embedded_catalog"
          ? data.fallback_reason
            ? "（已自动启用内置目录驱动）"
            : "（已启用官方目录驱动）"
          : ""
      toast({
        variant: "success",
        text: item.installed
          ? `已升级插件「${item.display_name || item.id}」${modeHint}`
          : `已安装插件「${item.display_name || item.id}」${modeHint}，配置后将自动启用`,
      })
      await Promise.all([loadPackages(), loadStore(false)])
      onChanged?.()
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "安装插件失败") })
    } finally {
      setInstallingStoreId("")
    }
  }

  const openSourcesDialog = async () => {
    setSourcesOpen(true)
    setSourcesLoading(true)
    setNewSourceUrl("")
    try {
      const res = await apiFetch("/api/plugins/store/sources")
      const data = (await res.json().catch(() => ({}))) as Partial<StoreSourcesPayload> & { error?: string }
      if (!res.ok) {
        throw new Error(data.error || `读取商店来源失败 (HTTP ${res.status})`)
      }
      setStoreSourceUrls(Array.isArray(data.store_urls) ? data.store_urls : [])
      if (data.default_store_url) setDefaultStoreUrl(data.default_store_url)
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "读取商店来源失败") })
    } finally {
      setSourcesLoading(false)
    }
  }

  const addSourceDraft = () => {
    const trimmed = newSourceUrl.trim()
    if (!trimmed) return
    if (storeSourceUrls.includes(trimmed)) {
      setNewSourceUrl("")
      return
    }
    setStoreSourceUrls(prev => [...prev, trimmed])
    setNewSourceUrl("")
  }

  const saveStoreSources = async (urlsToSave: string[]) => {
    setSourcesSaving(true)
    try {
      const res = await apiFetch("/api/plugins/store/sources", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ urls: urlsToSave }),
      })
      const data = (await res.json().catch(() => ({}))) as Partial<StoreSourcesPayload> & { error?: string }
      if (!res.ok) {
        throw new Error(data.error || `保存商店来源失败 (HTTP ${res.status})`)
      }
      setStoreSourceUrls(Array.isArray(data.store_urls) ? data.store_urls : [])
      toast({
        variant: "success",
        text: urlsToSave.length === 0 ? "已恢复默认官方插件商店来源" : "已保存插件商店来源",
      })
      setSourcesOpen(false)
      await loadStore(true)
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "保存商店来源失败") })
    } finally {
      setSourcesSaving(false)
    }
  }

  const resetUploadDialog = () => {
    setUploadFile(null)
    setUploadSHA("")
    setUploadConflict(null)
    setDragOver(false)
  }

  const submitUpload = async (allowOverwrite = false) => {
    if (!uploadFile) {
      toast({ variant: "error", text: "请先选择插件文件" })
      return
    }
    setUploading(true)
    setUploadConflict(null)
    try {
      const form = new FormData()
      form.append("file", uploadFile)
      if (uploadSHA.trim()) form.append("sha256", uploadSHA.trim())
      if (allowOverwrite) form.append("allow_overwrite", "true")

      const res = await apiFetch("/api/plugins/packages/install/upload", {
        method: "POST",
        body: form,
      })
      const data = await res.json().catch(() => ({}))
      if (res.status === 409 && data.conflict) {
        setUploadConflict({
          plugin_id: data.plugin_id,
          existing_version: data.existing_version,
          incoming_version: data.incoming_version,
          existing_source: data.existing_source,
          message: data.error || "插件已存在",
        })
        return
      }
      if (!res.ok) {
        throw new Error(data.error || `安装失败 (HTTP ${res.status})`)
      }
      const installedName = data.package?.manifest?.display_name || data.package?.id || "插件"
      toast({
        variant: "success",
        text: data.replaced ? `已覆盖升级「${installedName}」` : `已安装插件「${installedName}」`,
      })
      setUploadOpen(false)
      resetUploadDialog()
      await loadPackages()
      if (storeLoaded) void loadStore(false)
      onChanged?.()
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "上传安装失败") })
    } finally {
      setUploading(false)
    }
  }

  const handleFileChange = (e: ChangeEvent<HTMLInputElement>) => {
    const f = e.target.files?.[0] || null
    setUploadFile(f)
    setUploadConflict(null)
  }

  const handleDrop = (e: DragEvent<HTMLDivElement>) => {
    e.preventDefault()
    setDragOver(false)
    const f = e.dataTransfer.files?.[0] || null
    if (f) {
      setUploadFile(f)
      setUploadConflict(null)
    }
  }

  const resetUrlDialog = () => {
    setRemoteURL("")
    setRemoteSHA("")
    setRemoteAuth("")
    setRemoteUseProxy(true)
    setInspectResult(null)
    setUrlConflict(null)
    setInstallingPluginId("")
  }

  const handleInspectURL = async () => {
    const trimmed = remoteURL.trim()
    if (!trimmed) {
      toast({ variant: "error", text: "请输入插件清单或压缩包链接" })
      return
    }
    setInspecting(true)
    setInspectResult(null)
    setUrlConflict(null)
    try {
      const res = await apiFetch("/api/plugins/packages/inspect-url", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          url: trimmed,
          auth_header: remoteAuth.trim() || undefined,
          use_proxy: remoteUseProxy,
        }),
      })
      const data = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(data.error || `解析链接失败 (HTTP ${res.status})`)
      }
      setInspectResult(data as InspectURLPayload)
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "解析链接失败") })
    } finally {
      setInspecting(false)
    }
  }

  const submitInstallURL = async (targetPluginId = "", allowOverwrite = false) => {
    const trimmed = remoteURL.trim()
    if (!trimmed) {
      toast({ variant: "error", text: "请输入下载链接" })
      return
    }
    setInstallingURL(true)
    setInstallingPluginId(targetPluginId)
    setUrlConflict(null)
    try {
      const res = await apiFetch("/api/plugins/packages/install/url", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          url: trimmed,
          plugin_id: targetPluginId || undefined,
          sha256: remoteSHA.trim() || undefined,
          auth_header: remoteAuth.trim() || undefined,
          use_proxy: remoteUseProxy,
          allow_overwrite: allowOverwrite,
        }),
      })
      const data = await res.json().catch(() => ({}))
      if (res.status === 409 && data.conflict) {
        setUrlConflict({
          plugin_id: data.plugin_id,
          existing_version: data.existing_version,
          incoming_version: data.incoming_version,
          existing_source: data.existing_source,
          message: data.error || "插件已存在",
          targetPluginId,
        })
        return
      }
      if (!res.ok) {
        throw new Error(data.error || `安装失败 (HTTP ${res.status})`)
      }
      const installedName = data.package?.manifest?.display_name || data.package?.id || "插件"
      toast({
        variant: "success",
        text: data.replaced ? `已覆盖升级「${installedName}」` : `已安装插件「${installedName}」`,
      })
      await loadPackages()
      if (storeLoaded) void loadStore(false)
      onChanged?.()
      if (inspectResult?.kind === "registry") {
        await handleInspectURL()
      } else {
        setUrlOpen(false)
        resetUrlDialog()
      }
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "链接安装失败") })
    } finally {
      setInstallingURL(false)
      setInstallingPluginId("")
    }
  }

  const handleCheckUpdate = async (pkg: PluginPackageItem) => {
    setCheckingId(pkg.id)
    try {
      const res = await apiFetch(`/api/plugins/packages/${encodeURIComponent(pkg.id)}/check-update`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({}),
      })
      const data = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(data.error || `检查更新失败 (HTTP ${res.status})`)
      }
      setUpdateMap(prev => ({
        ...prev,
        [pkg.id]: {
          latest: String(data.latest_version || ""),
          hasUpdate: Boolean(data.has_update),
        },
      }))
      toast({
        variant: data.has_update ? "info" : "success",
        text: data.has_update
          ? `「${pkg.display_name || pkg.manifest.display_name || pkg.id}」发现新版本 v${data.latest_version}`
          : `「${pkg.display_name || pkg.manifest.display_name || pkg.id}」已是最新版本`,
      })
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "检查更新失败") })
    } finally {
      setCheckingId("")
    }
  }

  const handleUpgrade = async (pkg: PluginPackageItem) => {
    setUpgradingId(pkg.id)
    try {
      const res = await apiFetch(`/api/plugins/packages/${encodeURIComponent(pkg.id)}/upgrade`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({}),
      })
      const data = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(data.error || `升级失败 (HTTP ${res.status})`)
      }
      setUpdateMap(prev => {
        const next = { ...prev }
        delete next[pkg.id]
        return next
      })
      toast({
        variant: "success",
        text: `已升级「${pkg.display_name || pkg.manifest.display_name || pkg.id}」至 v${data.package?.manifest?.version || ""}`,
      })
      await loadPackages()
      if (storeLoaded) void loadStore(false)
      onChanged?.()
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "升级插件失败") })
    } finally {
      setUpgradingId("")
    }
  }

  const confirmUninstall = async () => {
    if (!uninstallTarget) return
    setUninstalling(true)
    try {
      const qs = new URLSearchParams()
      if (uninstallDeleteInstances) qs.set("delete_instances", "true")
      if (uninstallDeleteState) qs.set("delete_state", "true")
      const res = await apiFetch(
        `/api/plugins/packages/${encodeURIComponent(uninstallTarget.id)}?${qs.toString()}`,
        { method: "DELETE" },
      )
      const data = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(data.error || `卸载失败 (HTTP ${res.status})`)
      }
      toast({
        variant: "success",
        text: data.fallback_builtin
          ? `已移除外置覆盖并回退核心内置「${uninstallTarget.id}」`
          : `已卸载插件「${uninstallTarget.display_name || uninstallTarget.manifest.display_name || uninstallTarget.id}」`,
      })
      setUninstallTarget(null)
      setUninstallDeleteInstances(false)
      setUninstallDeleteState(false)
      await loadPackages()
      if (storeLoaded) void loadStore(false)
      onChanged?.()
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "卸载插件失败") })
    } finally {
      setUninstalling(false)
    }
  }

  const installDisabled = host !== null && !host.install_enabled

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2.5">
        {tabBar}
        <div className="flex flex-wrap items-center gap-2">
          {host && (
            <Badge variant="outline" className="gap-1 font-mono text-[11px]">
              <HardDrive className="h-3 w-3" />
              {host.platform}
            </Badge>
          )}
          <Badge variant="outline" className="font-mono text-[11px]">
            {edition}
          </Badge>
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="h-8 gap-1.5 text-xs"
            onClick={() => {
              void loadPackages()
              if (viewMode === "store" || storeLoaded) {
                void loadStore(true)
              }
            }}
            disabled={loading || storeLoading}
          >
            <RefreshCw className={cn("h-3.5 w-3.5", (loading || storeLoading) && "animate-spin")} />
            刷新
          </Button>
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="h-8 gap-1.5 text-xs"
            onClick={() => void openSourcesDialog()}
          >
            <Globe className="h-3.5 w-3.5" />
            商店来源
          </Button>
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="h-8 gap-1.5 text-xs"
            disabled={installDisabled}
            onClick={() => {
              resetUrlDialog()
              setUrlOpen(true)
            }}
          >
            <Link2 className="h-3.5 w-3.5" />
            链接安装
          </Button>
          <Button
            type="button"
            size="sm"
            className="h-8 gap-1.5 text-xs"
            disabled={installDisabled}
            onClick={() => {
              resetUploadDialog()
              setUploadOpen(true)
            }}
          >
            <Upload className="h-3.5 w-3.5" />
            上传插件
          </Button>
        </div>
      </div>

      {installDisabled && (
        <div className="flex items-start gap-2.5 rounded-xl border border-amber-500/30 bg-amber-500/8 px-3.5 py-2.5 text-xs text-amber-700 dark:text-amber-300">
          <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
          <span>当前运行环境已设置 HEXGATE_ALLOW_PLUGIN_INSTALL=false，已禁用外置二进制上传与远程包下载（官方内置目录仍可按需启用）。</span>
        </div>
      )}

      <Card className="overflow-hidden">
        <CardHeader className="border-b border-border py-4">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="flex flex-wrap items-center gap-3">
              <div className="inline-flex rounded-xl border border-border bg-muted/40 p-0.5">
                <button
                  type="button"
                  onClick={() => switchView("installed")}
                  className={cn(
                    "inline-flex h-8 cursor-pointer items-center gap-1.5 rounded-lg px-3 text-xs font-medium transition-colors",
                    viewMode === "installed"
                      ? "bg-background text-foreground shadow-xs"
                      : "text-muted-foreground hover:text-foreground",
                  )}
                >
                  <Package className="h-3.5 w-3.5" />
                  已安装
                  <Badge variant="default" className="h-4 px-1.5 text-[10px]">
                    {installedPackages.length}
                  </Badge>
                </button>
                <button
                  type="button"
                  onClick={() => switchView("store")}
                  className={cn(
                    "inline-flex h-8 cursor-pointer items-center gap-1.5 rounded-lg px-3 text-xs font-medium transition-colors",
                    viewMode === "store"
                      ? "bg-background text-foreground shadow-xs"
                      : "text-muted-foreground hover:text-foreground",
                  )}
                >
                  <Store className="h-3.5 w-3.5" />
                  插件商店
                  {updatableCount > 0 && (
                    <Badge variant="warning" className="h-4 px-1.5 text-[10px]">
                      {updatableCount} 可更新
                    </Badge>
                  )}
                </button>
              </div>
              <div className="hidden md:block">
                <CardTitle className="text-xs font-medium text-foreground">
                  {viewMode === "installed"
                    ? `默认内置 115 / TG / qBittorrent，配置实例后自动启用 · 当前已启用 ${enabledCount}/${installedPackages.length}`
                    : "从官方 Lux-plugins 统一插件库或自定义源按需安装网盘驱动、资源源与下载器"}
                </CardTitle>
                <CardDescription className="text-[11px]">
                  {viewMode === "installed"
                    ? "支持统一 lux-uds.v1 外置插件热安装、覆盖升级与独立启停"
                    : "安装后默认处于待配置状态，前往对应模块添加实例后即自动激活"}
                </CardDescription>
              </div>
            </div>

            <div className="flex flex-wrap items-center gap-2">
              <div className="relative">
                <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
                <Input
                  value={searchText}
                  onChange={e => setSearchText(e.target.value)}
                  placeholder="搜索插件名称或 ID..."
                  className="h-7 w-44 pl-8 text-xs"
                />
              </div>
              <div className="flex flex-wrap items-center gap-1">
                {(
                  [
                    { id: "all", label: "全部" },
                    { id: "storage", label: "网盘存储" },
                    { id: "source", label: "资源源" },
                    { id: "downloader", label: "下载器" },
                  ] as const
                ).map(opt => (
                  <button
                    key={opt.id}
                    type="button"
                    onClick={() => setCategoryFilter(opt.id)}
                    className={cn(
                      "h-7 cursor-pointer rounded-lg border px-2.5 text-xs font-medium transition-colors",
                      categoryFilter === opt.id
                        ? "border-transparent bg-primary/12 text-primary"
                        : "border-border bg-transparent text-muted-foreground hover:text-foreground",
                    )}
                  >
                    {opt.label}
                  </button>
                ))}
              </div>
            </div>
          </div>
        </CardHeader>

        <CardContent className="p-0">
          {viewMode === "installed" ? (
            loading && installedPackages.length === 0 ? (
              <div className="flex items-center justify-center gap-2 py-12 text-xs text-muted-foreground">
                <Loader2 className="h-4 w-4 animate-spin" />
                正在加载已安装插件...
              </div>
            ) : filteredInstalled.length === 0 ? (
              <div className="flex flex-col items-center justify-center gap-2.5 py-12 text-center text-xs text-muted-foreground">
                <span>当前筛选条件下暂无已安装插件</span>
                <Button type="button" variant="outline" size="sm" className="h-7 gap-1 text-xs" onClick={() => switchView("store")}>
                  <Store className="h-3.5 w-3.5" />
                  浏览插件商店
                </Button>
              </div>
            ) : (
              <div className="divide-y divide-border">
                {filteredInstalled.map(pkg => {
                  const srcBadge = formatSourceBadge(pkg.source, pkg.core)
                  const storeItem = storeById.get(pkg.id)
                  const upd = updateMap[pkg.id] || (storeItem?.has_update ? { latest: storeItem.latest_version || "", hasUpdate: true } : undefined)
                  const isChecking = checkingId === pkg.id
                  const isUpgrading = upgradingId === pkg.id
                  const isToggling = togglingId === pkg.id
                  const displayName = pkg.display_name || pkg.manifest?.display_name || pkg.id
                  const description = pkg.description || pkg.manifest?.description || ""
                  const category = pkg.category || pkg.manifest?.category || "storage"
                  const version = pkg.version || pkg.manifest?.version || ""
                  const instCount = pkg.instance_count ?? 0

                  return (
                    <div
                      key={pkg.id}
                      className="flex flex-wrap items-center justify-between gap-3 px-4 py-3.5 transition-colors hover:bg-muted/20"
                    >
                      <div className="min-w-0 flex-1 space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="text-[13.5px] font-medium text-foreground">{displayName}</span>
                          <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground">
                            {pkg.id}
                          </code>
                          {version && (
                            <Badge variant="outline" className="font-mono text-[11px]">
                              v{version}
                            </Badge>
                          )}
                          <Badge variant="default" className="text-[11px]">
                            {formatCategoryLabel(category)}
                          </Badge>
                          <Badge variant={srcBadge.variant} className="text-[11px]">
                            {srcBadge.label}
                          </Badge>
                          {pkg.enabled ? (
                            <Badge variant="success" className="gap-1 text-[11px]">
                              <CheckCircle2 className="h-3 w-3" />
                              已启用{instCount > 0 ? ` (${instCount})` : ""}
                            </Badge>
                          ) : pkg.configured ? (
                            <Badge variant="outline" className="text-[11px] text-muted-foreground">
                              已停用{instCount > 0 ? ` (${instCount} 实例)` : ""}
                            </Badge>
                          ) : (
                            <Badge variant="warning" className="text-[11px]">
                              待配置
                            </Badge>
                          )}
                          {pkg.compatible === false && (
                            <Badge variant="destructive" className="text-[11px]">
                              版本不兼容
                            </Badge>
                          )}
                          {upd?.hasUpdate && (
                            <Badge variant="warning" className="gap-1 text-[11px]">
                              <ArrowUpCircle className="h-3 w-3" />
                              可升级 v{upd.latest}
                            </Badge>
                          )}
                        </div>

                        {description && (
                          <div className="text-xs text-muted-foreground">{description}</div>
                        )}

                        <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[11px] text-muted-foreground">
                          {pkg.install_meta ? (
                            <>
                              <span>来源：{formatMethodLabel(pkg.install_meta.install_method)}</span>
                              {pkg.install_meta.size ? <span>体积：{formatBytes(pkg.install_meta.size)}</span> : null}
                              {pkg.install_meta.sha256 && (
                                <span className="font-mono">SHA256: {pkg.install_meta.sha256.slice(0, 12)}…</span>
                              )}
                            </>
                          ) : (
                            <span className="font-mono text-[10.5px]">
                              {pkg.core ? "核心内置 · 随主程序提供" : "官方内置目录 · 可随时卸载"}
                            </span>
                          )}
                        </div>

                        {pkg.error && <div className="text-[11px] text-destructive">{pkg.error}</div>}
                      </div>

                      <div className="flex flex-wrap items-center gap-2">
                        <div
                          className="flex items-center gap-1.5"
                          title={pkg.configured ? (pkg.enabled ? "点击停用此插件" : "点击启用此插件") : "请先配置实例后再启用"}
                        >
                          <Switch
                            checked={Boolean(pkg.enabled)}
                            disabled={isToggling || (!pkg.enabled && !pkg.configured)}
                            onCheckedChange={checked => void handleToggleEnabled(pkg, checked)}
                          />
                        </div>

                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          className="h-7 gap-1 px-2.5 text-xs"
                          onClick={() => navigate(configTargetForCategory(category))}
                        >
                          <Settings2 className="h-3 w-3" />
                          配置
                        </Button>

                        {pkg.can_upgrade && !installDisabled && (
                          <>
                            <Button
                              type="button"
                              variant="outline"
                              size="sm"
                              className="h-7 px-2.5 text-xs"
                              disabled={isChecking || isUpgrading}
                              onClick={() => void handleCheckUpdate(pkg)}
                            >
                              {isChecking ? <Loader2 className="mr-1 h-3 w-3 animate-spin" /> : null}
                              检查更新
                            </Button>
                            {upd?.hasUpdate && (
                              <Button
                                type="button"
                                size="sm"
                                className="h-7 gap-1 px-2.5 text-xs"
                                disabled={isUpgrading}
                                onClick={() => void handleUpgrade(pkg)}
                              >
                                {isUpgrading ? (
                                  <Loader2 className="h-3 w-3 animate-spin" />
                                ) : (
                                  <ArrowUpCircle className="h-3 w-3" />
                                )}
                                升级
                              </Button>
                            )}
                          </>
                        )}

                        {pkg.removable && (
                          <Button
                            type="button"
                            variant="outline"
                            size="sm"
                            className="h-7 gap-1 px-2.5 text-xs text-destructive hover:text-destructive"
                            onClick={() => {
                              setUninstallTarget(pkg)
                              setUninstallDeleteInstances(false)
                              setUninstallDeleteState(false)
                            }}
                          >
                            <Trash2 className="h-3 w-3" />
                            {pkg.has_builtin_fallback ? "回退内置" : "卸载"}
                          </Button>
                        )}
                      </div>
                    </div>
                  )
                })}
              </div>
            )
          ) : (
            <div>
              {storeErrors.length > 0 && (
                <div className="border-b border-amber-500/20 bg-amber-500/8 px-4 py-2.5 text-xs text-amber-700 dark:text-amber-300">
                  <div className="flex items-center gap-1.5 font-medium">
                    <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                    部分远程商店来源拉取失败（仍可安装官方内置目录插件）
                  </div>
                  <div className="mt-1 space-y-0.5 text-[11px] opacity-90">
                    {storeErrors.map((e, i) => (
                      <div key={`${e.url}-${i}`} className="truncate">
                        {e.url ? `${e.url}: ` : ""}
                        {e.error}
                      </div>
                    ))}
                  </div>
                </div>
              )}

              {storeLoading && storePlugins.length === 0 ? (
                <div className="flex items-center justify-center gap-2 py-12 text-xs text-muted-foreground">
                  <Loader2 className="h-4 w-4 animate-spin" />
                  正在拉取插件商店目录...
                </div>
              ) : filteredStore.length === 0 ? (
                <div className="py-12 text-center text-xs text-muted-foreground">
                  当前筛选条件下暂无可用插件
                </div>
              ) : (
                <div className="grid gap-3 p-4 sm:grid-cols-2">
                  {filteredStore.map(item => {
                    const busy = installingStoreId === item.id
                    const canInstall =
                      item.compatible &&
                      (item.embedded || (!installDisabled && item.remote_available && item.platform_supported !== false))

                    return (
                      <div
                        key={item.id}
                        className="flex flex-col justify-between gap-3 rounded-xl border border-border bg-card p-3.5 transition-colors hover:border-primary/40"
                      >
                        <div className="space-y-1.5">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span className="text-[13.5px] font-semibold text-foreground">
                              {item.display_name || item.id}
                            </span>
                            <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-[10.5px] text-muted-foreground">
                              {item.id}
                            </code>
                            {item.latest_version && (
                              <Badge variant="outline" className="font-mono text-[10.5px]">
                                v{item.latest_version}
                              </Badge>
                            )}
                          </div>

                          <div className="flex flex-wrap items-center gap-1.5">
                            <Badge variant="default" className="text-[10.5px]">
                              {formatCategoryLabel(item.category)}
                            </Badge>
                            {item.core ? (
                              <Badge variant="outline" className="text-[10.5px]">
                                核心内置
                              </Badge>
                            ) : item.remote_available ? (
                              <Badge variant="blue" className="text-[10.5px]">
                                插件商店
                              </Badge>
                            ) : (
                              <Badge variant="outline" className="text-[10.5px]">
                                官方目录
                              </Badge>
                            )}
                            {!item.compatible ? (
                              <Badge
                                variant="destructive"
                                className="text-[10.5px]"
                                title={`要求版本: ${(item.compatible_editions || []).join(", ")}`}
                              >
                                版本不兼容
                              </Badge>
                            ) : item.installed ? (
                              item.has_update ? (
                                <Badge variant="warning" className="text-[10.5px]">
                                  已装 v{item.installed_version || "?"} · 可更新
                                </Badge>
                              ) : (
                                <Badge variant="success" className="text-[10.5px]">
                                  已安装
                                </Badge>
                              )
                            ) : null}
                            {item.remote_available && !item.embedded && item.platform_supported === false && (
                              <Badge variant="outline" className="text-[10.5px] text-muted-foreground">
                                无当前架构包
                              </Badge>
                            )}
                          </div>

                          <p className="line-clamp-2 text-xs leading-relaxed text-muted-foreground">
                            {item.description || "Hexgate 扩展插件"}
                          </p>
                        </div>

                        <div className="flex items-center justify-between gap-2 border-t border-border/60 pt-2.5">
                          <span className="truncate font-mono text-[10.5px] text-muted-foreground">
                            {item.platforms && item.platforms.length > 0
                              ? item.platforms.join(" · ")
                              : item.embedded
                                ? "全平台可用"
                                : ""}
                          </span>
                          <div className="flex shrink-0 items-center gap-1.5">
                            {item.installed && (
                              <Button
                                type="button"
                                variant="outline"
                                size="sm"
                                className="h-7 gap-1 px-2.5 text-xs"
                                onClick={() => navigate(configTargetForCategory(item.category))}
                              >
                                <Settings2 className="h-3 w-3" />
                                去配置
                              </Button>
                            )}
                            {!item.installed || item.has_update ? (
                              <Button
                                type="button"
                                size="sm"
                                className="h-7 gap-1 px-2.5 text-xs"
                                disabled={!canInstall || busy || Boolean(installingStoreId)}
                                onClick={() => void handleInstallFromStore(item)}
                              >
                                {busy ? (
                                  <Loader2 className="h-3 w-3 animate-spin" />
                                ) : item.has_update ? (
                                  <ArrowUpCircle className="h-3 w-3" />
                                ) : (
                                  <Download className="h-3 w-3" />
                                )}
                                {item.has_update ? "升级" : "安装"}
                              </Button>
                            ) : null}
                          </div>
                        </div>
                      </div>
                    )
                  })}
                </div>
              )}
            </div>
          )}
        </CardContent>
      </Card>

      {/* Store Sources Management Dialog */}
      <Dialog open={sourcesOpen} onOpenChange={setSourcesOpen}>
        <DialogContent className="max-w-lg">
          <DialogHeader>
            <DialogTitle className="flex items-center gap-2 text-base">
              <Globe className="h-4 w-4 text-primary" />
              插件商店来源管理
            </DialogTitle>
            <DialogDescription className="text-xs">
              默认接入官方 Lux-plugins 统一插件库；支持添加自定义仓库索引 JSON 或 GitHub 仓库地址（如 https://github.com/org/repo）。
            </DialogDescription>
          </DialogHeader>

          <div className="space-y-3 text-xs">
            <div className="flex gap-2">
              <Input
                value={newSourceUrl}
                onChange={e => setNewSourceUrl(e.target.value)}
                onKeyDown={e => {
                  if (e.key === "Enter") {
                    e.preventDefault()
                    addSourceDraft()
                  }
                }}
                placeholder="https://github.com/Qoo-330ml/Lux-plugins 或 index.json 链接"
                className="text-xs"
              />
              <Button type="button" variant="outline" size="sm" className="shrink-0 gap-1" onClick={addSourceDraft}>
                <Plus className="h-3.5 w-3.5" />
                添加
              </Button>
            </div>

            {sourcesLoading ? (
              <div className="flex items-center justify-center gap-2 py-6 text-muted-foreground">
                <Loader2 className="h-4 w-4 animate-spin" />
                正在读取商店来源...
              </div>
            ) : storeSourceUrls.length === 0 ? (
              <div className="rounded-xl border border-dashed border-border bg-muted/20 p-3 text-[11px] text-muted-foreground">
                <div>当前使用默认官方商店源：</div>
                <code className="mt-1 block break-all font-mono text-foreground">
                  {defaultStoreUrl || "https://raw.githubusercontent.com/Qoo-330ml/Lux-plugins/main/index.json"}
                </code>
              </div>
            ) : (
              <div className="space-y-1.5">
                {storeSourceUrls.map((url, idx) => (
                  <div
                    key={`${url}-${idx}`}
                    className="flex items-center justify-between gap-2 rounded-lg border border-border bg-muted/20 px-3 py-2"
                  >
                    <span className="min-w-0 flex-1 truncate font-mono text-[11px]" title={url}>
                      {url}
                    </span>
                    <Button
                      type="button"
                      variant="ghost"
                      size="sm"
                      className="h-6 px-2 text-destructive hover:text-destructive"
                      onClick={() => setStoreSourceUrls(prev => prev.filter((_, i) => i !== idx))}
                    >
                      <Trash2 className="h-3 w-3" />
                    </Button>
                  </div>
                ))}
              </div>
            )}
          </div>

          <DialogFooter className="flex-wrap justify-between gap-2 sm:justify-between">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="text-xs text-muted-foreground"
              disabled={sourcesSaving || storeSourceUrls.length === 0}
              onClick={() => void saveStoreSources([])}
            >
              恢复官方默认
            </Button>
            <div className="flex items-center gap-2">
              <Button type="button" variant="outline" size="sm" onClick={() => setSourcesOpen(false)}>
                取消
              </Button>
              <Button
                type="button"
                size="sm"
                disabled={sourcesSaving}
                onClick={() => void saveStoreSources(storeSourceUrls)}
              >
                {sourcesSaving && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                保存并刷新商店
              </Button>
            </div>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Local Upload Install Dialog */}
      <Dialog
        open={uploadOpen}
        onOpenChange={open => {
          setUploadOpen(open)
          if (!open) resetUploadDialog()
        }}
      >
        <DialogContent className="max-w-lg">
          <DialogHeader>
            <DialogTitle className="flex items-center gap-2 text-base">
              <Upload className="h-4 w-4 text-primary" />
              上传安装插件包
            </DialogTitle>
            <DialogDescription className="text-xs">
              支持统一格式 .zip（含 manifest.json）、.tar.gz 或单个可执行二进制。安装前会自动校验本机架构（{host?.platform || "当前平台"}）并执行沙箱预检。
            </DialogDescription>
          </DialogHeader>

          <div className="space-y-3 text-xs">
            <div
              onDragOver={e => {
                e.preventDefault()
                setDragOver(true)
              }}
              onDragLeave={() => setDragOver(false)}
              onDrop={handleDrop}
              onClick={() => fileInputRef.current?.click()}
              className={cn(
                "flex cursor-pointer flex-col items-center justify-center gap-2 rounded-xl border-2 border-dashed p-6 text-center transition-colors",
                dragOver ? "border-primary bg-primary/5" : "border-border hover:border-primary/50 hover:bg-muted/30",
              )}
            >
              <Upload className="h-6 w-6 text-muted-foreground" />
              {uploadFile ? (
                <div className="space-y-0.5">
                  <div className="font-medium text-foreground">{uploadFile.name}</div>
                  <div className="text-[11px] text-muted-foreground">{formatBytes(uploadFile.size)}</div>
                </div>
              ) : (
                <div className="space-y-0.5">
                  <div className="font-medium text-foreground">点击选择或拖拽插件文件到此处</div>
                  <div className="text-[11px] text-muted-foreground">最大支持 128 MB，自动识别 lux-uds.v1 / vfs.v1 插件</div>
                </div>
              )}
              <input ref={fileInputRef} type="file" className="hidden" onChange={handleFileChange} />
            </div>

            <div className="space-y-1">
              <Label className="text-xs">期望 SHA-256 校验值（可选）</Label>
              <Input
                value={uploadSHA}
                onChange={e => setUploadSHA(e.target.value)}
                placeholder="留空跳过校验，填写则强制比对文件摘要"
                className="font-mono text-xs"
              />
            </div>

            {uploadConflict && (
              <div className="space-y-2 rounded-xl border border-amber-500/40 bg-amber-500/10 p-3 text-xs">
                <div className="flex items-center gap-1.5 font-medium text-amber-700 dark:text-amber-300">
                  <AlertTriangle className="h-4 w-4 shrink-0" />
                  插件「{uploadConflict.plugin_id}」已存在
                </div>
                <p className="text-[11px] text-muted-foreground">
                  当前版本：{uploadConflict.existing_version || "未知"}（{uploadConflict.existing_source === "builtin" ? "内置" : "外置"}）
                  → 待安装版本：{uploadConflict.incoming_version || "未知"}。覆盖安装会保留已有实例配置并热重载插件。
                </p>
              </div>
            )}
          </div>

          <DialogFooter>
            <Button type="button" variant="outline" size="sm" onClick={() => setUploadOpen(false)}>
              取消
            </Button>
            {uploadConflict ? (
              <Button type="button" size="sm" disabled={uploading} onClick={() => void submitUpload(true)}>
                {uploading && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                确认覆盖升级
              </Button>
            ) : (
              <Button type="button" size="sm" disabled={!uploadFile || uploading} onClick={() => void submitUpload(false)}>
                {uploading && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                校验并安装
              </Button>
            )}
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Remote URL Install Dialog */}
      <Dialog
        open={urlOpen}
        onOpenChange={open => {
          setUrlOpen(open)
          if (!open) resetUrlDialog()
        }}
      >
        <DialogContent className="max-w-xl">
          <DialogHeader>
            <DialogTitle className="flex items-center gap-2 text-base">
              <Link2 className="h-4 w-4 text-primary" />
              通过链接安装插件
            </DialogTitle>
            <DialogDescription className="text-xs">
              支持插件清单 JSON（自动匹配 {host?.platform || "当前架构"} 并支持后续一键升级）、Lux-plugins / Hexgate 仓库索引 JSON，或压缩包直链。
            </DialogDescription>
          </DialogHeader>

          <div className="space-y-3 text-xs">
            <div className="space-y-1">
              <Label className="text-xs">插件清单 / 仓库索引 / 压缩包链接</Label>
              <div className="flex gap-2">
                <Input
                  value={remoteURL}
                  onChange={e => {
                    setRemoteURL(e.target.value)
                    setInspectResult(null)
                    setUrlConflict(null)
                  }}
                  placeholder="https://example.com/index.json（支持 https://<token>@... 或 ?token=... 免填 Header）"
                  className="text-xs"
                />
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="shrink-0"
                  disabled={inspecting || !remoteURL.trim()}
                  onClick={() => void handleInspectURL()}
                >
                  {inspecting ? <Loader2 className="mr-1 h-3.5 w-3.5 animate-spin" /> : null}
                  解析预览
                </Button>
              </div>
            </div>

            <div className="grid gap-3 sm:grid-cols-2">
              <div className="space-y-1">
                <Label className="text-xs">私有仓库认证 Header（可选，链接自带 Token 时可留空）</Label>
                <Input
                  type="password"
                  value={remoteAuth}
                  onChange={e => setRemoteAuth(e.target.value)}
                  placeholder="Bearer ghp_xxx 或 Header: Value"
                  className="text-xs"
                />
              </div>
              <div className="space-y-1">
                <Label className="text-xs">期望 SHA-256（可选，直链时生效）</Label>
                <Input
                  value={remoteSHA}
                  onChange={e => setRemoteSHA(e.target.value)}
                  placeholder="清单模式会自动使用清单内摘要"
                  className="font-mono text-xs"
                />
              </div>
            </div>

            <label className="flex items-center gap-2 text-xs text-muted-foreground">
              <Switch checked={remoteUseProxy} onCheckedChange={setRemoteUseProxy} />
              <span>下载时使用系统代理</span>
            </label>

            {inspectResult && inspectResult.kind === "manifest" && inspectResult.manifest && (
              <div className="space-y-2 rounded-xl border border-border bg-muted/25 p-3">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex items-center gap-2">
                    <ShieldCheck className="h-4 w-4 text-primary" />
                    <span className="font-medium text-foreground">
                      {inspectResult.manifest.display_name || inspectResult.manifest.id}
                    </span>
                    <Badge variant="outline" className="font-mono text-[11px]">
                      v{inspectResult.manifest.version || "?"}
                    </Badge>
                    <Badge variant="default" className="text-[11px]">
                      {formatCategoryLabel(inspectResult.manifest.category)}
                    </Badge>
                  </div>
                  {inspectResult.platform_supported ? (
                    <Badge variant="success" className="text-[11px]">
                      已匹配 {inspectResult.host_platform}
                    </Badge>
                  ) : (
                    <Badge variant="destructive" className="text-[11px]">
                      不支持 {inspectResult.host_platform}
                    </Badge>
                  )}
                </div>
                {inspectResult.manifest.description && (
                  <p className="text-[11px] text-muted-foreground">{inspectResult.manifest.description}</p>
                )}
                {inspectResult.matched_artifact?.sha256 && (
                  <div className="font-mono text-[11px] text-muted-foreground">
                    SHA256: {inspectResult.matched_artifact.sha256}
                  </div>
                )}
                {!inspectResult.platform_supported && inspectResult.available_platforms && (
                  <div className="text-[11px] text-destructive">
                    可用平台：{inspectResult.available_platforms.join(", ") || "无"}
                  </div>
                )}
              </div>
            )}

            {inspectResult && inspectResult.kind === "registry" && inspectResult.registry && (
              <div className="space-y-2 rounded-xl border border-border bg-muted/25 p-3">
                <div className="flex items-center justify-between">
                  <span className="font-medium text-foreground">
                    {inspectResult.registry.name || "插件仓库索引"}
                  </span>
                  <Badge variant="default" className="text-[11px]">
                    {inspectResult.registry.plugins.length} 个可用插件
                  </Badge>
                </div>
                <div className="max-h-60 space-y-1.5 overflow-y-auto pr-1">
                  {inspectResult.registry.plugins.map(entry => {
                    const busy = installingURL && installingPluginId === entry.id
                    return (
                      <div
                        key={entry.id}
                        className="flex items-center justify-between gap-2 rounded-lg border border-border/70 bg-background px-3 py-2"
                      >
                        <div className="min-w-0">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span className="font-medium text-foreground">
                              {entry.display_name || entry.id}
                            </span>
                            <code className="text-[11px] text-muted-foreground">{entry.id}</code>
                            {entry.version && (
                              <Badge variant="outline" className="font-mono text-[10px]">
                                v{entry.version}
                              </Badge>
                            )}
                            {entry.installed && (
                              <Badge variant={entry.has_update ? "warning" : "success"} className="text-[10px]">
                                {entry.has_update
                                  ? `已装 v${entry.installed_version} · 可升级`
                                  : `已装 v${entry.installed_version || "?"}`}
                              </Badge>
                            )}
                          </div>
                          {entry.description && (
                            <div className="mt-0.5 truncate text-[11px] text-muted-foreground">
                              {entry.description}
                            </div>
                          )}
                        </div>
                        <Button
                          type="button"
                          size="sm"
                          variant={entry.installed && !entry.has_update ? "outline" : "default"}
                          className="h-7 shrink-0 gap-1 px-2.5 text-xs"
                          disabled={installingURL}
                          onClick={() => void submitInstallURL(entry.id, Boolean(entry.installed))}
                        >
                          {busy ? <Loader2 className="h-3 w-3 animate-spin" /> : <Download className="h-3 w-3" />}
                          {entry.installed ? (entry.has_update ? "升级" : "重装") : "安装"}
                        </Button>
                      </div>
                    )
                  })}
                </div>
              </div>
            )}

            {inspectResult && inspectResult.kind === "artifact" && (
              <div className="rounded-xl border border-border bg-muted/25 p-3 text-[11px] text-muted-foreground">
                识别为直链文件：<span className="font-medium text-foreground">{inspectResult.filename || "plugin.bin"}</span>
                {inspectResult.content_length && inspectResult.content_length > 0
                  ? `（${formatBytes(inspectResult.content_length)}）`
                  : ""}
                ，下载后将自动校验本机架构与 Manifest。
              </div>
            )}

            {urlConflict && (
              <div className="space-y-1.5 rounded-xl border border-amber-500/40 bg-amber-500/10 p-3 text-xs">
                <div className="flex items-center gap-1.5 font-medium text-amber-700 dark:text-amber-300">
                  <AlertTriangle className="h-4 w-4 shrink-0" />
                  插件「{urlConflict.plugin_id}」已存在
                </div>
                <p className="text-[11px] text-muted-foreground">
                  当前版本：{urlConflict.existing_version || "未知"} → 待安装版本：{urlConflict.incoming_version || "未知"}。
                </p>
              </div>
            )}
          </div>

          <DialogFooter>
            <Button type="button" variant="outline" size="sm" onClick={() => setUrlOpen(false)}>
              关闭
            </Button>
            {urlConflict ? (
              <Button
                type="button"
                size="sm"
                disabled={installingURL}
                onClick={() => void submitInstallURL(urlConflict.targetPluginId || "", true)}
              >
                {installingURL && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                确认覆盖升级
              </Button>
            ) : inspectResult?.kind !== "registry" ? (
              <Button
                type="button"
                size="sm"
                disabled={
                  installingURL ||
                  !remoteURL.trim() ||
                  (inspectResult?.kind === "manifest" && !inspectResult.platform_supported)
                }
                onClick={() => void submitInstallURL("", Boolean(inspectResult?.existing))}
              >
                {installingURL && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                {inspectResult?.existing ? "覆盖升级" : "下载并安装"}
              </Button>
            ) : null}
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Uninstall Confirm Dialog */}
      <Dialog open={Boolean(uninstallTarget)} onOpenChange={open => !open && setUninstallTarget(null)}>
        <DialogContent className="max-w-md">
          <DialogHeader>
            <DialogTitle className="text-base">
              {uninstallTarget?.has_builtin_fallback ? "移除外置覆盖并回退内置" : "卸载插件"}
            </DialogTitle>
            <DialogDescription className="text-xs">
              {uninstallTarget?.has_builtin_fallback
                ? `将删除「${uninstallTarget?.display_name || uninstallTarget?.manifest.display_name || uninstallTarget?.id}」的外置安装包并自动切回核心内置版本。`
                : `将卸载「${uninstallTarget?.display_name || uninstallTarget?.manifest.display_name || uninstallTarget?.id}」并移回插件商店，之后可随时重新安装。`}
            </DialogDescription>
          </DialogHeader>

          <div className="space-y-2.5 text-xs">
            <label className="flex items-center justify-between gap-3 rounded-lg border border-border px-3 py-2">
              <span>同时删除关联的插件实例配置</span>
              <Switch checked={uninstallDeleteInstances} onCheckedChange={setUninstallDeleteInstances} />
            </label>
            <label className="flex items-center justify-between gap-3 rounded-lg border border-border px-3 py-2">
              <span>同时清理插件运行状态与本地缓存</span>
              <Switch checked={uninstallDeleteState} onCheckedChange={setUninstallDeleteState} />
            </label>
          </div>

          <DialogFooter>
            <Button type="button" variant="outline" size="sm" onClick={() => setUninstallTarget(null)}>
              取消
            </Button>
            <Button
              type="button"
              variant="destructive"
              size="sm"
              disabled={uninstalling}
              onClick={() => void confirmUninstall()}
            >
              {uninstalling && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
              确认{uninstallTarget?.has_builtin_fallback ? "回退" : "卸载"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
