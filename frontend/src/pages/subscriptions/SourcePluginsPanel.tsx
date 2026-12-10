import { useCallback, useEffect, useState } from "react"
import { Activity, Plus, RefreshCw, Trash2, Wrench } from "lucide-react"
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
import type { PluginDescriptor, PluginInstance, SourceDiagnoseResponse } from "./types"

type Props = {
  onChanged?: () => void
}

const TOP_LEVEL_FIELDS = new Set(["base_url", "token", "username", "password", "root_path", "stream_mode", "insecure_tls"])

export default function SourcePluginsPanel({ onChanged }: Props) {
  const { toast } = useToast()
  const [plugins, setPlugins] = useState<PluginDescriptor[]>([])
  const [instances, setInstances] = useState<PluginInstance[]>([])
  const [loading, setLoading] = useState(true)

  const [editOpen, setEditOpen] = useState(false)
  const [selectedPlugin, setSelectedPlugin] = useState<PluginDescriptor | null>(null)
  const [editingId, setEditingId] = useState("")
  const [name, setName] = useState("")
  const [enabled, setEnabled] = useState(true)
  const [minInterval, setMinInterval] = useState("1.5")
  const [jitterRatio, setJitterRatio] = useState("0.2")
  const [fieldValues, setFieldValues] = useState<Record<string, string | number | boolean>>({})
  const [saving, setSaving] = useState(false)

  const [diagTarget, setDiagTarget] = useState<string>("")
  const [diagResult, setDiagResult] = useState<{ name: string; data: SourceDiagnoseResponse } | null>(null)

  const loadSources = useCallback(async () => {
    setLoading(true)
    try {
      const res = await apiFetch("/api/plugins?category=source")
      const data = await res.json().catch(() => ({}))
      if (!res.ok) {
        throw new Error(data.error || `加载网盘资源源插件失败 (HTTP ${res.status})`)
      }
      setPlugins(data.plugins || [])
      setInstances(data.instances || [])
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "加载网盘资源源插件失败") })
    } finally {
      setLoading(false)
    }
  }, [toast])

  useEffect(() => {
    void loadSources()
  }, [loadSources])

  const openCreateModal = (plugin: PluginDescriptor) => {
    setSelectedPlugin(plugin)
    setEditingId("")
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
    setName(inst.name)
    setEnabled(inst.enabled)
    setMinInterval(String(inst.host_policy?.min_interval_sec ?? plug?.manifest.default_policy?.min_interval_sec ?? 1.5))
    setJitterRatio(String(inst.host_policy?.jitter_ratio ?? plug?.manifest.default_policy?.jitter_ratio ?? 0.2))
    const vals: Record<string, string | number | boolean> = {}
    for (const f of plug?.manifest.config_schema?.fields || []) {
      if (f.key === "base_url") vals[f.key] = inst.base_url || ""
      else if (f.key === "token" || f.key === "password") vals[f.key] = ""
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
      if (!res.ok) {
        const err = await res.json().catch(() => ({}))
        throw new Error(err.error || "保存资源源失败")
      }
      toast({ variant: "success", text: "资源源实例已保存" })
      setEditOpen(false)
      await loadSources()
      onChanged?.()
    } catch (err) {
      toast({ variant: "error", text: getErrorMessage(err, "保存失败") })
    } finally {
      setSaving(false)
    }
  }

  const deleteInstance = async (inst: PluginInstance) => {
    try {
      const res = await apiFetch(`/api/plugins/${encodeURIComponent(inst.type)}/instances/${encodeURIComponent(inst.id)}`, {
        method: "DELETE",
      })
      if (!res.ok) throw new Error("删除失败")
      toast({ variant: "success", text: `已删除源实例 ${inst.name}` })
      await loadSources()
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

  return (
    <div className="space-y-4">
      <Card>
        <CardHeader className="pb-3">
          <div className="flex items-center justify-between gap-2">
            <div>
              <CardTitle className="text-sm font-semibold">可用外置网盘资源源插件</CardTitle>
              <CardDescription className="text-xs">
                独立 Go UDS 进程隔离 · 宿主级漏桶抖动限流（零突发防风控）· 零硬编码第三方脆弱中心站
              </CardDescription>
            </div>
            <Button variant="ghost" size="sm" onClick={() => void loadSources()} disabled={loading}>
              <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
            </Button>
          </div>
        </CardHeader>
        <CardContent>
          {plugins.length === 0 ? (
            <p className="text-xs text-muted-foreground">
              未发现外置源插件二进制（请运行 <code className="rounded bg-muted px-1">make build-sources</code> 或将 <code className="rounded bg-muted px-1">hexgate-source-*</code> 放入 <code className="rounded bg-muted px-1">plugins/sources/</code>）。
            </p>
          ) : (
            <div className="grid gap-3 md:grid-cols-3">
              {plugins.map(p => (
                <div key={p.id} className="flex flex-col justify-between rounded-lg border border-border bg-card/60 p-3 text-xs">
                  <div>
                    <div className="flex items-center justify-between gap-2">
                      <span className="font-semibold text-foreground">{p.manifest.display_name || p.id}</span>
                      <Badge variant={p.running ? "success" : "warning"}>{p.running ? "运行中" : "待启动"}</Badge>
                    </div>
                    <p className="mt-1 text-[11px] text-muted-foreground">
                      ID: {p.id} · v{p.manifest.version || "0.1.0"}
                    </p>
                    {p.error && <p className="mt-1 text-[11px] text-rose-500">{p.error}</p>}
                  </div>
                  <Button size="sm" className="mt-3 h-7 text-xs" onClick={() => openCreateModal(p)}>
                    <Plus className="mr-1 h-3 w-3" />
                    新增实例
                  </Button>
                </div>
              ))}
            </div>
          )}
        </CardContent>
      </Card>

      <Card>
        <CardHeader className="pb-3">
          <CardTitle className="text-sm font-semibold">已配置资源源实例 ({instances.length})</CardTitle>
          <CardDescription className="text-xs">
            启用的实例会自动参与被动 Feed 定时拉取、主动搜源以及 L1 分享失效自动换链
          </CardDescription>
        </CardHeader>
        <CardContent>
          {instances.length === 0 ? (
            <EmptyState
              icon={<Wrench className="h-5 w-5" />}
              title="尚未配置资源源实例"
              description="点击上方 PanSou / TG 公开频道 / 通用 HTTP 模板的「新增实例」即可接入网盘分享资源。"
            />
          ) : (
            <div className="space-y-2.5">
              {instances.map(inst => (
                <div key={inst.id} className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-border bg-card/50 p-3 text-xs">
                  <div className="min-w-0">
                    <div className="flex items-center gap-2">
                      <span className="font-semibold text-foreground">{inst.name}</span>
                      <Badge variant="outline">{inst.type}</Badge>
                      <Badge variant={inst.enabled ? "success" : "default"}>{inst.enabled ? "已启用" : "已停用"}</Badge>
                    </div>
                    <p className="mt-1 truncate text-[11px] text-muted-foreground">
                      ID: {inst.id} {inst.base_url ? `· ${inst.base_url}` : ""} · 最小间隔 {inst.host_policy?.min_interval_sec ?? 1.5}s（抖动 {Math.round((inst.host_policy?.jitter_ratio ?? 0.2) * 100)}%）
                    </p>
                  </div>
                  <div className="flex items-center gap-1.5">
                    <Button
                      size="sm"
                      variant="outline"
                      className="h-7 px-2.5 text-xs"
                      disabled={diagTarget === inst.id}
                      onClick={() => void runDiagnose(inst)}
                    >
                      <Activity className="mr-1 h-3 w-3" />
                      {diagTarget === inst.id ? "体检中..." : "一键体检"}
                    </Button>
                    <Button size="sm" variant="outline" className="h-7 px-2.5 text-xs" onClick={() => openEditModal(inst)}>
                      编辑
                    </Button>
                    <Button size="sm" variant="ghost" className="h-7 px-2 text-rose-500" onClick={() => void deleteInstance(inst)}>
                      <Trash2 className="h-3.5 w-3.5" />
                    </Button>
                  </div>
                </div>
              ))}
            </div>
          )}
        </CardContent>
      </Card>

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

            {(selectedPlugin?.manifest.config_schema?.fields || []).map(f => (
              <div key={f.key} className="space-y-1">
                <Label className="text-xs">
                  {f.label}
                  {f.required ? <span className="ml-1 text-rose-500">*</span> : null}
                </Label>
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
                ) : (
                  <Input
                    type={f.type === "password" ? "password" : f.type === "number" ? "number" : "text"}
                    placeholder={f.placeholder}
                    value={String(fieldValues[f.key] ?? "")}
                    onChange={e => setFieldValues(prev => ({ ...prev, [f.key]: e.target.value }))}
                  />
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
    </div>
  )
}
