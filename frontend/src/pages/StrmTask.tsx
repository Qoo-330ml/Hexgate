import { useEffect, useState, useCallback } from "react"
import { AlertBanner } from "@/components/ui/alert-banner"
import { Card, CardContent, CardHeader } from "@/components/ui/card"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { Separator } from "@/components/ui/separator"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { useToast } from "@/lib/toast"
import { apiFetch } from "@/lib/utils"
import { Play, Pencil, Plus, Trash2, AlertTriangle, Square, Clock } from "lucide-react"
import SchedulePicker from "@/components/SchedulePicker"
import RemoteFolderPicker from "@/components/RemoteFolderPicker"
import { type ConfigData, type ConfigValue, type StrmTask, defaultConfig, getErrorMessage, hasActiveCloudStorage, listCloudDriverOptions, mergeDefaults, updateConfigByPath } from "@/lib/config"
import { useAutoSave } from "@/lib/autoSave"
import { usePolling } from "@/lib/usePolling"
import { AutoSaveStatus } from "@/components/AutoSaveStatus"

const defaultStrmTask: StrmTask = {
  name: "",
  enabled: true,
  path: "",
  driver_name: "",
  schedule: false,
  cron_expr: "0 */6 * * *",
  mode: "skip",
  output_dir: "",
  strm_format: "pickcode",
  media_type: "auto",
  redirect_port: 2083,
  download_metadata: false,
}

function sanitizeConfig(config: ConfigData): ConfigData {
  const sanitized = structuredClone(config)
  sanitized.strm.tasks = sanitized.strm.tasks
    .filter((t: StrmTask) => t.name || t.path)
    .map((t: StrmTask) => ({ ...t, strm_format: t.strm_format || "pickcode" }))
  return sanitized
}

function normalizeStrmTasks(config: ConfigData): ConfigData {
  const normalized = structuredClone(config)
  normalized.strm.tasks = normalized.strm.tasks.map((t: StrmTask) => ({ ...t, strm_format: t.strm_format || "pickcode", driver_name: t.driver_name ?? "" }))
  return normalized
}

function EditableName({ value, onSave }: { value: string; onSave: (name: string) => void }) {
  const [editing, setEditing] = useState(false)
  const [tempValue, setTempValue] = useState(value)

  if (!editing) {
    return (
      <div className="flex items-center gap-1">
        <span className="text-sm text-foreground">{value || "未命名"}</span>
        <button
          type="button"
          onClick={() => { setTempValue(value); setEditing(true) }}
          className="text-muted-foreground hover:text-foreground transition-colors"
        >
          <Pencil className="h-3 w-3" />
        </button>
      </div>
    )
  }

  return (
    <div className="flex items-center gap-1">
      <Input
        value={tempValue}
        onChange={e => setTempValue(e.target.value)}
        className="h-8 text-xs w-32 focus-visible:ring-0 focus-visible:ring-offset-0"
        autoFocus
      />
      <Button size="xs" onClick={() => { onSave(tempValue || value); setEditing(false) }}>
        确定
      </Button>
    </div>
  )
}

export default function StrmTaskPage() {
  const [config, setConfig] = useState<ConfigData>(defaultConfig)
  const [strmRunning, setStrmRunning] = useState(false)
  const [singleTaskRunning, setSingleTaskRunning] = useState<number | null>(null)
  const { toast } = useToast()
  const [polling, setPolling] = useState(0)
  const [loaded, setLoaded] = useState(false)
  const [strmMissing, setStrmMissing] = useState<string[]>([])
  const folderBrowseDisabledReason = hasActiveCloudStorage(config) ? "" : "未配置可用的 115 Cookie 账号或 WebDAV / OpenList 存储，无法浏览云端目录；你仍可手动输入路径。"
  const driverOptions = listCloudDriverOptions(config)

  const showMsg = useCallback((type: "success" | "error", text: string) => {
    toast({ text, variant: type })
  }, [toast])

  useEffect(() => {
    let active = true
    apiFetch("/api/config")
      .then(async r => {
        const data = await r.json().catch(() => ({}))
        if (!r.ok || !data?.data) throw new Error(data?.error || "加载 STRM 配置失败")
        return data
      })
      .then(data => {
        if (!active) return
        setConfig(normalizeStrmTasks(mergeDefaults(data.data)))
        setLoaded(true)
      })
      .catch(err => {
        if (active) showMsg("error", getErrorMessage(err, "加载 STRM 配置失败"))
      })
    return () => { active = false }
  }, [showMsg])

  useEffect(() => {
    if (!loaded) return
    apiFetch("/api/tasks/strm/check").then(r => r.ok ? r.json() : null).then(data => {
      if (data) setStrmMissing(data.missing || [])
    }).catch(() => undefined)
  }, [loaded])

  useEffect(() => {
    apiFetch("/api/tasks/strm/status").then(r => r.ok ? r.json() : null).then(data => {
      if (!data) return
      setStrmRunning(Boolean(data.running))
      if (!data.running) {
        setSingleTaskRunning(null)
      }
    }).catch(() => undefined)
  }, [polling])

  usePolling(() => setPolling(p => p + 1), 2000, {
    enabled: strmRunning,
    // 原实现首个 tick 在 2s 后；状态首拉由上面的 /api/tasks/strm/status effect 负责
    immediate: false,
  })

  const persistConfig = async (nextConfig: ConfigData) => {
    const res = await apiFetch("/api/config", {
      method: "PUT",
      body: JSON.stringify({ data: sanitizeConfig(nextConfig) }),
    })
    const data = await res.json()
    if (!res.ok) throw new Error(data.error)
    if (data.reload_error) showMsg("error", `配置已保存，但热加载失败: ${data.reload_error}`)
    apiFetch("/api/tasks/strm/check").then(r => r.json()).then(d => setStrmMissing(d.missing || []))
  }

  const autoSaveStatus = useAutoSave(config, persistConfig, {
    enabled: loaded,
    onError: err => showMsg("error", getErrorMessage(err)),
  })

  const handleGenSingleStrm = async (index: number) => {
    try {
      const res = await apiFetch(`/api/tasks/strm/${index}/run`, { method: "POST" })
      const data = await res.json()
      if (res.status === 409) { showMsg("error", data.error); return }
      if (!res.ok) throw new Error(data.error)
      setSingleTaskRunning(index)
      setStrmRunning(true)
      showMsg("success", data.message)
    } catch (err: unknown) {
      showMsg("error", getErrorMessage(err))
    }
  }

  const handleCancelStrm = async () => {
    try {
      const res = await apiFetch("/api/tasks/strm/cancel", { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error)
      showMsg("success", data.message)
      setStrmRunning(false)
      setSingleTaskRunning(null)
    } catch (err: unknown) {
      showMsg("error", getErrorMessage(err))
    }
  }

  const updateConfig = (path: string[], value: ConfigValue) => {
    setConfig(prev => updateConfigByPath(prev, path, value))
  }

  const addTask = () => {
    setConfig(prev => {
      const next = structuredClone(prev)
      const taskNumber = next.strm.tasks.length + 1
      next.strm.tasks = [...next.strm.tasks, { ...defaultStrmTask, name: `STRM任务${taskNumber}` }]
      return next
    })
  }

  const removeTask = (index: number) => {
    setConfig(prev => {
      const next = structuredClone(prev)
      next.strm.tasks = next.strm.tasks.filter((_, i) => i !== index)
      return next
    })
  }

  const updateTask = <K extends keyof StrmTask>(index: number, field: K, value: StrmTask[K]) => {
    setConfig(prev => {
      const next = structuredClone(prev)
      next.strm.tasks[index][field] = value
      return next
    })
  }

  const updateExtList = (field: "strm_exts" | "metadata_exts", value: string) => {
    const exts = value.split(",").map(e => e.trim()).filter(Boolean).map(e => e.startsWith(".") ? e : `.${e}`)
    updateConfig(["strm", field], exts)
  }

  if (!loaded) {
    return (
      <div className="space-y-6">
        <div className="animate-pulse space-y-4">
          <div className="h-8 w-48 bg-muted rounded" />
          <div className="h-4 w-64 bg-muted rounded" />
          <div className="h-[500px] bg-muted rounded-lg" />
        </div>
      </div>
    )
  }

  return (
    <div className="space-y-6">
        <div className="flex items-center justify-between gap-3">
          <div>
            <h2 className="text-lg font-semibold tracking-tight text-foreground">STRM 任务</h2>
        </div>
        <div className="flex items-center gap-2">
          <AutoSaveStatus status={autoSaveStatus} />
        </div>
      </div>

      {strmMissing.length > 0 && (
        <AlertBanner variant="warning">
          <div className="flex items-center gap-2 font-medium mb-1">
            <AlertTriangle className="h-3.5 w-3.5" />
            系统设置未完成，无法运行 STRM 生成任务
          </div>
          <ul className="list-disc list-inside space-y-0.5 ml-6">
            {strmMissing.map((m, i) => (
              <li key={i}>{m}</li>
            ))}
          </ul>
          <p className="mt-1.5 text-xs opacity-80">请前往「系统设置」或「存储池管理」完成以上配置后重试</p>
        </AlertBanner>
      )}

      <Separator />

      <section className="space-y-4">
        <div className="flex items-center justify-between gap-3">
          <h3 className="text-base font-semibold text-muted-foreground">Strm 任务列表</h3>
          <Button variant="outline" size="xs" onClick={addTask} className="bg-card hover:bg-[var(--color-surface-hover)]">
            <Plus className="h-3.5 w-3.5" />添加任务
          </Button>
        </div>

        {config.strm.tasks.length === 0 && (
          <p className="text-sm text-muted-foreground">暂未配置任务</p>
        )}
        {config.strm.tasks.map((task, i) => (
            <Card key={i} className="w-full bg-card">
              <CardHeader className="flex flex-row items-center justify-between gap-3">
                <div className="flex items-center gap-2">
                  <h5 className="font-medium text-sm whitespace-nowrap">任务 #{i + 1}</h5>
                  <EditableName value={task.name} onSave={(name) => updateTask(i, "name", name)} />
                  <label className="flex items-center gap-1.5 cursor-pointer">
                    <Switch
                      checked={task.enabled}
                      onCheckedChange={v => updateTask(i, "enabled", v)}
                    />
                    <span className="text-xs text-muted-foreground whitespace-nowrap">启用</span>
                  </label>
                </div>
                <div className="flex items-center gap-1">
                  {singleTaskRunning === i && strmRunning ? (
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      className="text-destructive hover:bg-destructive/10 hover:text-destructive"
                      onClick={handleCancelStrm}
                      title="停止当前 STRM 任务"
                    >
                      <Square className="h-3.5 w-3.5" />
                    </Button>
                  ) : (
                    <Button
                      variant="ghost"
                      size="icon-sm"
                      className="text-primary hover:bg-primary/10 hover:text-primary"
                      onClick={() => handleGenSingleStrm(i)}
                      disabled={strmRunning || strmMissing.length > 0}
                      title={strmMissing.length > 0 ? "系统设置未完成，无法运行" : `生成 ${task.name || `任务${i + 1}`} 的 strm`}
                    >
                      <Play className="h-3.5 w-3.5" />
                    </Button>
                  )}
                  <Button variant="ghost" size="icon-sm" onClick={() => removeTask(i)}>
                    <Trash2 className="h-3.5 w-3.5 text-destructive" />
                  </Button>
                </div>
              </CardHeader>
              <CardContent className="space-y-4">
                <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                  <div className="space-y-1.5">
                    <Label className="text-xs">媒体类型</Label>
                    <Select value={task.media_type || "auto"} onValueChange={v => updateTask(i, "media_type", v)}>
                      <SelectTrigger>
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="auto">自动判断</SelectItem>
                        <SelectItem value="movie">电影</SelectItem>
                        <SelectItem value="tv">剧集</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">云存储源</Label>
                    <Select
                      value={task.driver_name?.trim() ? task.driver_name : "__default__"}
                      onValueChange={v => updateTask(i, "driver_name", v === "__default__" ? "" : v)}
                    >
                      <SelectTrigger>
                        <SelectValue placeholder="自动（默认存储）" />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="__default__">自动（优先 115，否则默认云存储）</SelectItem>
                        {driverOptions.map(opt => (
                          <SelectItem key={opt.value} value={opt.value}>{opt.label}</SelectItem>
                        ))}
                        {task.driver_name?.trim() && !driverOptions.some(opt => opt.value === task.driver_name) && (
                          <SelectItem value={task.driver_name}>{task.driver_name}（未匹配到已启用配置）</SelectItem>
                        )}
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">云端路径</Label>
                    <RemoteFolderPicker
                      value={task.path}
                      driverName={task.driver_name || ""}
                      placeholder="从云端根目录选择"
                      browseDisabledReason={folderBrowseDisabledReason}
                      onChange={path => updateTask(i, "path", path)}
                    />
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">输出子路径</Label>
                    <Input
                      value={task.output_dir}
                      onChange={e => updateTask(i, "output_dir", e.target.value)}

                    />
                    <p className="text-xs text-muted-foreground">留空时自动使用 /strm/任务名</p>
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">文件冲突处理</Label>
                    <Select value={task.mode || "skip"} onValueChange={v => updateTask(i, "mode", v)}>
                      <SelectTrigger>
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="skip">跳过已存在的文件</SelectItem>
                        <SelectItem value="overwrite">覆盖已存在的文件</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">302端口</Label>
                    <Input
                      type="number"
                      min={1}
                      max={65535}
                      value={task.redirect_port || 2083}
                      onChange={e => updateTask(i, "redirect_port", Number(e.target.value) || 2083)}
                    />
                    <p className="text-xs text-muted-foreground">主 Emby 默认 2083；附加 Emby 使用分配端口，如 2077</p>
                  </div>
                </div>
                <div className="space-y-2">
                  <div className="flex items-center gap-6">
                    <div className="flex items-center gap-2">
                      <Switch
                        checked={task.schedule}
                        onCheckedChange={v => updateTask(i, "schedule", v)}
                      />
                      <Label className="text-xs flex items-center gap-1">
                        <Clock className="h-3 w-3" />
                        定时执行
                      </Label>
                    </div>
                    <div className="flex items-center gap-2">
                      <Switch
                        checked={task.download_metadata}
                        onCheckedChange={v => updateTask(i, "download_metadata", v)}
                      />
                      <Label className="text-xs">下载元数据</Label>
                    </div>
                  </div>
                  {task.schedule && (
                    <SchedulePicker
                      schedule={task.schedule}
                      cronExpr={task.cron_expr || "0 */6 * * *"}
                      onScheduleChange={v => updateTask(i, "schedule", v)}
                      onCronExprChange={v => updateTask(i, "cron_expr", v)}
                      noHeader
                    />
                  )}
                </div>
              </CardContent>
            </Card>
        ))}

        <Separator />

        <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div className="space-y-2">
              <Label htmlFor="output_dir">默认输出目录</Label>
              <Input
                id="output_dir"
                value={config.strm.output_dir}
                onChange={e => updateConfig(["strm", "output_dir"], e.target.value)}
                placeholder="/strm"
              />
              <p className="text-xs text-muted-foreground">任务未设置输出子路径时使用此目录</p>
            </div>
            <div className="space-y-2">
              <Label htmlFor="metadata_exts">元数据后缀集合</Label>
              <Input
                id="metadata_exts"
                value={config.strm.metadata_exts.join(", ")}
                onChange={e => updateExtList("metadata_exts", e.target.value)}
                placeholder=".ass, .srt, .nfo, .jpg, .png"
              />
            </div>
            <div className="space-y-2">
              <Label htmlFor="strm_exts">strm 后缀集合</Label>
              <Input
                id="strm_exts"
                value={config.strm.strm_exts.join(", ")}
                onChange={e => updateExtList("strm_exts", e.target.value)}
                placeholder=".mkv, .mp4, .avi, .mp3, .flac"
              />
            </div>
          </div>
      </section>

    </div>
  )
}
