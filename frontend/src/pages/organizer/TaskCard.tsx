/**
 * 单个整理任务卡片（启用开关、整理类型、来源/目标目录、命名规则、定时、STRM、元数据刮削）。
 *
 * 拆分自 `Organizer.tsx`：卡片内除弹窗开关外没有自己的 state，全部编辑都通过 onUpdate* 回调写回
 * 页面 config，因此这里用 memo 包裹——只有本卡片的 task 对象、strmTasks、运行状态或回调变化时才重渲染，
 * 输入其它卡片/其它面板的字段不会再带动整排卡片重渲染。标记、类名、disabled 条件与文案保持原样。
 *
 * 运行相关：原来 runTask 从 config 里按 index 取任务判断云端会员限制，这里由页面把当前 task 传入
 * `onRunTask(index, task)`（仍是点击瞬间 config 里的同一个对象），会员限制结果用 cloudOrganizerLocked 传入。
 */
import { memo } from "react"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { SegmentedControl } from "@/components/ui/segmented-control"
import { Switch } from "@/components/ui/switch"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Clock, Play, Settings, Square, Trash2 } from "lucide-react"
import SchedulePicker from "@/components/SchedulePicker"
import RemoteFolderPicker from "@/components/RemoteFolderPicker"
import EditableName from "./EditableName"
import NamingRuleBuilder from "./NamingRuleBuilder"
import type { CloudDriverOption } from "@/lib/config"
import type { LocalMetadataConfig, OrganizerStrmTask, OrganizerTask } from "./types"

type TaskCardProps = {
  /** 任务在 config.organizer.tasks 中的下标（沿用原 map 的 index） */
  index: number
  task: OrganizerTask
  /** 可选云存储驱动列表 */
  driverOptions: CloudDriverOption[]
  /** 原页面里的 const strmTasks */
  strmTasks: OrganizerStrmTask[]
  /** 原页面里的 const folderBrowseDisabledReason */
  folderBrowseDisabledReason: string
  /** 是否有任务正在运行（原 running） */
  running: boolean
  /** 正在运行的任务下标（原 runningIndex） */
  runningIndex: number | null
  /** 原 updateTask */
  onUpdateTask: <K extends keyof OrganizerTask>(index: number, field: K, value: OrganizerTask[K]) => void
  /** 原 updateTaskFields */
  onUpdateTaskFields: (index: number, values: Partial<OrganizerTask>) => void
  /** 原 updateTaskMetadata */
  onUpdateTaskMetadata: <K extends keyof LocalMetadataConfig>(index: number, field: K, value: LocalMetadataConfig[K]) => void
  /** 原 runTask(i) */
  onRunTask: (index: number) => void
  /** 原 cancelTask */
  onCancelTask: () => void
  /** 原 removeTask(i) */
  onRemoveTask: (index: number) => void
  /** 原 setMetadataSettingsTask(i) */
  onOpenMetadataSettings: (index: number) => void
}

const TaskCard = memo(function TaskCard({
  index,
  task,
  driverOptions,
  strmTasks,
  folderBrowseDisabledReason,
  running,
  runningIndex,
  onUpdateTask,
  onUpdateTaskFields,
  onUpdateTaskMetadata,
  onRunTask,
  onCancelTask,
  onRemoveTask,
  onOpenMetadataSettings,
}: TaskCardProps) {
  return (
<Card className="bg-card">
      <CardHeader className="flex flex-row flex-wrap items-center justify-between gap-2 sm:gap-3">
        <div className="flex min-w-0 flex-1 flex-wrap items-center gap-2 sm:gap-3">
          <CardTitle className="truncate text-base">{task.name || `整理任务 #${index + 1}`}</CardTitle>
          <EditableName value={task.name} onSave={(name) => onUpdateTask(index, "name", name)} />
          <label className="flex items-center gap-1.5 whitespace-nowrap text-xs cursor-pointer"><Switch checked={task.enabled} onCheckedChange={v => onUpdateTask(index, "enabled", v)} />启用</label>
        </div>
        <div className="flex shrink-0 gap-2">
          {running && runningIndex === index ? (
            <Button size="icon-sm" variant="outline" onClick={onCancelTask} title="停止任务" className="bg-card hover:bg-[var(--color-surface-hover)]">
              <Square className="h-4 w-4 text-destructive" />
            </Button>
          ) : (
            <Button size="icon-sm" variant="outline" onClick={() => onRunTask(index)} disabled={running} className="bg-card hover:bg-[var(--color-surface-hover)]">
              <Play className="h-4 w-4" />
            </Button>
          )}
          <Button size="icon-sm" variant="ghost" onClick={() => onRemoveTask(index)}><Trash2 className="h-4 w-4" /></Button>
        </div>
      </CardHeader>
      <CardContent className="space-y-4">
        <div className="flex flex-wrap items-center gap-3">
          <div className="flex items-center gap-2">
            <span className="text-xs text-muted-foreground whitespace-nowrap">整理类型</span>
            <SegmentedControl
              value={task.task_type}
              options={[
                { value: "cloud", label: "云端整理" },
                { value: "local", label: "本地整理" },
              ]}
              onChange={value => onUpdateTask(index, "task_type", value)}
            />
          </div>
          {task.task_type !== "local" && (
            <div className="flex w-full min-w-0 items-center gap-2 sm:w-auto">
              <span className="text-xs text-muted-foreground whitespace-nowrap">云存储源</span>
              <Select
                value={task.driver_name?.trim() ? task.driver_name : "__default__"}
                onValueChange={v => onUpdateTask(index, "driver_name", v === "__default__" ? "" : v)}
              >
                <SelectTrigger className="h-8 sm:h-7 text-xs flex-1 sm:w-[210px] sm:flex-initial">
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
          )}
          {task.task_type === "local" && (
            <div className="flex items-center gap-2">
              <span className="text-xs text-muted-foreground whitespace-nowrap">整理方式</span>
              <Select value={task.local_mode || "copy"} onValueChange={v => onUpdateTask(index, "local_mode", v)}>
                <SelectTrigger className="h-7 text-xs w-[110px]">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="move">移动</SelectItem>
                  <SelectItem value="hardlink">硬链接</SelectItem>
                  <SelectItem value="copy">复制</SelectItem>
                </SelectContent>
              </Select>
            </div>
          )}
        </div>
        <div className="grid grid-cols-1 gap-4 md:grid-cols-2">
          <div className="space-y-2">
            <Label>{task.task_type === "local" ? "本地来源目录" : "来源目录"}</Label>
            {task.task_type === "local" ? (
              <Input value={task.source_path} onChange={e => onUpdateTask(index, "source_path", e.target.value)} placeholder="例: /Users/xxx/video" />
            ) : (
              <RemoteFolderPicker
                value={task.source_path}
                driverName={task.driver_name || ""}
                placeholder="从云端根目录选择"
                browseDisabledReason={folderBrowseDisabledReason}
                onChange={path => onUpdateTask(index, "source_path", path)}
              />
            )}
          </div>
          <div className="space-y-2">
            <Label>最小视频体积 MB</Label>
            <Input type="number" value={task.min_video_size_mb} onChange={e => onUpdateTask(index, "min_video_size_mb", Number(e.target.value))} />
          </div>
          <div className="space-y-2">
            <Label>{task.task_type === "local" ? "本地电影目标目录" : "电影目标目录"}</Label>
            {task.task_type === "local" ? (
              <Input value={task.movie_dest_path} onChange={e => onUpdateTask(index, "movie_dest_path", e.target.value)} placeholder="例: /Users/xxx/movies" />
            ) : (
              <RemoteFolderPicker
                value={task.movie_dest_path}
                driverName={task.driver_name || ""}
                placeholder="从云端根目录选择"
                browseDisabledReason={folderBrowseDisabledReason}
                onChange={path => onUpdateTask(index, "movie_dest_path", path)}
              />
            )}
          </div>
          <div className="space-y-2">
            <Label>{task.task_type === "local" ? "本地剧集目标目录" : "剧集目标目录"}</Label>
            {task.task_type === "local" ? (
              <Input value={task.tv_dest_path} onChange={e => onUpdateTask(index, "tv_dest_path", e.target.value)} placeholder="例: /Users/xxx/tv" />
            ) : (
              <RemoteFolderPicker
                value={task.tv_dest_path}
                driverName={task.driver_name || ""}
                placeholder="从云端根目录选择"
                browseDisabledReason={folderBrowseDisabledReason}
                onChange={path => onUpdateTask(index, "tv_dest_path", path)}
              />
            )}
          </div>
        </div>
        <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
          <NamingRuleBuilder
            title="电影命名规则"
            kind="movie"
            value={task.movie_naming_fields}
            onChange={fields => onUpdateTask(index, "movie_naming_fields", fields)}
          />
          <NamingRuleBuilder
            title="剧集命名规则"
            kind="tv"
            value={task.tv_naming_fields}
            onChange={fields => onUpdateTask(index, "tv_naming_fields", fields)}
          />
        </div>
        <div className="flex items-center gap-4 flex-wrap">
          <label className="flex items-center gap-2 text-sm whitespace-nowrap">
            <Switch
              checked={task.schedule}
              onCheckedChange={v => onUpdateTask(index, "schedule", v)}
            />
            <Clock className="h-3.5 w-3.5 text-muted-foreground" />
            定时执行
          </label>
          <label className="flex items-center gap-2 text-sm whitespace-nowrap">
            <Switch checked={task.dry_run} onCheckedChange={v => onUpdateTask(index, "dry_run", v)} />
            演练模式
          </label>
          {task.task_type === "local" && (
            <div className="flex items-center gap-2">
              <label className="flex items-center gap-2 text-sm whitespace-nowrap">
                <Switch
                  checked={Boolean(task.metadata?.enabled)}
                  onCheckedChange={v => onUpdateTaskMetadata(index, "enabled", v)}
                />
                元数据刮削
              </label>
              <Button
                type="button"
                size="icon-sm"
                variant="outline"
                title="元数据刮削设置"
                onClick={() => onOpenMetadataSettings(index)}
                className="bg-card hover:bg-[var(--color-surface-hover)]"
              >
                <Settings className="h-3.5 w-3.5" />
              </Button>
            </div>
          )}
          {task.task_type === "cloud" && (
          <div className="flex w-full min-w-0 flex-none flex-col items-stretch gap-2 sm:w-auto sm:flex-1 sm:flex-row sm:items-center">
            <label className="flex items-center gap-2 text-sm whitespace-nowrap shrink-0">
              <Switch
                checked={task.auto_generate_strm}
                onCheckedChange={v => onUpdateTaskFields(index, {
                  auto_generate_strm: v,
                  strm_task_index: v && task.strm_task_index < 0 && strmTasks.length > 0 ? 0 : task.strm_task_index,
                })}
              />
              自动生成 STRM
            </label>
            <div className="min-w-0 flex-1">
              <Select
                value={task.strm_task_index >= 0 ? String(task.strm_task_index) : "none"}
                onValueChange={v => onUpdateTask(index, "strm_task_index", v === "none" ? -1 : Number(v))}
                disabled={!task.auto_generate_strm || strmTasks.length === 0}
              >
                <SelectTrigger className="min-w-0 overflow-hidden whitespace-nowrap">
                  <SelectValue className="min-w-0 truncate" placeholder="选择 STRM 任务" />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="none">不选择</SelectItem>
                  {strmTasks.map((strmTask, index) => (
                    <SelectItem key={index} value={String(index)}>
                      {strmTask.name || `STRM任务 #${index + 1}`}
                      {strmTask.enabled === false ? "（未启用）" : ""}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          </div>
          )}
        </div>
        {task.schedule && (
          <div className="mt-2">
            <SchedulePicker
              schedule={task.schedule}
              cronExpr={task.cron_expr}
              onScheduleChange={v => onUpdateTask(index, "schedule", v)}
              onCronExprChange={v => onUpdateTask(index, "cron_expr", v)}
              noHeader
            />
          </div>
        )}
      </CardContent>
    </Card>
  )
})

export default TaskCard
