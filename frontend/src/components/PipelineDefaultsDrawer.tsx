import { useEffect, useState } from "react"
import { Loader2 } from "lucide-react"
import SlidePanel from "@/components/SlidePanel"
import RemoteFolderPicker from "@/components/RemoteFolderPicker"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { AdvancedSection } from "@/components/ui/advanced-section"
import { useToast } from "@/lib/toast"
import { apiFetch } from "@/lib/utils"
import {
  type ConfigData,
  type ConfigValue,
  defaultConfig,
  getErrorMessage,
  hasActiveCloudStorage,
  mergeDefaults,
  updateConfigByPath,
} from "@/lib/config"

type PipelineDefaultsDrawerProps = {
  open: boolean
  onClose: () => void
}

export default function PipelineDefaultsDrawer({ open, onClose }: PipelineDefaultsDrawerProps) {
  const { toast } = useToast()
  const [config, setConfig] = useState<ConfigData>(defaultConfig)
  const [loading, setLoading] = useState(false)
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    if (!open) return
    let active = true
    setLoading(true)
    apiFetch("/api/config")
      .then(async r => {
        const data = await r.json().catch(() => ({}))
        if (!r.ok || !data?.data) throw new Error(data?.error || "加载管线规则失败")
        return mergeDefaults(data.data)
      })
      .then(merged => {
        if (active) setConfig(merged)
      })
      .catch(err => {
        if (active) toast({ text: getErrorMessage(err, "加载管线规则失败"), variant: "error" })
      })
      .finally(() => {
        if (active) setLoading(false)
      })
    return () => { active = false }
  }, [open, toast])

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

  const handleSave = async () => {
    setSaving(true)
    try {
      const res = await apiFetch("/api/config", {
        method: "PUT",
        body: JSON.stringify({ data: config }),
      })
      const data = await res.json().catch(() => ({}))
      if (!res.ok) throw new Error(data.error || "保存失败")
      toast({ text: "管线全局规则已保存", variant: "success" })
      onClose()
    } catch (err) {
      toast({ text: getErrorMessage(err, "保存管线规则失败"), variant: "error" })
    } finally {
      setSaving(false)
    }
  }

  const folderBrowseDisabledReason = hasActiveCloudStorage(config)
    ? ""
    : "未配置可用的 115 Cookie 或 WebDAV / OpenList 存储，仍可手动输入路径。"

  return (
    <SlidePanel
      open={open}
      onClose={onClose}
      title="管线全局默认规则"
      description="STRM 默认参数与 115 分享转存默认策略"
      width="520px"
    >
      {loading ? (
        <div className="flex items-center justify-center py-12 text-xs text-muted-foreground">
          <Loader2 className="mr-2 h-4 w-4 animate-spin" />
          加载中...
        </div>
      ) : (
        <div className="space-y-5">
          <section className="space-y-3">
            <div className="text-xs font-semibold text-muted-foreground">STRM 全局参数</div>
            <div className="grid gap-3.5 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label>默认输出目录</Label>
                <Input
                  value={config.strm.output_dir}
                  onChange={e => updateConfig(["strm", "output_dir"], e.target.value)}
                  placeholder="/strm"
                  className="font-mono"
                />
              </div>
              <div className="space-y-1.5">
                <Label>云端扫描延迟 (ms)</Label>
                <Input
                  type="number"
                  min={0}
                  value={config.strm.api_delay_ms}
                  onChange={e => updateConfig(["strm", "api_delay_ms"], Math.max(0, Number(e.target.value) || 0))}
                />
              </div>
            </div>

            <AdvancedSection
              title="扩展名白名单"
              summary={`视频 ${config.strm.strm_exts.length} 种 · 元数据 ${config.strm.metadata_exts.length} 种`}
              contentClassName="space-y-3"
            >
              <div className="space-y-1.5">
                <Label>视频与音频扩展名</Label>
                <Input
                  value={config.strm.strm_exts.join(", ")}
                  onChange={e => updateExtList("strm_exts", e.target.value)}
                  placeholder=".mkv, .mp4, .avi, .iso"
                  className="font-mono text-xs"
                />
              </div>
              <div className="space-y-1.5">
                <Label>元数据扩展名</Label>
                <Input
                  value={config.strm.metadata_exts.join(", ")}
                  onChange={e => updateExtList("metadata_exts", e.target.value)}
                  placeholder=".ass, .srt, .nfo, .jpg, .png"
                  className="font-mono text-xs"
                />
              </div>
            </AdvancedSection>
          </section>

          <section className="space-y-3">
            <div className="text-xs font-semibold text-muted-foreground">115 分享链接转存策略</div>
            <div className="hg-inset-group divide-y divide-border">
              <label className="flex cursor-pointer items-center justify-between gap-4 p-3.5 text-sm">
                <div>
                  <div className="font-medium text-foreground">启用分享转存自动化</div>
                  <div className="text-xs text-muted-foreground">支持通过整理页或外部接口自动转存 115 分享链接</div>
                </div>
                <Switch
                  checked={config.organizer.share_transfer.enabled}
                  onCheckedChange={v => updateConfig(["organizer", "share_transfer", "enabled"], v)}
                />
              </label>
              {config.organizer.share_transfer.enabled && (
                <>
                  <div className="space-y-1.5 p-3.5">
                    <Label>默认转存目标目录</Label>
                    <RemoteFolderPicker
                      value={config.organizer.share_transfer.save_path}
                      placeholder="/待整理"
                      browseDisabledReason={folderBrowseDisabledReason}
                      onChange={path => updateConfig(["organizer", "share_transfer", "save_path"], path)}
                    />
                  </div>
                  <label className="flex cursor-pointer items-center justify-between gap-4 p-3.5 text-sm">
                    <span>转存后自动识别整理</span>
                    <Switch
                      checked={config.organizer.share_transfer.auto_organize}
                      onCheckedChange={v => updateConfig(["organizer", "share_transfer", "auto_organize"], v)}
                    />
                  </label>
                  <label className="flex cursor-pointer items-center justify-between gap-4 p-3.5 text-sm">
                    <span>整理后自动生成 STRM</span>
                    <Switch
                      checked={config.organizer.share_transfer.auto_generate_strm}
                      onCheckedChange={v => updateConfig(["organizer", "share_transfer", "auto_generate_strm"], v)}
                    />
                  </label>
                </>
              )}
            </div>
          </section>

          <div className="flex items-center justify-end gap-2 border-t border-border pt-4">
            <Button type="button" variant="outline" size="sm" onClick={onClose}>
              取消
            </Button>
            <Button type="button" size="sm" onClick={handleSave} disabled={saving}>
              {saving && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
              保存规则
            </Button>
          </div>
        </div>
      )}
    </SlidePanel>
  )
}
