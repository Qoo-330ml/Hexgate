import { useEffect, useState, useCallback } from "react"
import { AlertBanner } from "@/components/ui/alert-banner"
import { Card, CardContent } from "@/components/ui/card"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { apiFetch } from "@/lib/utils"
import { Pencil, Plus, Trash2 } from "lucide-react"
import {
  Dialog,
  DialogContent,
  DialogHeader,
  DialogTitle,
  DialogDescription,
  DialogFooter,
} from "@/components/ui/dialog"
import { type ConfigData, type ConfigValue, defaultConfig, getErrorMessage, hasActive115Cookie, mergeDefaults, updateConfigByPath } from "@/lib/config"
import RemoteFolderPicker from "@/components/RemoteFolderPicker"
import { useAutoSave } from "@/lib/autoSave"
import { AutoSaveStatus } from "@/components/AutoSaveStatus"

function sanitizeConfig(config: ConfigData): ConfigData {
  const sanitized = structuredClone(config)
  sanitized.upload.tasks = sanitized.upload.tasks.map(task => {
    const nextTask = { ...task } as typeof task & { strm_output_dir?: string }
    delete nextTask.strm_output_dir
    return nextTask
  })
  return sanitized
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

interface UploadConfigDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  onSaved?: () => void
}

export default function UploadConfigDialog({ open, onOpenChange, onSaved }: UploadConfigDialogProps) {
  const [config, setConfig] = useState<ConfigData>(defaultConfig)
  const [message, setMessage] = useState<{ type: "success" | "error"; text: string } | null>(null)
  const [loaded, setLoaded] = useState(false)
  const folderBrowseDisabledReason = hasActive115Cookie(config) ? "" : "未配置可用的 115 Cookie 账号，无法浏览云端目录；你仍可手动输入路径。"

  useEffect(() => {
    if (open && !loaded) {
      apiFetch("/api/config").then(r => r.json()).then(data => {
        if (data.data) {
          setConfig(mergeDefaults(data.data))
        }
        setLoaded(true)
      })
    }
  }, [open, loaded])

  const showMsg = useCallback((type: "success" | "error", text: string) => {
    setMessage({ type, text })
    setTimeout(() => setMessage(null), 5000)
  }, [])

  const persistConfig = async (nextConfig: ConfigData) => {
    const res = await apiFetch("/api/config", {
      method: "PUT",
      body: JSON.stringify({ data: sanitizeConfig(nextConfig) }),
    })
    const data = await res.json()
    if (!res.ok) throw new Error(data.error)
    if (data.reload_error) showMsg("error", `配置已保存，但热加载失败: ${data.reload_error}`)
    onSaved?.()
  }

  const autoSaveStatus = useAutoSave(config, persistConfig, {
    enabled: open && loaded,
    onError: err => showMsg("error", getErrorMessage(err)),
  })

  const updateConfig = (path: string[], value: ConfigValue) => {
    setConfig(prev => updateConfigByPath(prev, path, value))
  }

  const strmTasks = config.strm.tasks

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-5xl w-[calc(100%-2rem)] max-h-[90vh] bg-card">
        <DialogHeader>
          <DialogTitle>上传配置</DialogTitle>
          <DialogDescription>管理上传任务配置，修改后自动保存并热加载</DialogDescription>
        </DialogHeader>

        {message && (
          <AlertBanner variant={message.type === "success" ? "success" : "destructive"}>
            {message.text}
          </AlertBanner>
        )}

        <div className="space-y-4 max-h-[60vh] overflow-y-auto pr-1">
          <div className="flex items-center justify-between">
            <h4 className="font-medium">上传任务列表</h4>
            <Button variant="outline" size="xs" onClick={() => {
              const tasks = [...config.upload.tasks, {
                name: `上传任务${config.upload.tasks.length + 1}`,
                enabled: true,
                local_path: "",
                remote_path: "",
                conflict_mode: "skip",
                watch: true,
                rapid_upload: true,
                generate_strm: false,
                strm_task_index: -1,
              }]
              updateConfig(["upload", "tasks"], tasks)
            }}>
              <Plus className="h-3.5 w-3.5" />添加
            </Button>
          </div>
          {config.upload.tasks.map((task, i) => (
            <Card key={i} className="bg-card">
              <CardContent className="pt-4 space-y-3">
                <div className="flex items-center justify-between">
                  <div className="flex items-center gap-3">
                    <span className="text-sm font-medium">上传任务 #{i + 1}</span>
                    <EditableName value={task.name} onSave={(name) => {
                      const tasks = [...config.upload.tasks]
                      tasks[i] = { ...tasks[i], name }
                      updateConfig(["upload", "tasks"], tasks)
                    }} />
                    <label className="flex items-center gap-1.5 cursor-pointer">
                      <Switch
                        checked={task.enabled}
                        onCheckedChange={(v) => {
                          const tasks = [...config.upload.tasks]
                          tasks[i] = { ...tasks[i], enabled: v }
                          updateConfig(["upload", "tasks"], tasks)
                        }}
                      />
                      <span className="text-xs text-muted-foreground whitespace-nowrap">启用</span>
                    </label>
                  </div>
                  <div className="flex items-center gap-3">
                    <label className="flex items-center gap-1.5 cursor-pointer">
                      <Switch
                        checked={task.watch}
                        onCheckedChange={(v) => {
                          const tasks = [...config.upload.tasks]
                          tasks[i] = { ...tasks[i], watch: v }
                          updateConfig(["upload", "tasks"], tasks)
                        }}
                      />
                      <span className="text-xs text-muted-foreground whitespace-nowrap">自动监控</span>
                    </label>
                    <label className="flex items-center gap-1.5 cursor-pointer">
                      <Switch
                        checked={task.rapid_upload}
                        onCheckedChange={(v) => {
                          const tasks = [...config.upload.tasks]
                          tasks[i] = { ...tasks[i], rapid_upload: v }
                          updateConfig(["upload", "tasks"], tasks)
                        }}
                      />
                      <span className="text-xs text-muted-foreground whitespace-nowrap">秒传</span>
                    </label>
                    <label className="flex items-center gap-1.5 cursor-pointer">
                      <Switch
                        checked={task.generate_strm}
                        onCheckedChange={(v) => {
                          const tasks = [...config.upload.tasks]
                          tasks[i] = {
                            ...tasks[i],
                            generate_strm: v,
                            strm_task_index: v && tasks[i].strm_task_index < 0 && strmTasks.length > 0 ? 0 : tasks[i].strm_task_index,
                          }
                          updateConfig(["upload", "tasks"], tasks)
                        }}
                      />
                      <span className="text-xs text-muted-foreground whitespace-nowrap">生成 STRM</span>
                    </label>
                    <Button variant="ghost" size="xs" onClick={() => {
                      const tasks = config.upload.tasks.filter((_, idx) => idx !== i)
                      updateConfig(["upload", "tasks"], tasks)
                    }}>
                      <Trash2 className="h-3 w-3 text-destructive" />
                    </Button>
                  </div>
                </div>
                <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                  <div className="space-y-1">
                    <Label className="text-xs">本地路径</Label>
                    <Input
                      value={task.local_path}
                      placeholder="例: /media"
                      onChange={e => {
                        const tasks = [...config.upload.tasks]
                        tasks[i] = { ...tasks[i], local_path: e.target.value }
                        updateConfig(["upload", "tasks"], tasks)
                      }}
                    />
                  </div>
                  <div className="space-y-1">
                    <Label className="text-xs">115 远程路径</Label>
                    <RemoteFolderPicker
                      value={task.remote_path}
                      placeholder="从 115 根目录选择"
                      browseDisabledReason={folderBrowseDisabledReason}
                      onChange={remotePath => {
                        const tasks = [...config.upload.tasks]
                        tasks[i] = { ...tasks[i], remote_path: remotePath }
                        updateConfig(["upload", "tasks"], tasks)
                      }}
                    />
                  </div>
                  <div className="space-y-1">
                    <Label className="text-xs">冲突策略</Label>
                    <Select value={task.conflict_mode} onValueChange={v => {
                      const tasks = [...config.upload.tasks]
                      tasks[i] = { ...tasks[i], conflict_mode: v }
                      updateConfig(["upload", "tasks"], tasks)
                    }}>
                      <SelectTrigger>
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="skip">跳过（同名文件不覆盖）</SelectItem>
                        <SelectItem value="overwrite">覆盖（删除远程旧文件后上传）</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="space-y-1 sm:col-span-2">
                    <Label className="text-xs">STRM 任务</Label>
                    <Select
                      value={task.strm_task_index >= 0 ? String(task.strm_task_index) : "none"}
                      onValueChange={v => {
                        const tasks = [...config.upload.tasks]
                        tasks[i] = { ...tasks[i], strm_task_index: v === "none" ? -1 : Number(v) }
                        updateConfig(["upload", "tasks"], tasks)
                      }}
                      disabled={!task.generate_strm || strmTasks.length === 0}
                    >
                      <SelectTrigger>
                        <SelectValue placeholder="选择 STRM 任务" />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="none">不选择</SelectItem>
                        {strmTasks.map((strmTask, index) => (
                          <SelectItem key={index} value={String(index)}>
                            {strmTask.name || `STRM任务 #${index + 1}`}（{strmTask.path || "未配置来源"} -&gt; {strmTask.output_dir || config.strm.output_dir || "默认输出"}）
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </div>
                </div>
              </CardContent>
            </Card>
          ))}
          {config.upload.tasks.length === 0 && (
            <p className="text-sm text-muted-foreground text-center py-4">暂无上传任务，点击上方「添加」按钮创建</p>
          )}
        </div>

        <DialogFooter>
          <AutoSaveStatus status={autoSaveStatus} className="mr-auto" />
          <Button variant="outline" size="xs" onClick={() => onOpenChange(false)}>取消</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
