import { useEffect, useMemo, useState } from "react"
import { AppWindow, Cloud, CheckCircle2, KeyRound, Loader2, Play, Plus, PlugZap, SlidersHorizontal, Trash2, Users, X } from "lucide-react"
import PluginActionModal from "@/components/PluginActionModal"
import PluginAuthModal from "@/components/PluginAuthModal"
import PluginSandboxFrame from "@/components/PluginSandboxFrame"
import PluginSchemaForm from "@/components/PluginSchemaForm"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Dialog, DialogContent } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Switch } from "@/components/ui/switch"
import {
  defaultPluginHostPolicy,
  getErrorMessage,
  normalizePluginType,
  type PluginActionSpec,
  type PluginAuthFlowSpec,
  type PluginDescriptor,
  type PluginHostPolicy,
  type PluginInstance,
  type PluginManifest,
  type PluginSchemaField,
} from "@/lib/config"
import { apiFetch } from "@/lib/utils"
import type { EmbyUserAccount } from "./types"

interface StoragePoolSectionProps {
  instances: PluginInstance[]
  embyUsers: EmbyUserAccount[]
  onChange: (next: PluginInstance[]) => void
  onNotify: (type: "success" | "error", text: string) => void
}

const STANDARD_INSTANCE_KEYS = new Set([
  "base_url",
  "root_path",
  "username",
  "password",
  "token",
  "stream_mode",
  "insecure_tls",
])

const STREAM_MODE_LABELS: Record<string, string> = {
  auto: "自动判断（推荐）",
  redirect: "302 重定向直连",
  proxy: "Hexgate 服务端代理",
}

function getSchemaFieldValue(inst: PluginInstance, field: PluginSchemaField): unknown {
  if (STANDARD_INSTANCE_KEYS.has(field.key)) {
    const val = inst[field.key as keyof PluginInstance]
    if (val !== undefined && val !== "") return val
    return field.default ?? (field.type === "boolean" ? false : "")
  }
  const extraVal = inst.extra?.[field.key]
  if (extraVal !== undefined) return extraVal
  return field.default ?? (field.type === "boolean" ? false : "")
}

export default function StoragePoolSection({ instances, embyUsers, onChange, onNotify }: StoragePoolSectionProps) {
  const [descriptors, setDescriptors] = useState<PluginDescriptor[]>([])
  const [loadingPlugins, setLoadingPlugins] = useState(true)
  const [testingIndex, setTestingIndex] = useState<number | null>(null)
  const [runningActionKey, setRunningActionKey] = useState<string | null>(null)
  const [testResults, setTestResults] = useState<Record<number, { ok: boolean; message: string }>>({})
  const [expandedPolicy, setExpandedPolicy] = useState<Record<number, boolean>>({})
  const [pendingAction, setPendingAction] = useState<{ inst: PluginInstance; action: PluginActionSpec } | null>(null)
  const [pendingAuth, setPendingAuth] = useState<{ index: number; pluginId: string; flow: PluginAuthFlowSpec } | null>(null)
  const [sandboxTarget, setSandboxTarget] = useState<{ pluginId: string; instanceId: string; manifest: PluginManifest; title: string } | null>(null)

  useEffect(() => {
    let active = true
    ;(async () => {
      try {
        const res = await apiFetch("/api/plugins?category=storage")
        const data = await res.json().catch(() => ({}))
        if (!res.ok) {
          throw new Error(data.error || `加载存储插件列表失败 (HTTP ${res.status})`)
        }
        if (active && Array.isArray(data.plugins)) {
          setDescriptors(data.plugins)
        }
      } catch (err: unknown) {
        if (active) {
          onNotify("error", getErrorMessage(err, "加载存储插件列表失败"))
        }
      } finally {
        if (active) setLoadingPlugins(false)
      }
    })()
    return () => {
      active = false
    }
  }, [onNotify])

  const manifestMap = useMemo(() => {
    const map: Record<string, PluginManifest> = {}
    for (const d of descriptors) {
      if (d?.id && d.manifest) {
        map[normalizePluginType(d.id)] = d.manifest
      }
    }
    return map
  }, [descriptors])

  const descriptorMap = useMemo(() => {
    const map: Record<string, PluginDescriptor> = {}
    for (const d of descriptors) {
      if (d?.id) map[normalizePluginType(d.id)] = d
    }
    return map
  }, [descriptors])

  const availablePlugins = useMemo(() => {
    const ordered: PluginManifest[] = []
    const seen = new Set<string>()
    for (const d of descriptors) {
      const id = normalizePluginType(d.id)
      if (!id || id === "115" || seen.has(id) || !d.manifest) continue
      seen.add(id)
      ordered.push(d.manifest)
    }
    return ordered
  }, [descriptors])

  const addInstance = (pluginID: string) => {
    const normType = normalizePluginType(pluginID) || "webdav"
    const manifest = manifestMap[normType]
    const sameTypeCount = instances.filter(item => normalizePluginType(item.type) === normType).length + 1
    const baseName = `${normType}-${sameTypeCount}`

    const extra: Record<string, unknown> = {}
    const next: PluginInstance = {
      id: `${normType}-${baseName}`,
      name: baseName,
      category: "storage",
      type: normType,
      enabled: true,
      base_url: "",
      root_path: "/",
      username: "",
      password: "",
      token: "",
      stream_mode: "auto",
      insecure_tls: false,
      extra,
      host_policy: {
        ...defaultPluginHostPolicy,
        qps: manifest?.default_policy?.api_qps ?? 0,
        download_qps: manifest?.default_policy?.download_qps ?? 0,
        max_concurrent: manifest?.default_policy?.max_concurrent ?? 0,
      },
    }

    for (const field of manifest?.config_schema?.fields ?? []) {
      if (field.default === undefined) continue
      if (STANDARD_INSTANCE_KEYS.has(field.key)) {
        ;(next as unknown as Record<string, unknown>)[field.key] = field.default
      } else {
        extra[field.key] = field.default
      }
    }

    onChange([...instances, next])
  }

  const updateInstance = (index: number, updater: (cur: PluginInstance) => PluginInstance) => {
    onChange(instances.map((item, idx) => (idx === index ? updater(item) : item)))
    setTestResults(prev => {
      if (!(index in prev)) return prev
      const copy = { ...prev }
      delete copy[index]
      return copy
    })
  }

  const updateField = (index: number, key: string, value: unknown) => {
    updateInstance(index, cur => {
      if (key === "name" || key === "enabled" || key === "id" || key === "type") {
        return { ...cur, [key]: value }
      }
      if (STANDARD_INSTANCE_KEYS.has(key)) {
        return { ...cur, [key]: value }
      }
      return {
        ...cur,
        extra: { ...(cur.extra ?? {}), [key]: value },
      }
    })
  }

  const updatePolicy = <K extends keyof PluginHostPolicy>(index: number, key: K, value: PluginHostPolicy[K]) => {
    updateInstance(index, cur => ({
      ...cur,
      host_policy: {
        ...defaultPluginHostPolicy,
        ...(cur.host_policy ?? {}),
        [key]: value,
      },
    }))
  }

  const addEmbyBinding = (index: number, userID: string) => {
    const user = embyUsers.find(u => u.emby_user_id === userID)
    if (!user) return
    updateInstance(index, cur => {
      const existing = cur.host_policy?.bound_emby_users ?? []
      if (existing.some(u => u.id === user.emby_user_id)) return cur
      return {
        ...cur,
        host_policy: {
          ...defaultPluginHostPolicy,
          ...(cur.host_policy ?? {}),
          bound_emby_users: [
            ...existing,
            { id: user.emby_user_id, name: user.display_name || user.emby_user_name || user.emby_user_id },
          ],
        },
      }
    })
  }

  const removeEmbyBinding = (index: number, userID: string) => {
    updateInstance(index, cur => ({
      ...cur,
      host_policy: {
        ...defaultPluginHostPolicy,
        ...(cur.host_policy ?? {}),
        bound_emby_users: (cur.host_policy?.bound_emby_users ?? []).filter(u => u.id !== userID),
      },
    }))
  }

  const removeInstance = (index: number) => {
    onChange(instances.filter((_, idx) => idx !== index))
    setTestResults({})
  }

  const testInstance = async (index: number) => {
    const inst = instances[index]
    if (!inst) return
    const pType = normalizePluginType(inst.type) || "webdav"
    if ((pType === "webdav" || pType === "openlist") && !(inst.base_url ?? "").trim()) {
      onNotify("error", "请先填写服务地址 Base URL")
      return
    }
    setTestingIndex(index)
    try {
      const res = await apiFetch(`/api/plugins/${encodeURIComponent(pType)}/instances/test`, {
        method: "POST",
        body: JSON.stringify(inst),
      })
      const data = await res.json()
      if (!res.ok) {
        throw new Error(data.error || "连接测试失败")
      }
      const msg = `连接成功 · 根目录共 ${data.root_entries ?? 0} 项`
      setTestResults(prev => ({ ...prev, [index]: { ok: true, message: msg } }))
      onNotify("success", `${inst.name || pType} ${msg}`)
    } catch (err: unknown) {
      const msg = getErrorMessage(err, "连接测试失败")
      setTestResults(prev => ({ ...prev, [index]: { ok: false, message: msg } }))
      onNotify("error", msg)
    } finally {
      setTestingIndex(null)
    }
  }

  const executeActionRequest = async (inst: PluginInstance, action: PluginActionSpec, params: Record<string, unknown>) => {
    const pType = normalizePluginType(inst.type)
    const key = `${inst.id}:${action.id}`
    setRunningActionKey(key)
    try {
      const res = await apiFetch(`/api/plugins/${encodeURIComponent(pType)}/instances/${encodeURIComponent(inst.id || inst.name)}/actions/${encodeURIComponent(action.id)}`, {
        method: "POST",
        body: JSON.stringify({ params }),
      })
      const data = await res.json()
      if (!res.ok) {
        throw new Error(data.error || `${action.title} 执行失败`)
      }
      onNotify("success", data.message || `${action.title} 执行完成`)
      setPendingAction(null)
    } catch (err: unknown) {
      onNotify("error", getErrorMessage(err, `${action.title} 执行失败`))
    } finally {
      setRunningActionKey(null)
    }
  }

  const runAction = async (inst: PluginInstance, action: PluginActionSpec) => {
    if ((action.input_schema?.fields?.length ?? 0) > 0) {
      setPendingAction({ inst, action })
      return
    }
    await executeActionRequest(inst, action, {})
  }

  const applyAuthResultToInstance = (index: number, result: Record<string, unknown>) => {
    updateInstance(index, cur => {
      const nextExtra = { ...(cur.extra ?? {}) }
      let nextToken = cur.token ?? ""
      if (typeof result.cookie === "string" && result.cookie) {
        nextToken = result.cookie
        nextExtra.cookie = result.cookie
      } else if (typeof result.token === "string" && result.token) {
        nextToken = result.token
      }
      if (typeof result.access_token === "string" && result.access_token) {
        nextExtra.access_token = result.access_token
      }
      if (typeof result.refresh_token === "string" && result.refresh_token) {
        nextExtra.refresh_token = result.refresh_token
      }
      const nextName = (cur.name || "").trim() || String(result.account_name || result.user_name || "")
      return {
        ...cur,
        name: nextName,
        token: nextToken,
        extra: nextExtra,
      }
    })
    onNotify("success", "插件认证凭证已自动回填，请记得保存配置")
  }

  return (
    <section className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-sm font-medium text-foreground">外部网盘插件中心（UDS 动态驱动）</h2>
          <p className="text-xs text-muted-foreground">
            根据已加载插件的 Manifest 自动渲染配置项；QPS 限流、并发槽位与 Emby 用户绑定由 Hexgate 核心统一调度执行
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {loadingPlugins && <Loader2 className="h-3.5 w-3.5 animate-spin text-muted-foreground" />}
          {availablePlugins.map(plug => (
            <Button
              key={plug.id}
              variant="outline"
              size="xs"
              onClick={() => addInstance(plug.id)}
              className="bg-card hover:bg-[var(--color-surface-hover)]"
            >
              <Plus className="h-3.5 w-3.5" />
              添加 {plug.display_name || plug.id}
            </Button>
          ))}
        </div>
      </div>

      {instances.length === 0 ? (
        <div className="space-y-3 rounded-md border border-dashed border-border bg-card/40 p-6 text-center">
          <Cloud className="mx-auto h-6 w-6 text-muted-foreground/70" />
          <div className="space-y-1">
            <p className="text-xs font-medium text-foreground">暂未配置外部网盘插件实例</p>
            <p className="text-xs text-muted-foreground">点击上方按钮添加插件实例，支持动态扩展与统一流控 / Emby 用户绑定</p>
          </div>
        </div>
      ) : (
        <div className="space-y-3">
          {instances.map((inst, index) => {
            const pType = normalizePluginType(inst.type) || "webdav"
            const manifest = manifestMap[pType] || {
              id: pType,
              display_name: pType.toUpperCase(),
              version: "unknown",
              api_version: "vfs.v1",
              capabilities: [],
              config_schema: { fields: [] },
            }
            const desc = descriptorMap[pType]
            const testResult = testResults[index]
            const isTesting = testingIndex === index
            const fields = manifest.config_schema?.fields ?? []
            const policy = inst.host_policy ?? defaultPluginHostPolicy
            const boundUsers = policy.bound_emby_users ?? []
            const availableUsers = embyUsers.filter(u => !boundUsers.some(b => b.id === u.emby_user_id))
            const showPolicy = expandedPolicy[index] ?? (
              (policy.qps ?? 0) > 0 ||
              (policy.download_qps ?? 0) > 0 ||
              (policy.max_concurrent ?? 0) > 0 ||
              Boolean(policy.load_balance_enabled) ||
              (policy.priority ?? 0) !== 0 ||
              boundUsers.length > 0
            )

            return (
              <Card key={inst.id || index} className="bg-card">
                <CardHeader className="flex flex-row flex-wrap items-center justify-between gap-3 pb-3">
                  <div className="flex flex-wrap items-center gap-2">
                    <CardTitle className="text-sm font-medium">{inst.name || `插件实例 #${index + 1}`}</CardTitle>
                    <Badge variant="outline" className="font-mono text-[10px] uppercase">
                      {manifest.display_name || pType}
                    </Badge>
                    {desc && (
                      <Badge
                        variant="outline"
                        className={`text-[10px] ${desc.running ? "border-emerald-500/40 text-emerald-500" : "border-amber-500/40 text-amber-500"}`}
                      >
                        {desc.running ? `插件在线 v${manifest.version}` : "插件未运行"}
                      </Badge>
                    )}
                    <label className="flex items-center gap-1.5 text-xs cursor-pointer">
                      <Switch checked={inst.enabled} onCheckedChange={v => updateField(index, "enabled", v)} />
                      启用
                    </label>
                    {testResult && (
                      <span className={`inline-flex items-center gap-1 text-xs ${testResult.ok ? "text-emerald-500" : "text-destructive"}`}>
                        {testResult.ok && <CheckCircle2 className="h-3.5 w-3.5" />}
                        {testResult.message}
                      </span>
                    )}
                  </div>
                  <div className="flex flex-wrap items-center gap-1.5">
                    {manifest.ui_entry?.entry_path && (
                      <Button
                        variant="outline"
                        size="xs"
                        onClick={() =>
                          setSandboxTarget({
                            pluginId: pType,
                            instanceId: inst.id,
                            manifest,
                            title: `${inst.name || manifest.display_name} · ${manifest.ui_entry?.title || "插件界面"}`,
                          })
                        }
                      >
                        <AppWindow className="h-3.5 w-3.5" />
                        {manifest.ui_entry.title || "插件界面"}
                      </Button>
                    )}
                    {(manifest.auth_flows ?? []).map(flow => (
                      <Button
                        key={flow.id}
                        variant="outline"
                        size="xs"
                        onClick={() => setPendingAuth({ index, pluginId: pType, flow })}
                      >
                        <KeyRound className="h-3.5 w-3.5" />
                        {flow.title}
                      </Button>
                    ))}
                    {(manifest.actions ?? []).map(act => {
                      const actKey = `${inst.id}:${act.id}`
                      const busy = runningActionKey === actKey
                      return (
                        <Button
                          key={act.id}
                          variant="outline"
                          size="xs"
                          disabled={busy}
                          onClick={() => runAction(inst, act)}
                        >
                          {busy ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Play className="h-3.5 w-3.5" />}
                          {act.title}
                        </Button>
                      )
                    })}
                    <Button
                      variant="outline"
                      size="xs"
                      onClick={() => setExpandedPolicy(prev => ({ ...prev, [index]: !showPolicy }))}
                    >
                      <SlidersHorizontal className="h-3.5 w-3.5" />
                      宿主策略 {boundUsers.length > 0 ? `(${boundUsers.length} 绑定)` : ""}
                    </Button>
                    <Button
                      variant="outline"
                      size="xs"
                      disabled={isTesting}
                      onClick={() => testInstance(index)}
                      className="bg-card hover:bg-[var(--color-surface-hover)]"
                    >
                      {isTesting ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <PlugZap className="h-3.5 w-3.5" />}
                      测试连接
                    </Button>
                    <Button variant="ghost" size="icon-sm" onClick={() => removeInstance(index)} title="删除该实例">
                      <Trash2 className="h-3.5 w-3.5 text-destructive" />
                    </Button>
                  </div>
                </CardHeader>

                <CardContent className="space-y-4">
                  <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
                    <div className="space-y-1.5">
                      <Label className="text-xs">实例名称（唯一标识）</Label>
                      <Input
                        value={inst.name}
                        onChange={e => updateField(index, "name", e.target.value)}
                        placeholder={`例如：${pType}-main`}
                      />
                    </div>
                    <div className="space-y-1.5">
                      <Label className="text-xs">插件类型</Label>
                      <Select
                        value={pType}
                        onValueChange={v => {
                          const nextType = normalizePluginType(v) || v
                          const targetPlugin = availablePlugins.find(plug => plug.id === nextType)
                          const nextExtra: Record<string, unknown> = {}
                          for (const f of targetPlugin?.config_schema?.fields ?? []) {
                            if (f.default !== undefined && !["base_url", "root_path", "username", "password", "token", "stream_mode", "insecure_tls"].includes(f.key)) {
                              nextExtra[f.key] = f.default
                            }
                          }
                          updateInstance(index, cur => ({
                            ...cur,
                            type: nextType,
                            id: `${nextType}-${Date.now().toString(36)}`,
                            extra: nextExtra,
                          }))
                        }}
                      >
                        <SelectTrigger><SelectValue /></SelectTrigger>
                        <SelectContent>
                          {availablePlugins.map(plug => (
                            <SelectItem key={plug.id} value={plug.id}>
                              {plug.display_name || plug.id}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>

                    {!(manifest.settings_schema && manifest.settings_schema.sections.length > 0) && fields.map(field => {
                      const rawVal = getSchemaFieldValue(inst, field)
                      if (field.type === "boolean") {
                        return (
                          <div key={field.key} className="flex items-end pb-2">
                            <label className="flex items-center gap-2 text-xs cursor-pointer">
                              <Switch
                                checked={Boolean(rawVal)}
                                onCheckedChange={v => updateField(index, field.key, v)}
                              />
                              <span>{field.label}</span>
                            </label>
                          </div>
                        )
                      }
                      if (field.type === "select" && Array.isArray(field.options)) {
                        const validOptions = field.options.filter(opt => opt !== "")
                        const strVal = String(rawVal ?? field.default ?? validOptions[0] ?? "")
                        return (
                          <div key={field.key} className="space-y-1.5">
                            <Label className="text-xs">{field.label}</Label>
                            <Select value={strVal} onValueChange={v => updateField(index, field.key, v)}>
                              <SelectTrigger><SelectValue /></SelectTrigger>
                              <SelectContent>
                                {validOptions.map(opt => (
                                  <SelectItem key={opt} value={opt}>
                                    {field.key === "stream_mode" ? (STREAM_MODE_LABELS[opt] || opt) : opt}
                                  </SelectItem>
                                ))}
                              </SelectContent>
                            </Select>
                          </div>
                        )
                      }
                      const inputType = field.type === "password" ? "password" : field.type === "number" ? "number" : "text"
                      const spanClass = field.key === "base_url" ? "sm:col-span-2" : ""
                      return (
                        <div key={field.key} className={`space-y-1.5 ${spanClass}`}>
                          <Label className="text-xs">
                            {field.label}
                            {field.required && <span className="text-destructive ml-0.5">*</span>}
                          </Label>
                          <Input
                            type={inputType}
                            value={String(rawVal ?? "")}
                            onChange={e => updateField(
                              index,
                              field.key,
                              field.type === "number" ? Number(e.target.value || 0) : e.target.value
                            )}
                            placeholder={field.placeholder || ""}
                            autoComplete={field.type === "password" ? "new-password" : "off"}
                          />
                          {field.help && <p className="text-[11px] text-muted-foreground">{field.help}</p>}
                        </div>
                      )
                    })}
                  </div>

                  {manifest.settings_schema && manifest.settings_schema.sections.length > 0 && (() => {
                    const schemaValues: Record<string, unknown> = {}
                    const savedSecretKeys: string[] = []
                    for (const sec of manifest.settings_schema.sections) {
                      for (const f of sec.fields) {
                        const v = getSchemaFieldValue(inst, f)
                        schemaValues[f.key] = v
                        if ((f.secret || f.type === "password") && v !== undefined && String(v) !== "") {
                          savedSecretKeys.push(f.key)
                        }
                      }
                    }
                    return (
                      <PluginSchemaForm
                        pluginId={pType}
                        instanceId={inst.id}
                        schema={manifest.settings_schema}
                        values={schemaValues}
                        savedSecretKeys={savedSecretKeys}
                        onChange={nextVals => {
                          updateInstance(index, cur => {
                            const updated: PluginInstance = { ...cur, extra: { ...(cur.extra ?? {}) } }
                            for (const [k, v] of Object.entries(nextVals)) {
                              if (STANDARD_INSTANCE_KEYS.has(k)) {
                                ;(updated as unknown as Record<string, unknown>)[k] = v
                              } else {
                                updated.extra = { ...(updated.extra ?? {}), [k]: v }
                              }
                            }
                            return updated
                          })
                        }}
                      />
                    )
                  })()}

                  {showPolicy && (
                    <div className="rounded-md border border-border/80 bg-muted/20 p-3 space-y-3">
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <span className="text-xs font-medium text-foreground">宿主统一策略（QPS 限流 / 并发控制 / Emby 用户绑定）</span>
                        <span className="text-[11px] text-muted-foreground">由 Hexgate 核心统一执行，与具体网盘插件解耦</span>
                      </div>
                      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-4">
                        <div className="space-y-1">
                          <Label className="text-[11px]">元数据 API QPS（0=不限）</Label>
                          <Input
                            type="number"
                            step="0.1"
                            min="0"
                            value={policy.qps ?? 0}
                            onChange={e => updatePolicy(index, "qps", Math.max(0, Number(e.target.value) || 0))}
                          />
                        </div>
                        <div className="space-y-1">
                          <Label className="text-[11px]">取链 Download QPS（0=跟随全局）</Label>
                          <Input
                            type="number"
                            step="0.1"
                            min="0"
                            value={policy.download_qps ?? 0}
                            onChange={e => updatePolicy(index, "download_qps", Math.max(0, Number(e.target.value) || 0))}
                          />
                        </div>
                        <div className="space-y-1">
                          <Label className="text-[11px]">最大并发数（0=不限）</Label>
                          <Input
                            type="number"
                            min="0"
                            value={policy.max_concurrent ?? 0}
                            onChange={e => updatePolicy(index, "max_concurrent", Math.max(0, Math.floor(Number(e.target.value) || 0)))}
                          />
                        </div>
                        <div className="space-y-1">
                          <Label className="text-[11px]">优先级 & 负载均衡</Label>
                          <div className="flex items-center gap-2">
                            <Input
                              type="number"
                              value={policy.priority ?? 0}
                              onChange={e => updatePolicy(index, "priority", Math.floor(Number(e.target.value) || 0))}
                              className="w-20"
                              title="优先级（越大越优先）"
                            />
                            <label className="flex items-center gap-1.5 text-xs whitespace-nowrap cursor-pointer">
                              <Switch
                                checked={Boolean(policy.load_balance_enabled)}
                                onCheckedChange={v => updatePolicy(index, "load_balance_enabled", v)}
                              />
                              负载均衡
                            </label>
                          </div>
                        </div>
                      </div>

                      <div className="space-y-1.5 pt-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <Users className="h-3.5 w-3.5 text-muted-foreground" />
                          <Label className="text-xs">绑定 Emby 用户</Label>
                          {availableUsers.length > 0 && (
                            <Select value="" onValueChange={v => v && addEmbyBinding(index, v)}>
                              <SelectTrigger className="h-8 sm:h-7 w-full sm:w-48 text-xs">
                                <SelectValue placeholder="选择要绑定的 Emby 用户..." />
                              </SelectTrigger>
                              <SelectContent>
                                {availableUsers.map(u => (
                                  <SelectItem key={u.emby_user_id} value={u.emby_user_id}>
                                    {u.display_name || u.emby_user_name || u.emby_user_id}
                                  </SelectItem>
                                ))}
                              </SelectContent>
                            </Select>
                          )}
                        </div>
                        <div className="flex flex-wrap gap-1.5">
                          {boundUsers.length === 0 ? (
                            <span className="text-[11px] text-muted-foreground">未绑定特定 Emby 用户（按存储名或默认优先级路由）</span>
                          ) : (
                            boundUsers.map(user => (
                              <Badge key={user.id} variant="outline" className="gap-1 text-xs font-normal">
                                {user.name || user.id}
                                <button
                                  type="button"
                                  onClick={() => removeEmbyBinding(index, user.id)}
                                  className="ml-0.5 rounded-full hover:bg-muted p-0.5"
                                  title="解除绑定"
                                >
                                  <X className="h-3 w-3" />
                                </button>
                              </Badge>
                            ))
                          )}
                        </div>
                      </div>
                    </div>
                  )}
                </CardContent>
              </Card>
            )
          })}
        </div>
      )}

      <PluginActionModal
        open={Boolean(pendingAction)}
        pluginId={pendingAction ? (normalizePluginType(pendingAction.inst.type) || pendingAction.inst.type) : ""}
        instanceName={pendingAction?.inst.name || ""}
        action={pendingAction?.action || null}
        running={Boolean(pendingAction && runningActionKey === `${pendingAction.inst.id}:${pendingAction.action.id}`)}
        onClose={() => setPendingAction(null)}
        onSubmit={params => {
          if (pendingAction) {
            void executeActionRequest(pendingAction.inst, pendingAction.action, params)
          }
        }}
      />

      <PluginAuthModal
        open={Boolean(pendingAuth)}
        pluginId={pendingAuth?.pluginId || ""}
        flow={pendingAuth?.flow || null}
        onClose={() => setPendingAuth(null)}
        onCompleted={result => {
          if (pendingAuth) {
            applyAuthResultToInstance(pendingAuth.index, result)
          }
        }}
      />

      <Dialog open={Boolean(sandboxTarget)} onOpenChange={open => { if (!open) setSandboxTarget(null) }}>
        <DialogContent className="max-w-4xl p-0 border-0 bg-transparent shadow-none">
          {sandboxTarget && (
            <PluginSandboxFrame
              pluginId={sandboxTarget.pluginId}
              instanceId={sandboxTarget.instanceId}
              manifest={sandboxTarget.manifest}
              title={sandboxTarget.title}
              onClose={() => setSandboxTarget(null)}
            />
          )}
        </DialogContent>
      </Dialog>
    </section>
  )
}
