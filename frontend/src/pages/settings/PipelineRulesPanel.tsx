import { useCallback, useEffect, useState } from "react"
import { Plus, Trash2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { SegmentedControl } from "@/components/ui/segmented-control"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { AutoSaveStatus } from "@/components/AutoSaveStatus"
import RemoteFolderPicker from "@/components/RemoteFolderPicker"
import ConfigPage from "@/pages/Config"
import { useToast } from "@/lib/toast"
import { apiFetch } from "@/lib/utils"
import { useAutoSave } from "@/lib/autoSave"
import {
  type ConfigData,
  type ConfigValue,
  defaultConfig,
  getErrorMessage,
  hasActiveCloudStorage,
  isStoragePluginInstance,
  listCloudDriverOptions,
  mergeDefaults,
  updateConfigByPath,
} from "@/lib/config"

type PipelineSubTab = "tmdb" | "strm" | "upload" | "roots"

const subTabs: Array<{ value: PipelineSubTab; label: string }> = [
  { value: "tmdb", label: "TMDB 刮削" },
  { value: "strm", label: "STRM 与转存规则" },
  { value: "upload", label: "上传任务配置" },
  { value: "roots", label: "本地根目录" },
]

export default function PipelineRulesPanel() {
  const { toast } = useToast()
  const [subTab, setSubTab] = useState<PipelineSubTab>("tmdb")
  const [config, setConfig] = useState<ConfigData>(defaultConfig)
  const [loaded, setLoaded] = useState(false)

  const showMsg = useCallback((type: "success" | "error", text: string) => {
    toast({ text, variant: type })
  }, [toast])

  useEffect(() => {
    let active = true
    apiFetch("/api/config")
      .then(async r => {
        const data = await r.json().catch(() => ({}))
        if (!r.ok || !data?.data) throw new Error(data?.error || "加载管线配置失败")
        return data
      })
      .then(data => {
        if (!active) return
        setConfig(mergeDefaults(data.data))
        setLoaded(true)
      })
      .catch(err => {
        if (active) showMsg("error", getErrorMessage(err, "加载管线配置失败"))
      })
    return () => { active = false }
  }, [showMsg])

  const persistConfig = async (nextConfig: ConfigData) => {
    const res = await apiFetch("/api/config", {
      method: "PUT",
      body: JSON.stringify({ data: nextConfig }),
    })
    const data = await res.json().catch(() => ({}))
    if (!res.ok) throw new Error(data.error || "保存管线配置失败")
    if (data.reload_error) showMsg("error", `配置已保存，但热加载失败: ${data.reload_error}`)
  }

  const autoSaveStatus = useAutoSave(config, persistConfig, {
    enabled: loaded && subTab !== "tmdb",
    onError: err => showMsg("error", getErrorMessage(err)),
  })

  const updateConfig = (path: string[], value: ConfigValue) => {
    setConfig(prev => updateConfigByPath(prev, path, value))
  }

  const updateExtList = (field: "strm_exts" | "metadata_exts", raw: string) => {
    const list = raw
      .split(/[,，\s]+/)
      .map(s => s.trim())
      .filter(Boolean)
      .map(s => (s.startsWith(".") ? s : `.${s}`))
    updateConfig(["strm", field], list)
  }

  const folderBrowseDisabledReason = hasActiveCloudStorage(config)
    ? ""
    : "未配置可用的 115 Cookie 或 WebDAV / OpenList 存储，仍可手动输入路径。"
  const driverOptions = listCloudDriverOptions(config)
  const customStorageNames = new Set(
    (config.plugins?.instances ?? [])
      .filter(inst => isStoragePluginInstance(inst) && inst.type !== "115")
      .map(inst => inst.name?.trim())
      .filter((name): name is string => Boolean(name))
  )

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <SegmentedControl<PipelineSubTab>
          value={subTab}
          onChange={setSubTab}
          options={subTabs}
          className="w-fit max-w-full overflow-x-auto"
        />
        {subTab !== "tmdb" && <AutoSaveStatus status={autoSaveStatus} />}
      </div>

      {subTab === "tmdb" && <ConfigPage section="tmdb" />}

      {subTab === "strm" && loaded && (
        <div className="space-y-5">
          <section className="space-y-2.5">
            <div className="px-2 text-xs font-semibold text-muted-foreground">STRM 全局默认参数</div>
            <div className="hg-inset-group grid gap-4 p-5 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label>默认输出目录</Label>
                <Input
                  value={config.strm.output_dir}
                  onChange={e => updateConfig(["strm", "output_dir"], e.target.value)}
                  placeholder="/strm"
                />
                <p className="text-xs text-muted-foreground">STRM 任务未设置输出子路径时使用此目录</p>
              </div>
              <div className="space-y-1.5">
                <Label>云端 API 延迟 (ms)</Label>
                <Input
                  type="number"
                  min={0}
                  value={config.strm.api_delay_ms}
                  onChange={e => updateConfig(["strm", "api_delay_ms"], Math.max(0, Number(e.target.value) || 0))}
                />
                <p className="text-xs text-muted-foreground">扫描目录时的请求间隔，降低风控概率</p>
              </div>
              <div className="space-y-1.5">
                <Label>STRM 视频扩展名</Label>
                <Input
                  value={config.strm.strm_exts.join(", ")}
                  onChange={e => updateExtList("strm_exts", e.target.value)}
                  placeholder=".mkv, .mp4, .avi, .iso"
                />
              </div>
              <div className="space-y-1.5">
                <Label>元数据扩展名</Label>
                <Input
                  value={config.strm.metadata_exts.join(", ")}
                  onChange={e => updateExtList("metadata_exts", e.target.value)}
                  placeholder=".ass, .srt, .nfo, .jpg, .png"
                />
              </div>
            </div>
          </section>

          <section className="space-y-2.5">
            <div className="px-2 text-xs font-semibold text-muted-foreground">115 分享链接转存默认策略</div>
            <div className="hg-inset-group divide-y divide-border">
              <div className="flex items-center justify-between gap-4 p-4">
                <div>
                  <div className="text-[13.5px] font-medium text-foreground">启用分享转存自动化</div>
                  <div className="text-xs text-muted-foreground">通过识别整理页或外部接口触发 115 分享链接转存</div>
                </div>
                <Switch
                  checked={config.organizer.share_transfer.enabled}
                  onCheckedChange={v => updateConfig(["organizer", "share_transfer", "enabled"], v)}
                />
              </div>
              <div className="p-4 space-y-2">
                <Label>默认转存目标目录</Label>
                <RemoteFolderPicker
                  value={config.organizer.share_transfer.save_path}
                  placeholder="/待整理"
                  browseDisabledReason={folderBrowseDisabledReason}
                  onChange={path => updateConfig(["organizer", "share_transfer", "save_path"], path)}
                />
              </div>
              <div className="flex items-center justify-between gap-4 p-4">
                <div>
                  <div className="text-[13.5px] font-medium text-foreground">转存后自动识别整理</div>
                  <div className="text-xs text-muted-foreground">完成转存后立即触发匹配与重命名</div>
                </div>
                <Switch
                  checked={config.organizer.share_transfer.auto_organize}
                  onCheckedChange={v => updateConfig(["organizer", "share_transfer", "auto_organize"], v)}
                />
              </div>
              <div className="flex items-center justify-between gap-4 p-4">
                <div>
                  <div className="text-[13.5px] font-medium text-foreground">整理后自动生成 STRM</div>
                  <div className="text-xs text-muted-foreground">自动衔接 STRM 增量刷新并通知 Emby</div>
                </div>
                <Switch
                  checked={config.organizer.share_transfer.auto_generate_strm}
                  onCheckedChange={v => updateConfig(["organizer", "share_transfer", "auto_generate_strm"], v)}
                />
              </div>
            </div>
          </section>
        </div>
      )}

      {subTab === "upload" && loaded && (
        <section className="space-y-3">
          <div className="flex flex-wrap items-center justify-between gap-2 px-1">
            <div className="min-w-0 text-xs font-semibold text-muted-foreground">
              上传监控任务配置（原上传页弹窗已统一收拢至此）
            </div>
            <Button
              variant="outline"
              size="xs"
              className="shrink-0"
              onClick={() => {
                const tasks = [
                  ...config.upload.tasks,
                  {
                    name: `上传任务 ${config.upload.tasks.length + 1}`,
                    enabled: true,
                    local_path: "",
                    remote_path: "",
                    conflict_mode: "skip",
                    driver_name: "",
                    watch: true,
                    rapid_upload: true,
                    generate_strm: false,
                    strm_task_index: -1,
                  },
                ]
                updateConfig(["upload", "tasks"], tasks)
              }}
            >
              <Plus className="h-3.5 w-3.5" />
              添加任务
            </Button>
          </div>

          {config.upload.tasks.length === 0 ? (
            <div className="hg-inset-group p-8 text-center text-[13px] text-muted-foreground">
              暂无上传任务，点击右上角「添加任务」创建本地目录到云端的同步规则。
            </div>
          ) : (
            <div className="space-y-3">
              {config.upload.tasks.map((task, idx) => {
                const selectedDriver = task.driver_name?.trim() ?? ""
                const isCustomStorage = selectedDriver !== "" && customStorageNames.has(selectedDriver)
                const patchTask = (patch: Partial<typeof task>) => {
                  const next = [...config.upload.tasks]
                  next[idx] = { ...next[idx], ...patch }
                  updateConfig(["upload", "tasks"], next)
                }
                return (
                  <div key={idx} className="hg-inset-group p-4 space-y-4">
                    <div className="flex items-center justify-between gap-2 sm:gap-3 border-b border-border pb-3">
                      <div className="flex min-w-0 flex-1 items-center gap-2.5 sm:gap-3">
                        <Input
                          value={task.name}
                          onChange={e => patchTask({ name: e.target.value })}
                          className="h-8 min-w-0 flex-1 font-medium sm:w-44 sm:flex-none"
                          placeholder={`上传任务 ${idx + 1}`}
                        />
                        <label className="flex shrink-0 items-center gap-1.5 whitespace-nowrap text-xs text-muted-foreground">
                          <Switch checked={task.enabled} onCheckedChange={v => patchTask({ enabled: v })} />
                          启用
                        </label>
                      </div>
                      <Button
                        variant="ghost"
                        size="icon-sm"
                        className="shrink-0 text-muted-foreground hover:text-destructive"
                        onClick={() => updateConfig(["upload", "tasks"], config.upload.tasks.filter((_, i) => i !== idx))}
                        aria-label="删除任务"
                      >
                        <Trash2 className="h-3.5 w-3.5" />
                      </Button>
                    </div>

                    <div className="grid grid-cols-1 gap-3.5 sm:grid-cols-2">
                      <div className="space-y-1.5">
                        <Label className="text-xs">本地监控路径</Label>
                        <Input
                          value={task.local_path}
                          onChange={e => patchTask({ local_path: e.target.value })}
                          placeholder="/downloads/completed"
                        />
                      </div>
                      <div className="space-y-1.5">
                        <Label className="text-xs">目标云存储</Label>
                        <Select
                          value={selectedDriver || "__auto__"}
                          onValueChange={v => patchTask({ driver_name: v === "__auto__" ? "" : v })}
                        >
                          <SelectTrigger><SelectValue /></SelectTrigger>
                          <SelectContent>
                            <SelectItem value="__auto__">默认存储（优先 115）</SelectItem>
                            {driverOptions.map(opt => (
                              <SelectItem key={opt.value} value={opt.value}>{opt.label}</SelectItem>
                            ))}
                          </SelectContent>
                        </Select>
                      </div>
                      <div className="space-y-1.5 sm:col-span-2">
                        <Label className="text-xs">云端目标目录</Label>
                        <RemoteFolderPicker
                          value={task.remote_path}
                          driverName={selectedDriver}
                          placeholder="/待整理"
                          browseDisabledReason={folderBrowseDisabledReason}
                          onChange={path => patchTask({ remote_path: path })}
                        />
                      </div>
                    </div>

                    <div className="flex flex-wrap items-center gap-5 pt-1 text-xs text-muted-foreground">
                      <label className="flex items-center gap-2">
                        <Switch checked={task.watch} onCheckedChange={v => patchTask({ watch: v })} />
                        实时监控目录
                      </label>
                      {!isCustomStorage && (
                        <label className="flex items-center gap-2">
                          <Switch checked={task.rapid_upload} onCheckedChange={v => patchTask({ rapid_upload: v })} />
                          秒传优先
                        </label>
                      )}
                      <label className="flex items-center gap-2">
                        <Switch checked={task.generate_strm} onCheckedChange={v => patchTask({ generate_strm: v })} />
                        上传后生成 STRM
                      </label>
                    </div>
                  </div>
                )
              })}
            </div>
          )}
        </section>
      )}

      {subTab === "roots" && loaded && (
        <section className="space-y-3">
          <div className="flex flex-wrap items-center justify-between gap-2 px-1">
            <div className="min-w-0 text-xs font-semibold text-muted-foreground">
              文件管理允许访问的本地根目录
            </div>
            <Button
              variant="outline"
              size="xs"
              className="shrink-0"
              onClick={() => {
                updateConfig(["file_manager", "local_roots"], [
                  ...config.file_manager.local_roots,
                  { name: `本地目录 ${config.file_manager.local_roots.length + 1}`, path: "" },
                ])
              }}
            >
              <Plus className="h-3.5 w-3.5" />
              添加根目录
            </Button>
          </div>
          <div className="hg-inset-group divide-y divide-border">
            {config.file_manager.local_roots.length === 0 ? (
              <div className="p-8 text-center text-[13px] text-muted-foreground">
                尚未配置本地根目录，添加后即可在「文件与日志 → 文件管理」中直接浏览本地文件夹。
              </div>
            ) : (
              config.file_manager.local_roots.map((root, idx) => (
                <div key={idx} className="grid grid-cols-1 items-center gap-2.5 p-3.5 sm:grid-cols-[180px_minmax(0,1fr)_auto] sm:gap-3 sm:p-4">
                  <Input
                    value={root.name}
                    onChange={e => {
                      const next = [...config.file_manager.local_roots]
                      next[idx] = { ...next[idx], name: e.target.value }
                      updateConfig(["file_manager", "local_roots"], next)
                    }}
                    placeholder="显示名称"
                  />
                  <Input
                    value={root.path}
                    onChange={e => {
                      const next = [...config.file_manager.local_roots]
                      next[idx] = { ...next[idx], path: e.target.value }
                      updateConfig(["file_manager", "local_roots"], next)
                    }}
                    placeholder="/media 或 /downloads"
                    className="font-mono"
                  />
                  <Button
                    variant="ghost"
                    size="icon-sm"
                    className="justify-self-end text-muted-foreground hover:text-destructive"
                    onClick={() =>
                      updateConfig(
                        ["file_manager", "local_roots"],
                        config.file_manager.local_roots.filter((_, i) => i !== idx)
                      )
                    }
                    aria-label="删除根目录"
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </Button>
                </div>
              ))
            )}
          </div>
        </section>
      )}
    </div>
  )
}
