import { useMemo, useState } from "react"
import { Activity, AppWindow, CalendarCheck, Database, Layers, RefreshCw, Search } from "lucide-react"
import { cn } from "@/lib/utils"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Badge } from "@/components/ui/badge"
import { Switch } from "@/components/ui/switch"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import {
  animeSiteLabel,
  getExtraBool,
  getExtraString,
  sourceTypeMeta,
  type SourceSandboxTarget,
} from "./sourcePluginUtils"
import type { PluginDescriptor, PluginInstance, SourceFeedDemand } from "./types"

type Props = {
  instances: PluginInstance[]
  plugins: PluginDescriptor[]
  pluginById: Map<string, PluginDescriptor>
  feedDemandById: Map<string, SourceFeedDemand>
  loading: boolean
  togglingId: string
  diagTarget: string
  checkinTarget: string
  pluginSupportsHistory: (pluginType: string) => boolean
  pluginSupportsCheckin: (pluginType: string) => boolean
  pluginSupportsExplorer: (pluginType: string) => boolean
  onRefresh: () => void
  onCreate: (plugin: PluginDescriptor) => void
  onEdit: (inst: PluginInstance) => void
  onToggleEnabled: (inst: PluginInstance, enabled: boolean) => void
  onDiagnose: (inst: PluginInstance) => void
  onCheckin: (inst: PluginInstance) => void
  onOpenHistory: (inst: PluginInstance) => void
  onOpenExplorer: (inst: PluginInstance) => void
  onOpenSandbox: (target: SourceSandboxTarget) => void
}

export default function GeneralSourcesCard({
  instances,
  plugins,
  pluginById,
  feedDemandById,
  loading,
  togglingId,
  diagTarget,
  checkinTarget,
  pluginSupportsHistory,
  pluginSupportsCheckin,
  pluginSupportsExplorer,
  onRefresh,
  onCreate,
  onEdit,
  onToggleEnabled,
  onDiagnose,
  onCheckin,
  onOpenHistory,
  onOpenExplorer,
  onOpenSandbox,
}: Props) {
  const [filter, setFilter] = useState<"all" | "cloud" | "anime">("all")
  const [search, setSearch] = useState("")

  const filteredInstances = useMemo(() => {
    const q = search.trim().toLowerCase()
    return instances.filter(inst => {
      if (filter === "anime" && inst.type !== "anime") return false
      if (filter === "cloud" && inst.type === "anime") return false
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
  }, [instances, filter, search])

  return (
    <Card className="overflow-hidden">
      <CardHeader className="border-b border-border py-4">
        <div className="flex flex-wrap items-center justify-between gap-2.5">
          <div>
            <CardTitle className="text-sm font-semibold">已接入资源源</CardTitle>
            <CardDescription className="text-xs">
              启用的实例自动参与轮询、主动搜源与分享失效换链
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
                placeholder="搜索名称或站点..."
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
          <div className="p-5">
            <p className="mb-3 text-center text-xs text-muted-foreground">
              尚未配置网盘或动漫公开 BT 资源源，选择一个常用源快速开始：
            </p>
            {plugins.length === 0 ? (
              <p className="py-4 text-center text-xs text-muted-foreground">
                未发现外置源插件二进制，请先运行 <code className="rounded bg-muted px-1">make build-sources</code>。
              </p>
            ) : (
              <div className="grid gap-3 md:grid-cols-3">
                {plugins.map(plug => {
                  const meta = sourceTypeMeta(plug.id)
                  return (
                    <button
                      key={plug.id}
                      type="button"
                      onClick={() => onCreate(plug)}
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
        ) : filteredInstances.length === 0 ? (
          <p className="py-10 text-center text-xs text-muted-foreground">没有符合筛选条件的资源源</p>
        ) : (
          <div className="divide-y divide-border">
            {filteredInstances.map(inst => {
              const meta = sourceTypeMeta(inst.type)
              const isAnime = inst.type === "anime"
              const isDian115 = inst.type === "dian115"
              const dian115AutoSignin = isDian115 && getExtraBool(inst, "auto_signin")
              const dian115SigninMode = isDian115 && getExtraString(inst, "signin_mode").toLowerCase() === "lucky" ? "幸运" : "普通"
              const animeSite = isAnime ? getExtraString(inst, "site") || "mikan" : ""
              const subgroups = isAnime ? getExtraString(inst, "subgroups") : ""
              const demand = feedDemandById.get(inst.id)
              const subtitleParts = [
                inst.base_url || (isAnime ? animeSiteLabel(animeSite) : ""),
                subgroups ? `字幕组：${subgroups}` : "",
                dian115AutoSignin ? `每日 08:05 自动签到（${dian115SigninMode}）` : "",
                inst.enabled && demand
                  ? demand.should_poll
                    ? "巡检中"
                    : "自动休眠"
                  : "",
              ].filter(Boolean)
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
                    <div className={`flex h-9 w-9 shrink-0 items-center justify-center rounded-xl text-xs font-bold ${meta.iconClass}`}>
                      {meta.short}
                    </div>
                    <div className="min-w-0 flex-1">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <span className="truncate text-[13px] font-semibold text-foreground">{inst.name}</span>
                        <Badge variant={isAnime ? "blue" : "outline"} className="px-1.5 py-0 text-[10px]">
                          {isAnime ? animeSiteLabel(animeSite) : meta.label}
                        </Badge>
                        {dian115AutoSignin && (
                          <Badge variant="success" className="px-1.5 py-0 text-[10px]">
                            自动签到
                          </Badge>
                        )}
                      </div>
                      <p
                        className="mt-0.5 truncate text-[11px] text-muted-foreground"
                        title={demand?.reason_text || subtitleParts.join(" · ")}
                      >
                        {subtitleParts.join(" · ")}
                      </p>
                    </div>
                  </div>

                  <div className="flex w-full flex-wrap items-center justify-end gap-1.5 sm:w-auto">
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
                    {pluginSupportsExplorer(inst.type) && (
                      <Button
                        size="sm"
                        variant="ghost"
                        className="h-7 px-2 text-xs"
                        onClick={() => onOpenExplorer(inst)}
                      >
                        <Layers className="mr-1 h-3.5 w-3.5" />
                        专区
                      </Button>
                    )}
                    {pluginSupportsHistory(inst.type) && (
                      <Button
                        size="sm"
                        variant="ghost"
                        className="h-7 px-2 text-xs"
                        onClick={() => onOpenHistory(inst)}
                      >
                        <Database className="mr-1 h-3.5 w-3.5" />
                        索引
                      </Button>
                    )}
                    {pluginSupportsCheckin(inst.type) && (
                      <Button
                        size="sm"
                        variant="ghost"
                        className="h-7 px-2 text-xs"
                        disabled={checkinTarget === inst.id}
                        onClick={() => onCheckin(inst)}
                      >
                        <CalendarCheck className="mr-1 h-3.5 w-3.5" />
                        {checkinTarget === inst.id ? "签到中..." : "签到"}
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
