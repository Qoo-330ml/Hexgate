import { type ReactNode, useCallback, useEffect, useMemo, useState } from "react"
import { Plus } from "lucide-react"
import { apiFetch } from "@/lib/utils"
import { getErrorMessage } from "@/lib/config"
import { useToast } from "@/lib/toast"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import PluginSandboxFrame from "@/components/PluginSandboxFrame"
import {
  PTPolicyDrawer,
  PTPolicySummaryStrip,
  PTSiteCatalogModal,
} from "./PTManagementPanel"
import CustomSiteAdapterDialog, { type CustomPTAdapterView } from "./CustomSiteAdapterDialog"
import {
  DiagnoseResultDialog,
  EngineStatusDialog,
  TGHistoryIndexDialog,
} from "./SourceAuxDialogs"
import { usePTManagement } from "./usePTManagement"
import { useTGHistoryIndex } from "./useTGHistoryIndex"
import GeneralSourcesCard from "./GeneralSourcesCard"
import Dian115ExplorerDialog from "./Dian115ExplorerDialog"
import PTSourcesCard from "./PTSourcesCard"
import SourceInstanceEditorDrawer from "./SourceInstanceEditorDrawer"
import {
  buildCreateDraft,
  buildCustomAdapterDraft,
  buildEditDraft,
  buildPTSitePresetDraft,
  sourceTypeMeta,
  type SourceEditorDraft,
  type SourceSandboxTarget,
} from "./sourcePluginUtils"
import type {
  PluginDescriptor,
  PluginInstance,
  PTSiteCatalogItem,
  SourceDiagnoseResponse,
  SourceFeedDemand,
} from "./types"

type Props = {
  view?: "general" | "pt"
  tabBar?: ReactNode
  onChanged?: () => void
  onCountsChange?: (counts: { general: number; pt: number }) => void
}

export default function SourcePluginsPanel({ view = "general", tabBar, onChanged, onCountsChange }: Props) {
  const { toast } = useToast()
  const [plugins, setPlugins] = useState<PluginDescriptor[]>([])
  const [instances, setInstances] = useState<PluginInstance[]>([])
  const [feedDemands, setFeedDemands] = useState<SourceFeedDemand[]>([])
  const [loading, setLoading] = useState(true)
  const [togglingId, setTogglingId] = useState("")

  // Dialogs & drawers
  const [addPickerOpen, setAddPickerOpen] = useState(false)
  const [engineModalOpen, setEngineModalOpen] = useState(false)
  const [ptCatalogOpen, setPtCatalogOpen] = useState(false)
  const [ptPolicyDrawerOpen, setPtPolicyDrawerOpen] = useState(false)
  const [customAdapterOpen, setCustomAdapterOpen] = useState(false)
  const [sandboxTarget, setSandboxTarget] = useState<SourceSandboxTarget | null>(null)
  const [explorerInstance, setExplorerInstance] = useState<PluginInstance | null>(null)
  const [editorDraft, setEditorDraft] = useState<SourceEditorDraft | null>(null)

  const [discoveringInstanceId, setDiscoveringInstanceId] = useState("")
  const [copiedRSSKey, setCopiedRSSKey] = useState("")
  const [diagTarget, setDiagTarget] = useState("")
  const [diagResult, setDiagResult] = useState<{ name: string; data: SourceDiagnoseResponse } | null>(null)
  const [checkinTarget, setCheckinTarget] = useState("")
  const [ptCatalogRefreshKey, setPtCatalogRefreshKey] = useState(0)

  const ptState = usePTManagement(ptCatalogRefreshKey)
  const history = useTGHistoryIndex()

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

  useEffect(() => {
    void loadSources()
  }, [loadSources])

  const feedDemandById = useMemo(() => {
    const map = new Map<string, SourceFeedDemand>()
    for (const d of feedDemands) {
      map.set(d.source_id, d)
    }
    return map
  }, [feedDemands])

  const generalInstances = useMemo(() => instances.filter(i => i.type !== "pt"), [instances])
  const ptInstances = useMemo(() => instances.filter(i => i.type === "pt"), [instances])

  useEffect(() => {
    onCountsChange?.({ general: generalInstances.length, pt: ptInstances.length })
  }, [generalInstances.length, ptInstances.length, onCountsChange])

  const generalPlugins = useMemo(() => {
    const order = ["dian115", "anime", "tg", "pansou"]
    return plugins
      .filter(p => p.id !== "pt")
      .sort((a, b) => {
        const ia = order.indexOf(a.id)
        const ib = order.indexOf(b.id)
        return (ia === -1 ? 99 : ia) - (ib === -1 ? 99 : ib)
      })
  }, [plugins])

  const runningEngineCount = useMemo(() => plugins.filter(p => p.running).length, [plugins])

  const pluginById = useMemo(() => {
    const map = new Map<string, PluginDescriptor>()
    for (const p of plugins) {
      map.set(p.id.toLowerCase(), p)
    }
    return map
  }, [plugins])

  const catalogById = useMemo(() => {
    const map = new Map<string, PTSiteCatalogItem>()
    for (const s of ptState.sites) {
      map.set(s.id.toLowerCase(), s)
    }
    return map
  }, [ptState.sites])

  const openCreateModal = (plugin: PluginDescriptor) => {
    setAddPickerOpen(false)
    setEditorDraft(buildCreateDraft(plugin))
  }

  const openEditModal = (inst: PluginInstance) => {
    setEditorDraft(buildEditDraft(inst, plugins))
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
    setEditorDraft(buildPTSitePresetDraft(site, ptPlugin))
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
    setEditorDraft(buildCustomAdapterDraft(adapter, ptPlugin))
  }

  const toggleInstanceEnabled = async (inst: PluginInstance, nextEnabled: boolean) => {
    setTogglingId(inst.id)
    try {
      const cleanExtra: Record<string, unknown> = { ...(inst.extra || {}) }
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
        { method: "PUT", body: JSON.stringify(payload) },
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
        { method: "POST", body: JSON.stringify({ params: { force: true } }) },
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

  const runDiagnose = async (inst: PluginInstance) => {
    setDiagTarget(inst.id)
    try {
      const res = await apiFetch(
        `/api/plugins/${encodeURIComponent(inst.type)}/instances/${encodeURIComponent(inst.id)}/diagnose`,
        { method: "POST" },
      )
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "体检请求失败")
      setDiagResult({ name: inst.name, data })
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "源站体检失败") })
    } finally {
      setDiagTarget("")
    }
  }

  const runCheckin = async (inst: PluginInstance) => {
    setCheckinTarget(inst.id)
    try {
      const res = await apiFetch(
        `/api/plugins/${encodeURIComponent(inst.type)}/instances/${encodeURIComponent(inst.id)}/actions/checkin`,
        { method: "POST", body: JSON.stringify({}) },
      )
      const json = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(json.error || `签到失败 (HTTP ${res.status})`)
      }
      toast({ variant: "success", text: json.message || "签到成功" })
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "签到失败") })
    } finally {
      setCheckinTarget("")
    }
  }

  const pluginSupportsHistory = useCallback(
    (pluginType: string) => {
      const plug = plugins.find(p => p.id === pluginType)
      return Boolean(plug?.manifest.actions?.some(a => a.id === "history_status"))
    },
    [plugins],
  )

  const pluginSupportsCheckin = useCallback(
    (pluginType: string) => {
      const plug = plugins.find(p => p.id === pluginType)
      return Boolean(plug?.manifest.actions?.some(a => a.id === "checkin"))
    },
    [plugins],
  )

  const pluginSupportsExplorer = useCallback(
    (pluginType: string) => {
      const plug = plugins.find(p => p.id === pluginType)
      return Boolean(
        plug?.manifest.actions?.some(a => a.id === "list_big_packages" || a.id === "list_collections"),
      )
    },
    [plugins],
  )

  const handleAfterMutation = useCallback(async () => {
    await loadSources()
    setPtCatalogRefreshKey(k => k + 1)
    onChanged?.()
  }, [loadSources, onChanged])

  return (
    <div className="space-y-4">
      {/* Unified Top Bar: Tab Switcher on Left, Engine Status Pill + Single Primary CTA on Right */}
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
              {loading ? "检测引擎..." : `${runningEngineCount}/${plugins.length} 引擎`}
            </span>
          </button>

          {view === "pt" ? (
            <Button
              type="button"
              size="sm"
              className="h-8 text-xs"
              onClick={() => setPtCatalogOpen(true)}
            >
              <Plus className="mr-1 h-3.5 w-3.5" />
              接入 PT 站点
            </Button>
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
        <GeneralSourcesCard
          instances={generalInstances}
          plugins={generalPlugins}
          pluginById={pluginById}
          feedDemandById={feedDemandById}
          loading={loading}
          togglingId={togglingId}
          diagTarget={diagTarget}
          checkinTarget={checkinTarget}
          pluginSupportsHistory={pluginSupportsHistory}
          pluginSupportsCheckin={pluginSupportsCheckin}
          pluginSupportsExplorer={pluginSupportsExplorer}
          onRefresh={() => void loadSources()}
          onCreate={openCreateModal}
          onEdit={openEditModal}
          onToggleEnabled={(inst, checked) => void toggleInstanceEnabled(inst, checked)}
          onDiagnose={inst => void runDiagnose(inst)}
          onCheckin={inst => void runCheckin(inst)}
          onOpenHistory={history.openDialog}
          onOpenExplorer={setExplorerInstance}
          onOpenSandbox={setSandboxTarget}
        />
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

          <PTSourcesCard
            instances={ptInstances}
            totalCatalogCount={ptState.sites.length}
            catalogById={catalogById}
            pluginById={pluginById}
            feedDemandById={feedDemandById}
            loading={loading}
            togglingId={togglingId}
            diagTarget={diagTarget}
            copiedRSSKey={copiedRSSKey}
            discoveringInstanceId={discoveringInstanceId}
            onRefresh={() => {
              void loadSources()
              void ptState.loadCatalog()
            }}
            onOpenCatalog={() => setPtCatalogOpen(true)}
            onOpenPolicyDrawer={() => setPtPolicyDrawerOpen(true)}
            onCopyRSSLink={(key, url) => void copyRSSLink(key, url)}
            onDiscoverRSS={inst => void discoverInstanceRSS(inst)}
            onDiagnose={inst => void runDiagnose(inst)}
            onEdit={openEditModal}
            onToggleEnabled={(inst, checked) => void toggleInstanceEnabled(inst, checked)}
            onOpenSandbox={setSandboxTarget}
          />
        </div>
      )}

      {/* Add General Source Picker Modal */}
      <Dialog open={addPickerOpen} onOpenChange={setAddPickerOpen}>
        <DialogContent className="max-w-xl">
          <DialogHeader>
            <DialogTitle>添加资源源</DialogTitle>
            <DialogDescription>选择源类型进入配置，PT 站点请前往「PT 站点」标签页从内置库接入</DialogDescription>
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

      {/* Engine Status & Diagnose Modals */}
      <EngineStatusDialog
        open={engineModalOpen}
        onOpenChange={setEngineModalOpen}
        plugins={plugins}
        loading={loading}
        onRefresh={() => void loadSources()}
        getTypeMeta={sourceTypeMeta}
      />

      <DiagnoseResultDialog result={diagResult} onClose={() => setDiagResult(null)} />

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

      {/* Phase 6: Plugin Sandbox UI Dialog */}
      <Dialog open={Boolean(sandboxTarget)} onOpenChange={open => { if (!open) setSandboxTarget(null) }}>
        <DialogContent className="max-w-4xl p-0 border-0 bg-transparent shadow-none">
          {sandboxTarget && (
            <PluginSandboxFrame
              pluginId={sandboxTarget.pluginId}
              instanceId={sandboxTarget.instanceId}
              manifest={sandboxTarget.manifest}
              title={sandboxTarget.title}
              onClose={() => setSandboxTarget(null)}
              onConfigSaved={() => {
                void loadSources()
                onChanged?.()
              }}
            />
          )}
        </DialogContent>
      </Dialog>

      {/* Create / Edit Source Instance Drawer */}
      <SourceInstanceEditorDrawer
        draft={editorDraft}
        copiedRSSKey={copiedRSSKey}
        onCopyRSSLink={(key, url) => void copyRSSLink(key, url)}
        onClose={() => setEditorDraft(null)}
        onSaved={handleAfterMutation}
        onDeleted={handleAfterMutation}
        onCatalogRefresh={() => {
          void loadSources()
          setPtCatalogRefreshKey(k => k + 1)
        }}
      />

      {/* Dian115 Big Packages / Collections / Quota Explorer */}
      <Dian115ExplorerDialog
        instance={explorerInstance}
        onClose={() => setExplorerInstance(null)}
        onSubscriptionsChanged={onChanged}
      />

      {/* Local History Index & Backfill Manager Dialog */}
      <TGHistoryIndexDialog
        target={history.target}
        loading={history.loading}
        busy={history.busy}
        syncing={history.syncing}
        data={history.data}
        backfillPages={history.backfillPages}
        backfillReset={history.backfillReset}
        onChangePages={history.setBackfillPages}
        onChangeReset={history.setBackfillReset}
        onStartBackfill={() => void history.startBackfill()}
        onStopBackfill={() => void history.stopBackfill()}
        onSyncLatest={() => void history.syncLatest()}
        onRefresh={history.refresh}
        onClear={() => void history.clearIndex()}
        onClose={history.closeDialog}
      />
    </div>
  )
}
