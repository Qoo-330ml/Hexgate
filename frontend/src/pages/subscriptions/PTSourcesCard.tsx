import { useMemo, useState } from "react"
import { Activity, AppWindow, Check, Copy, Globe, Plus, RefreshCw, Search } from "lucide-react"
import { cn } from "@/lib/utils"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Badge } from "@/components/ui/badge"
import { Switch } from "@/components/ui/switch"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { getExtraString, maskRSSURL, type SourceSandboxTarget } from "./sourcePluginUtils"
import type { PluginDescriptor, PluginInstance, PTSiteCatalogItem, SourceFeedDemand } from "./types"

type Props = {
  instances: PluginInstance[]
  totalCatalogCount: number
  catalogById: Map<string, PTSiteCatalogItem>
  pluginById: Map<string, PluginDescriptor>
  feedDemandById: Map<string, SourceFeedDemand>
  loading: boolean
  togglingId: string
  diagTarget: string
  copiedRSSKey: string
  discoveringInstanceId: string
  onRefresh: () => void
  onOpenCatalog: () => void
  onOpenPolicyDrawer: () => void
  onCopyRSSLink: (key: string, url: string) => void
  onDiscoverRSS: (inst: PluginInstance) => void
  onDiagnose: (inst: PluginInstance) => void
  onEdit: (inst: PluginInstance) => void
  onToggleEnabled: (inst: PluginInstance, enabled: boolean) => void
  onOpenSandbox: (target: SourceSandboxTarget) => void
}

export default function PTSourcesCard({
  instances,
  totalCatalogCount,
  catalogById,
  pluginById,
  feedDemandById,
  loading,
  togglingId,
  diagTarget,
  copiedRSSKey,
  discoveringInstanceId,
  onRefresh,
  onOpenCatalog,
  onOpenPolicyDrawer,
  onCopyRSSLink,
  onDiscoverRSS,
  onDiagnose,
  onEdit,
  onToggleEnabled,
  onOpenSandbox,
}: Props) {
  const [filter, setFilter] = useState<"all" | "rss_ready" | "rss_pending">("all")
  const [search, setSearch] = useState("")

  const filteredInstances = useMemo(() => {
    const q = search.trim().toLowerCase()
    return instances.filter(inst => {
      const siteId = getExtraString(inst, "site_id").toLowerCase()
      const cat = catalogById.get(siteId)
      const ptDriver = getExtraString(inst, "driver") || (siteId === "mteam" ? "mteam_api" : "nexusphp")
      const isApi = ptDriver === "mteam_api" || cat?.auth_type === "apikey"
      const customRSS = getExtraString(inst, "rss_url")
      const autoRSS = getExtraString(inst, "auto_rss_url")
      const hasPasskey = Boolean(getExtraString(inst, "passkey"))
      const rssReady = isApi || Boolean(customRSS || autoRSS || hasPasskey)

      if (filter === "rss_ready" && !rssReady) return false
      if (filter === "rss_pending" && rssReady) return false
      if (!q) return true
      const hay = [inst.name, inst.id, siteId, inst.base_url || "", cat?.base_url || "", cat?.name || ""]
        .join(" ")
        .toLowerCase()
      return hay.includes(q)
    })
  }, [instances, filter, search, catalogById])

  return (
    <Card className="overflow-hidden">
      <CardHeader className="border-b border-border py-4">
        <div className="flex flex-wrap items-center justify-between gap-2.5">
          <div className="flex items-center gap-2">
            <CardTitle className="text-sm font-semibold">我的 PT 站点</CardTitle>
            <Badge variant="blue" className="text-[10px]">
              {instances.length}/{totalCatalogCount || instances.length} 已接入
            </Badge>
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
                  onClick={() => setFilter(opt.id)}
                  className={`h-7 rounded-lg border px-2.5 text-xs font-medium transition-colors cursor-pointer ${
                    filter === opt.id
                      ? "border-transparent bg-primary/12 text-primary"
                      : "border-border bg-transparent text-muted-foreground hover:text-foreground"
                  }`}
                >
                  {opt.label}
                </button>
              ))}
            </div>
            <div className="relative w-full sm:w-auto">
              <Search className="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 h-3.5 w-3.5 text-muted-foreground" />
              <Input
                className="h-8 sm:h-7 w-full sm:w-40 pl-7.5 text-xs"
                placeholder="筛选站点..."
                value={search}
                onChange={e => setSearch(e.target.value)}
              />
            </div>
            <Button
              type="button"
              variant="ghost"
              size="icon-sm"
              className="h-7 w-7"
              disabled={loading}
              onClick={onRefresh}
              title="刷新"
            >
              <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
            </Button>
          </div>
        </div>
      </CardHeader>

      <CardContent className="p-0">
        {instances.length === 0 ? (
          <div className="flex flex-col items-center justify-center px-6 py-12 text-center">
            <div className="flex h-10 w-10 items-center justify-center rounded-xl bg-indigo-500/12 text-indigo-600 dark:text-indigo-400">
              <Globe className="h-5 w-5" />
            </div>
            <p className="mt-3 text-sm font-medium text-foreground">尚未接入任何 PT 站点</p>
            <p className="mt-1 max-w-md text-xs text-muted-foreground">
              内置 {totalCatalogCount || 28} 个主流中文 PT 站点预设，可从内置库快速接入或通过 CookieCloud 批量同步。
            </p>
            <div className="mt-4 flex flex-wrap items-center gap-2">
              <Button size="sm" onClick={onOpenCatalog}>
                <Plus className="mr-1 h-3.5 w-3.5" />
                从内置站点库接入
              </Button>
              <Button size="sm" variant="outline" onClick={onOpenPolicyDrawer}>
                配置 CookieCloud 同步
              </Button>
            </div>
          </div>
        ) : filteredInstances.length === 0 ? (
          <p className="py-10 text-center text-xs text-muted-foreground">没有符合筛选条件的 PT 站点</p>
        ) : (
          <div className="divide-y divide-border">
            {filteredInstances.map(inst => {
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
              const demand = feedDemandById.get(inst.id)
              const desc = pluginById.get(inst.type.toLowerCase())

              return (
                <div
                  key={inst.id}
                  className={cn(
                    "flex flex-wrap items-center justify-between gap-3 px-4 py-3 text-xs transition-colors hover:bg-muted/25",
                    !inst.enabled && "opacity-65",
                  )}
                >
                  <div className="flex min-w-0 flex-1 items-center gap-3">
                    <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-xl bg-indigo-500/12 text-xs font-bold text-indigo-600 dark:text-indigo-400">
                      {abbr}
                    </div>
                    <div className="min-w-0 flex-1">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <span className="truncate text-[13px] font-semibold text-foreground">{inst.name}</span>
                        <Badge variant={isApiKey ? "warning" : "outline"} className="px-1.5 py-0 text-[10px]">
                          {isApiKey ? "API" : "Cookie"}
                        </Badge>
                        {cat?.hr_seed_hours ? (
                          <Badge variant="outline" className="px-1.5 py-0 text-[10px]">
                            H&amp;R {cat.hr_seed_hours}h
                          </Badge>
                        ) : null}
                      </div>
                      <p
                        className="mt-0.5 truncate text-[11px] text-muted-foreground"
                        title={demand ? `${displayURL} · ${demand.reason_text}` : displayURL}
                      >
                        {displayURL}
                        {inst.enabled && demand
                          ? ` · ${demand.should_poll ? "巡检中" : "休眠中"}`
                          : ""}
                      </p>
                    </div>
                  </div>

                  <div className="flex w-full flex-wrap items-center justify-end gap-1.5 sm:w-auto">
                    {isApiKey ? (
                      <span className="inline-flex h-7 items-center gap-1.5 rounded-lg border border-border bg-muted/30 px-2 text-[11px] text-muted-foreground">
                        <span className="h-1.5 w-1.5 rounded-full bg-emerald-500" />
                        API
                      </span>
                    ) : effectiveRSS ? (
                      <button
                        type="button"
                        onClick={() => onCopyRSSLink(inst.id, effectiveRSS)}
                        title={`点击复制：${maskRSSURL(effectiveRSS)}`}
                        className="inline-flex h-7 items-center gap-1.5 rounded-lg border border-border bg-muted/30 px-2 text-[11px] text-foreground transition-colors hover:border-primary/40 hover:bg-muted/60 cursor-pointer"
                      >
                        <span className="h-1.5 w-1.5 rounded-full bg-emerald-500" />
                        <span>RSS</span>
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
                        onClick={() => onDiscoverRSS(inst)}
                        className="inline-flex h-7 items-center gap-1.5 rounded-lg border border-amber-500/40 bg-amber-500/10 px-2 text-[11px] text-amber-700 dark:text-amber-300 transition-colors hover:bg-amber-500/15 cursor-pointer"
                      >
                        <span className="h-1.5 w-1.5 rounded-full bg-amber-500" />
                        <span>{discoveringInstanceId === inst.id ? "提取中..." : "提取 RSS"}</span>
                      </button>
                    ) : null}

                    {desc?.manifest.ui_entry?.entry_path && (
                      <Button
                        size="sm"
                        variant="ghost"
                        className="h-7 px-2 text-xs"
                        onClick={() =>
                          onOpenSandbox({
                            pluginId: desc.id,
                            instanceId: inst.id,
                            manifest: desc.manifest,
                            title: `${inst.name} · ${desc.manifest.ui_entry?.title || "插件界面"}`,
                          })
                        }
                      >
                        <AppWindow className="mr-1 h-3.5 w-3.5" />
                        {desc.manifest.ui_entry?.title || "插件界面"}
                      </Button>
                    )}

                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-7 px-2 text-xs"
                      disabled={diagTarget === inst.id}
                      onClick={() => onDiagnose(inst)}
                    >
                      <Activity className="mr-1 h-3.5 w-3.5" />
                      {diagTarget === inst.id ? "体检中..." : "体检"}
                    </Button>
                    <Button
                      size="sm"
                      variant="outline"
                      className="h-7 px-2.5 text-xs"
                      onClick={() => onEdit(inst)}
                    >
                      编辑
                    </Button>
                    <Switch
                      checked={inst.enabled}
                      disabled={togglingId === inst.id}
                      onCheckedChange={checked => onToggleEnabled(inst, checked)}
                      aria-label={`切换 ${inst.name} 启用状态`}
                    />
                  </div>
                </div>
              )
            })}
          </div>
        )}
      </CardContent>
    </Card>
  )
}
