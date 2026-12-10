import { useEffect, useMemo, useState, useCallback } from "react"
import { Button } from "@/components/ui/button"
import { useToast } from "@/lib/toast"
import { apiFetch } from "@/lib/utils"
import { Plus } from "lucide-react"
import { getErrorMessage, hasActive115Cookie, hasActiveCloudStorage, listCloudDriverOptions } from "@/lib/config"
import { useAutoSave } from "@/lib/autoSave"
import { usePolling } from "@/lib/usePolling"
import { AutoSaveStatus } from "@/components/AutoSaveStatus"
import { defaultShareTransfer, defaultTask, noStrmTasks, organizerRecordFetchLimit } from "./organizer/constants"
import { normalizeOrganizerConfig, normalizePublicHost } from "./organizer/config"
import type { LocalMetadataConfig, OrganizerConfig, OrganizerRecord, OrganizerTask, ShareTransferConfig } from "./organizer/types"
import ShareTransferDialog from "./organizer/ShareTransferDialog"
import TaskCard from "./organizer/TaskCard"
import MetadataSettingsDialog from "./organizer/MetadataSettingsDialog"
import RecordsPanel from "./organizer/RecordsPanel"
import ReorganizeDialog from "./organizer/ReorganizeDialog"

export default function OrganizerPage({ embedded = false }: { embedded?: boolean } = {}) {
  const [config, setConfig] = useState<OrganizerConfig | null>(null)
  const [loaded, setLoaded] = useState(false)
  const [metadataSettingsTask, setMetadataSettingsTask] = useState<number | null>(null)
  const [shareTransferDraft, setShareTransferDraft] = useState(defaultShareTransfer)
  const [running, setRunning] = useState(false)
  const [runningIndex, setRunningIndex] = useState<number | null>(null)
  const { toast } = useToast()
  const [records, setRecords] = useState<OrganizerRecord[]>([])
  const [recordsLoading, setRecordsLoading] = useState(false)
  const [reorganizeTarget, setReorganizeTarget] = useState<{ record: OrganizerRecord; records: OrganizerRecord[] } | null>(null)
  const strmTasks = useMemo(() => Array.isArray(config?.strm?.tasks) ? config.strm.tasks : noStrmTasks, [config])

  const showMsg = useCallback((type: "success" | "error", text: string) => {
    toast({ text, variant: type })
  }, [toast])

  useEffect(() => {
    let active = true
    apiFetch("/api/config")
      .then(async r => {
        const data = await r.json().catch(() => ({}))
        if (!r.ok || !data?.data) throw new Error(data?.error || "加载整理配置失败")
        return data
      })
      .then(data => {
        if (!active) return
        const raw = normalizeOrganizerConfig(data.data)
        setConfig(raw)
        setShareTransferDraft(raw.organizer.share_transfer)
        setLoaded(true)
      })
      .catch(err => {
        if (active) showMsg("error", getErrorMessage(err, "加载整理配置失败"))
      })
    return () => { active = false }
  }, [showMsg])

  const fetchRecords = useCallback(async () => {
    setRecordsLoading(true)
    try {
      const res = await apiFetch(`/api/organizer/records?page=1&limit=${organizerRecordFetchLimit}`)
      const data = await res.json()
      if (!res.ok) throw new Error(data.error)
      setRecords(Array.isArray(data.records) ? data.records : [])
    } catch (err: unknown) {
      showMsg("error", getErrorMessage(err))
    } finally {
      setRecordsLoading(false)
    }
  }, [showMsg])

  useEffect(() => {
    const start = setTimeout(() => fetchRecords(), 0)
    return () => clearTimeout(start)
  }, [fetchRecords])

  usePolling(
    () =>
      apiFetch("/api/tasks/organizer/status").then(r => r.json()).then(data => {
        setRunning(Boolean(data.running))
        setRunningIndex(data.running ? data.task_index : null)
      }),
    2500,
  )

  const updateTask = useCallback(<K extends keyof OrganizerTask,>(index: number, field: K, value: OrganizerTask[K]) => {
    setConfig(prev => {
      if (!prev) return prev
      const tasks = [...prev.organizer.tasks]
      tasks[index] = { ...tasks[index], [field]: value }
      return { ...prev, organizer: { ...prev.organizer, tasks } }
    })
  }, [])

  const updateTaskFields = useCallback((index: number, values: Partial<OrganizerTask>) => {
    setConfig(prev => {
      if (!prev) return prev
      const tasks = [...prev.organizer.tasks]
      tasks[index] = { ...tasks[index], ...values }
      return { ...prev, organizer: { ...prev.organizer, tasks } }
    })
  }, [])

  const updateTaskMetadata = useCallback(<K extends keyof LocalMetadataConfig,>(index: number, field: K, value: LocalMetadataConfig[K]) => {
    setConfig(prev => {
      if (!prev) return prev
      const tasks = [...prev.organizer.tasks]
      tasks[index] = {
        ...tasks[index],
        metadata: { ...defaultTask.metadata, ...tasks[index].metadata, [field]: value },
      }
      return { ...prev, organizer: { ...prev.organizer, tasks } }
    })
  }, [])

  const closeMetadataSettings = useCallback(() => setMetadataSettingsTask(null), [])

  const updateShareTransfer = <K extends keyof ShareTransferConfig>(field: K, value: ShareTransferConfig[K]) => {
    setShareTransferDraft(prev => ({ ...defaultShareTransfer, ...prev, [field]: value }))
  }

  const addTask = useCallback(() => {
    setConfig(prev => prev && ({
      ...prev,
      organizer: { ...prev.organizer, tasks: [...prev.organizer.tasks, { ...defaultTask, name: `整理任务 #${prev.organizer.tasks.length + 1}` }] },
    }))
  }, [])

  const removeTask = useCallback((index: number) => {
    setConfig(prev => prev && ({
      ...prev,
      organizer: { ...prev.organizer, tasks: prev.organizer.tasks.filter((_: OrganizerTask, i: number) => i !== index) },
    }))
  }, [])

  const persistConfig = async (draft: { config: OrganizerConfig; shareTransferDraft: ShareTransferConfig }) => {
    const nextConfig = {
      ...draft.config,
      organizer: {
        ...draft.config.organizer,
        share_transfer: { ...defaultShareTransfer, ...draft.shareTransferDraft },
      },
    }
    const res = await apiFetch("/api/config", {
      method: "PUT",
      body: JSON.stringify({ data: nextConfig }),
    })
    const data = await res.json()
    if (!res.ok) throw new Error(data.error)
    if (data.reload_error) showMsg("error", `配置已保存，但热加载失败: ${data.reload_error}`)
  }

  const autoSaveValue = useMemo(() => config ? { config, shareTransferDraft } : null, [config, shareTransferDraft])
  const autoSaveStatus = useAutoSave(autoSaveValue, async value => {
    if (value) await persistConfig(value)
  }, {
    enabled: loaded,
    onError: err => showMsg("error", getErrorMessage(err)),
  })

  const runTask = useCallback(async (index: number) => {
    try {
      const res = await apiFetch(`/api/tasks/organizer/${index}/run`, { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error)
      showMsg("success", data.message)
      setRunning(true)
      setRunningIndex(index)
      setTimeout(fetchRecords, 1200)
    } catch (err: unknown) {
      showMsg("error", getErrorMessage(err))
    }
  }, [fetchRecords, showMsg])

  const openReorganize = useCallback((record: OrganizerRecord, batch: OrganizerRecord[] = [record]) => {
    setReorganizeTarget({ record, records: batch })
  }, [])

  const closeReorganize = useCallback(() => {
    setReorganizeTarget(null)
  }, [])

  const cancelTask = useCallback(async () => {
    try {
      const res = await apiFetch("/api/tasks/organizer/cancel", { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error)
      showMsg("success", data.message)
      setRunning(false)
      setRunningIndex(null)
    } catch (err: unknown) {
      showMsg("error", getErrorMessage(err))
    }
  }, [showMsg])

  if (!config) {
    return <div className="h-48 rounded-lg bg-muted animate-pulse" />
  }

  const tasks: OrganizerTask[] = config.organizer.tasks
  const shareTransfer = { ...defaultShareTransfer, ...shareTransferDraft }
  const webhookKey = config.system?.webhook_api_key
  const encodedKey = webhookKey ? encodeURIComponent(webhookKey) : "<外部接口 API Key>"
  const publicHost = normalizePublicHost(config.system?.public_host ?? "")
  const apiPath = `${publicHost || ""}/api/share-transfer?key=${encodedKey}&link=<分享链接>`
  const folderBrowseDisabledReason = hasActiveCloudStorage(config) ? "" : "未配置可用的 115 Cookie 账号或 WebDAV / OpenList 存储，无法浏览云端目录；你仍可手动输入路径。"
  const shareFolderBrowseDisabledReason = hasActive115Cookie(config) ? "" : "未配置可用的 115 Cookie 账号，无法浏览目录；你仍可手动输入路径。"
  const driverOptions = listCloudDriverOptions(config)

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        {embedded ? (
          <div className="flex items-center gap-2.5">
            <h3 className="text-[15px] font-semibold tracking-tight text-foreground">整理任务</h3>
            <span className="rounded-full bg-secondary px-2 py-0.5 text-[11px] font-medium text-muted-foreground tabular-nums">
              {tasks.length} 项
            </span>
          </div>
        ) : (
          <div>
            <h2 className="text-lg font-semibold tracking-tight text-foreground">识别整理</h2>
          </div>
        )}
        <div className="flex flex-wrap items-center gap-2">
          <AutoSaveStatus status={autoSaveStatus} />
          <ShareTransferDialog
            shareTransfer={shareTransfer}
            onUpdateShareTransfer={updateShareTransfer}
            apiPath={apiPath}
            folderBrowseDisabledReason={shareFolderBrowseDisabledReason}
            showMsg={showMsg}
          />
          <Button size="xs" variant="outline" onClick={addTask}><Plus className="h-3.5 w-3.5" />新增任务</Button>
        </div>
      </div>

      <div className="space-y-4">
        {tasks.map((task, i) => (
          <TaskCard
            key={i}
            index={i}
            task={task}
            driverOptions={driverOptions}
            strmTasks={strmTasks}
            folderBrowseDisabledReason={folderBrowseDisabledReason}
            running={running}
            runningIndex={runningIndex}
            onUpdateTask={updateTask}
            onUpdateTaskFields={updateTaskFields}
            onUpdateTaskMetadata={updateTaskMetadata}
            onRunTask={runTask}
            onCancelTask={cancelTask}
            onRemoveTask={removeTask}
            onOpenMetadataSettings={setMetadataSettingsTask}
          />
        ))}
      </div>

      <MetadataSettingsDialog
        taskIndex={metadataSettingsTask}
        tasks={tasks}
        onUpdateTaskMetadata={updateTaskMetadata}
        onClose={closeMetadataSettings}
      />

      <RecordsPanel
        records={records}
        recordsLoading={recordsLoading}
        onRefresh={fetchRecords}
        onReorganize={openReorganize}
      />

      {reorganizeTarget && (
        <ReorganizeDialog
          target={reorganizeTarget}
          onClose={closeReorganize}
          onSubmitted={fetchRecords}
          showMsg={showMsg}
        />
      )}
    </div>
  )
}
