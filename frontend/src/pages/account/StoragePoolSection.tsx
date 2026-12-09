import { useState } from "react"
import { Cloud, CheckCircle2, Loader2, Plus, PlugZap, Trash2 } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Switch } from "@/components/ui/switch"
import { defaultStorageEntry, getErrorMessage, type StorageEntry, type StorageStreamMode, type StorageType } from "@/lib/config"
import { apiFetch } from "@/lib/utils"

interface StoragePoolSectionProps {
  storages: StorageEntry[]
  onChange: (next: StorageEntry[]) => void
  onNotify: (type: "success" | "error", text: string) => void
}

export default function StoragePoolSection({ storages, onChange, onNotify }: StoragePoolSectionProps) {
  const [testingIndex, setTestingIndex] = useState<number | null>(null)
  const [testResults, setTestResults] = useState<Record<number, { ok: boolean; message: string }>>({})

  const addStorage = (type: StorageType) => {
    const sameTypeCount = storages.filter(item => item.type === type).length + 1
    const next: StorageEntry = {
      ...defaultStorageEntry,
      type,
      name: `${type}-${sameTypeCount}`,
      stream_mode: type === "webdav" ? "auto" : "auto",
    }
    onChange([...storages, next])
  }

  const updateField = <K extends keyof StorageEntry>(index: number, field: K, value: StorageEntry[K]) => {
    const next = storages.map((item, idx) => (idx === index ? { ...item, [field]: value } : item))
    onChange(next)
    setTestResults(prev => {
      if (!(index in prev)) return prev
      const copy = { ...prev }
      delete copy[index]
      return copy
    })
  }

  const removeStorage = (index: number) => {
    onChange(storages.filter((_, idx) => idx !== index))
    setTestResults({})
  }

  const testStorage = async (index: number) => {
    const entry = storages[index]
    if (!entry) return
    if (!entry.base_url.trim()) {
      onNotify("error", "请先填写服务地址 Base URL")
      return
    }
    setTestingIndex(index)
    try {
      const res = await apiFetch("/api/storages/test", {
        method: "POST",
        body: JSON.stringify(entry),
      })
      const data = await res.json()
      if (!res.ok) {
        throw new Error(data.error || "连接测试失败")
      }
      const msg = `连接成功 · 根目录共 ${data.root_entries ?? 0} 项`
      setTestResults(prev => ({ ...prev, [index]: { ok: true, message: msg } }))
      onNotify("success", `${entry.name || entry.type} ${msg}`)
    } catch (err: unknown) {
      const msg = getErrorMessage(err, "连接测试失败")
      setTestResults(prev => ({ ...prev, [index]: { ok: false, message: msg } }))
      onNotify("error", msg)
    } finally {
      setTestingIndex(null)
    }
  }

  return (
    <section className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-sm font-medium text-foreground">WebDAV / OpenList 云存储</h2>
          <p className="text-xs text-muted-foreground">
            支持任意 WebDAV 服务与 OpenList / AList v3 网盘聚合；STRM 始终生成云端网盘 302/代理播放地址
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <Button variant="outline" size="xs" onClick={() => addStorage("webdav")} className="bg-card hover:bg-[var(--color-surface-hover)]">
            <Plus className="h-3.5 w-3.5" />
            添加 WebDAV
          </Button>
          <Button variant="outline" size="xs" onClick={() => addStorage("openlist")} className="bg-card hover:bg-[var(--color-surface-hover)]">
            <Plus className="h-3.5 w-3.5" />
            添加 OpenList
          </Button>
        </div>
      </div>

      {storages.length === 0 ? (
        <div className="space-y-3 rounded-md border border-dashed border-border bg-card/40 p-6 text-center">
          <Cloud className="mx-auto h-6 w-6 text-muted-foreground/70" />
          <div className="space-y-1">
            <p className="text-xs font-medium text-foreground">暂未配置 WebDAV 或 OpenList 存储</p>
            <p className="text-xs text-muted-foreground">添加后可直接用于 STRM 生成、识别整理、文件管理以及 Emby 播放直连/代理</p>
          </div>
          <div className="flex justify-center gap-2">
            <Button variant="outline" size="xs" onClick={() => addStorage("openlist")}>
              <Plus className="h-3.5 w-3.5" />添加 OpenList
            </Button>
            <Button variant="outline" size="xs" onClick={() => addStorage("webdav")}>
              <Plus className="h-3.5 w-3.5" />添加 WebDAV
            </Button>
          </div>
        </div>
      ) : (
        <div className="space-y-3">
          {storages.map((entry, index) => {
            const testResult = testResults[index]
            const isTesting = testingIndex === index
            return (
              <Card key={index} className="bg-card">
                <CardHeader className="flex flex-row flex-wrap items-center justify-between gap-3 pb-3">
                  <div className="flex flex-wrap items-center gap-2.5">
                    <CardTitle className="text-sm font-medium">{entry.name || `云存储 #${index + 1}`}</CardTitle>
                    <Badge variant="outline" className="font-mono text-[10px] uppercase">
                      {entry.type === "openlist" ? "OpenList" : "WebDAV"}
                    </Badge>
                    <label className="flex items-center gap-1.5 text-xs cursor-pointer">
                      <Switch checked={entry.enabled} onCheckedChange={v => updateField(index, "enabled", v)} />
                      启用
                    </label>
                    {testResult && (
                      <span className={`inline-flex items-center gap-1 text-xs ${testResult.ok ? "text-emerald-500" : "text-destructive"}`}>
                        {testResult.ok && <CheckCircle2 className="h-3.5 w-3.5" />}
                        {testResult.message}
                      </span>
                    )}
                  </div>
                  <div className="flex items-center gap-2">
                    <Button
                      variant="outline"
                      size="xs"
                      disabled={isTesting}
                      onClick={() => testStorage(index)}
                      className="bg-card hover:bg-[var(--color-surface-hover)]"
                    >
                      {isTesting ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <PlugZap className="h-3.5 w-3.5" />}
                      测试连接
                    </Button>
                    <Button variant="ghost" size="icon-sm" onClick={() => removeStorage(index)} title="删除该存储">
                      <Trash2 className="h-3.5 w-3.5 text-destructive" />
                    </Button>
                  </div>
                </CardHeader>

                <CardContent className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
                  <div className="space-y-1.5">
                    <Label className="text-xs">存储名称（唯一标识）</Label>
                    <Input
                      value={entry.name}
                      onChange={e => updateField(index, "name", e.target.value)}
                      placeholder="例如：openlist-quark / my-webdav"
                    />
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">存储类型</Label>
                    <Select
                      value={entry.type}
                      onValueChange={v => updateField(index, "type", v as StorageType)}
                    >
                      <SelectTrigger><SelectValue /></SelectTrigger>
                      <SelectContent>
                        <SelectItem value="openlist">OpenList / AList v3</SelectItem>
                        <SelectItem value="webdav">WebDAV</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">播放模式</Label>
                    <Select
                      value={entry.stream_mode || "auto"}
                      onValueChange={v => updateField(index, "stream_mode", v as StorageStreamMode)}
                    >
                      <SelectTrigger><SelectValue /></SelectTrigger>
                      <SelectContent>
                        <SelectItem value="auto">自动判断（推荐）</SelectItem>
                        <SelectItem value="redirect">302 重定向直连</SelectItem>
                        <SelectItem value="proxy">Hexgate 服务端代理</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>

                  <div className="space-y-1.5 sm:col-span-2">
                    <Label className="text-xs">服务地址 Base URL</Label>
                    <Input
                      value={entry.base_url}
                      onChange={e => updateField(index, "base_url", e.target.value)}
                      placeholder={entry.type === "openlist" ? "http://127.0.0.1:5244" : "https://dav.example.com/dav"}
                    />
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">远程根路径 Root Path</Label>
                    <Input
                      value={entry.root_path}
                      onChange={e => updateField(index, "root_path", e.target.value)}
                      placeholder="/"
                    />
                  </div>

                  <div className="space-y-1.5">
                    <Label className="text-xs">用户名{entry.type === "openlist" ? "（若用 Token 可留空）" : ""}</Label>
                    <Input
                      value={entry.username}
                      onChange={e => updateField(index, "username", e.target.value)}
                      placeholder="username"
                      autoComplete="off"
                    />
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">密码</Label>
                    <Input
                      type="password"
                      value={entry.password}
                      onChange={e => updateField(index, "password", e.target.value)}
                      placeholder="••••••••"
                      autoComplete="new-password"
                    />
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">{entry.type === "openlist" ? "API Token（优先于账密）" : "Bearer Token（可选）"}</Label>
                    <Input
                      type="password"
                      value={entry.token}
                      onChange={e => updateField(index, "token", e.target.value)}
                      placeholder="可选静态令牌"
                      autoComplete="off"
                    />
                  </div>

                  <div className="flex items-center justify-between gap-2 sm:col-span-2 lg:col-span-3 pt-1">
                    <p className="text-[11px] text-muted-foreground">
                      {entry.type === "webdav"
                        ? "WebDAV 含认证请求头时自动模式会走代理播放，避免凭据泄露在 302 跳转链接中。"
                        : "OpenList 获取网盘直链无特殊请求头时自动走 302 直连；带防盗链请求头时走代理。"}
                    </p>
                    <label className="flex items-center gap-1.5 text-xs whitespace-nowrap cursor-pointer">
                      <Switch
                        checked={entry.insecure_tls}
                        onCheckedChange={v => updateField(index, "insecure_tls", v)}
                      />
                      跳过 TLS 证书校验
                    </label>
                  </div>
                </CardContent>
              </Card>
            )
          })}
        </div>
      )}
    </section>
  )
}
