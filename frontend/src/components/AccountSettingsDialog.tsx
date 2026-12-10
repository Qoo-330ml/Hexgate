import { useCallback, useEffect, useMemo, useRef, useState } from "react"
import { Monitor, Moon, Sun, Upload, X } from "lucide-react"
import { AlertBanner } from "@/components/ui/alert-banner"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { apiFetch, applyTheme, cn } from "@/lib/utils"
import { CURRENT_VERSION, visibleVersionHistory } from "@/lib/version"
import { getErrorMessage, normalizeTheme, type ProfileData, type ThemeMode } from "@/lib/config"
import { notifyUiThemeChanged } from "@/lib/theme"
import { useAutoSave } from "@/lib/autoSave"
import { AutoSaveStatus } from "@/components/AutoSaveStatus"

export type AccountSettingsTab = "personalization" | "profile" | "about"

type AccountSettingsDialogProps = {
  open: boolean
  initialTab: AccountSettingsTab
  onOpenChange: (open: boolean) => void
  onProfileSaved?: () => void
}

type AdminData = {
  user: string
  password: string
}

const defaultProfile: ProfileData = {
  display_name: "admin",
  email: "",
  avatar_url: "/avater.jpg",
  theme: "dark",
  ui_theme: "default",
}

const defaultAdmin: AdminData = {
  user: "admin",
  password: "",
}

const maxAvatarFileSize = 5 * 1024 * 1024

const tabs: Array<{ id: AccountSettingsTab; label: string }> = [
  { id: "personalization", label: "外观" },
  { id: "profile", label: "管理员资料" },
  { id: "about", label: "关于" },
]

const themeOptions: Array<{ value: ThemeMode; label: string; desc: string; icon: typeof Moon }> = [
  { value: "dark", label: "深色", desc: "默认黑曜石控制台", icon: Moon },
  { value: "light", label: "浅色", desc: "极简建筑白底", icon: Sun },
  { value: "system", label: "跟随系统", desc: "随操作系统切换", icon: Monitor },
]

function mergeProfile(data?: Partial<ProfileData>): ProfileData {
  return {
    display_name: data?.display_name || defaultProfile.display_name,
    email: data?.email ?? defaultProfile.email,
    avatar_url: data?.avatar_url || defaultProfile.avatar_url,
    theme: normalizeTheme(data?.theme),
    ui_theme: "default",
  }
}

export default function AccountSettingsDialog({
  open,
  initialTab,
  onOpenChange,
  onProfileSaved,
}: AccountSettingsDialogProps) {
  const [activeTab, setActiveTab] = useState<AccountSettingsTab>(initialTab)
  const [profile, setProfile] = useState<ProfileData>(defaultProfile)
  const [admin, setAdmin] = useState<AdminData>(defaultAdmin)
  const [loading, setLoading] = useState(false)
  const [loaded, setLoaded] = useState(false)
  const [message, setMessage] = useState<{ type: "success" | "error"; text: string } | null>(null)
  const fileInputRef = useRef<HTMLInputElement>(null)

  useEffect(() => {
    if (open) setActiveTab(initialTab)
  }, [initialTab, open])

  const savePayload = useMemo(() => ({ profile, admin }), [admin, profile])

  const persistProfile = useCallback(async (payload: { profile: ProfileData; admin: AdminData }) => {
    const res = await apiFetch("/api/profile", {
      method: "PUT",
      body: JSON.stringify({
        data: {
          display_name: payload.profile.display_name.trim() || "admin",
          email: payload.profile.email.trim(),
          avatar_url: payload.profile.avatar_url,
          theme: payload.profile.theme,
          ui_theme: "default",
        },
        admin: {
          user: payload.admin.user.trim() || "admin",
          password: payload.admin.password,
        },
      }),
    })
    const data = await res.json().catch(() => ({}))
    if (!res.ok) throw new Error(data.error || "保存失败")
    applyTheme(payload.profile.theme)
    notifyUiThemeChanged()
    window.dispatchEvent(new Event("hexgate:profile-updated"))
    onProfileSaved?.()
  }, [onProfileSaved])

  const [seedTick, setSeedTick] = useState(0)
  const autoSaveStatus = useAutoSave(savePayload, persistProfile, {
    enabled: open && loaded && !loading,
    delay: 500,
    resetKey: seedTick,
    onError: err => setMessage({ type: "error", text: getErrorMessage(err, "保存失败") }),
  })

  useEffect(() => {
    if (!open) {
      setLoaded(false)
      return
    }
    let active = true
    setLoading(true)
    setLoaded(false)
    setMessage(null)
    apiFetch("/api/profile")
      .then(async r => {
        const data = await r.json().catch(() => ({}))
        if (!r.ok || !data?.data) throw new Error(data?.error || "加载资料失败")
        return data
      })
      .then(data => {
        if (!active) return
        const nextProfile = mergeProfile(data.data)
        const nextAdmin: AdminData = {
          user: data?.admin?.user || defaultAdmin.user,
          password: data?.admin?.password || "",
        }
        setProfile(nextProfile)
        setAdmin(nextAdmin)
        setSeedTick(t => t + 1)
        setLoaded(true)
      })
      .catch(err => {
        if (active) setMessage({ type: "error", text: getErrorMessage(err, "加载资料失败") })
      })
      .finally(() => {
        if (active) setLoading(false)
      })
    return () => { active = false }
  }, [open])

  useEffect(() => {
    if (!open) return
    const handleKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") onOpenChange(false)
    }
    window.addEventListener("keydown", handleKey)
    return () => window.removeEventListener("keydown", handleKey)
  }, [open, onOpenChange])

  const handleAvatarUpload = (e: React.ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0]
    e.target.value = ""
    if (!file) return
    if (file.size > maxAvatarFileSize) {
      setMessage({ type: "error", text: "头像图片大小不能超过 5MB" })
      return
    }
    const reader = new FileReader()
    reader.onload = () => {
      if (typeof reader.result === "string") {
        setProfile(prev => ({ ...prev, avatar_url: reader.result as string }))
      }
    }
    reader.readAsDataURL(file)
  }

  if (!open) return null

  return (
    <div
      className="fixed inset-0 z-[1250] flex items-center justify-center bg-black/60 p-4"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onOpenChange(false)
      }}
    >
      <div className="flex h-[min(620px,88vh)] w-full max-w-[740px] flex-col overflow-hidden rounded-lg border border-[var(--hg-hairline-strong)] bg-popover text-popover-foreground shadow-2xl">
        <div className="flex h-12 shrink-0 items-center justify-between border-b border-border px-5">
          <div className="flex items-center gap-3">
            <h2 className="text-sm font-semibold text-foreground">偏好与账号设置</h2>
            <AutoSaveStatus status={autoSaveStatus} />
          </div>
          <Button variant="ghost" size="icon-sm" onClick={() => onOpenChange(false)} aria-label="关闭">
            <X className="h-4 w-4" />
          </Button>
        </div>

        <div className="flex min-h-0 flex-1 flex-col sm:flex-row">
          <aside className="flex shrink-0 gap-1 border-b border-border bg-[var(--color-sidebar)] p-2 sm:w-44 sm:flex-col sm:border-b-0 sm:border-r">
            {tabs.map(tab => (
              <button
                key={tab.id}
                type="button"
                onClick={() => setActiveTab(tab.id)}
                className={cn(
                  "flex h-8 items-center rounded px-2.5 text-xs font-medium transition-colors",
                  activeTab === tab.id
                    ? "bg-[var(--color-surface-active)] text-foreground"
                    : "text-muted-foreground hover:bg-[var(--color-surface-hover)] hover:text-foreground"
                )}
              >
                {tab.label}
              </button>
            ))}
          </aside>

          <div className="flex-1 overflow-y-auto p-5">
            {message && (
              <AlertBanner variant={message.type === "error" ? "destructive" : "success"} className="mb-4">
                {message.text}
              </AlertBanner>
            )}

            {activeTab === "personalization" && (
              <div className="space-y-5">
                <div>
                  <div className="text-xs font-semibold text-foreground">颜色模式</div>
                  <p className="mt-1 text-xs text-muted-foreground">Hexgate 采用极低饱和黑白灰与 1px 锐利网格，支持深浅双模即时切换。</p>
                </div>
                <div className="grid grid-cols-3 gap-2">
                  {themeOptions.map(opt => {
                    const Icon = opt.icon
                    const active = profile.theme === opt.value
                    return (
                      <button
                        key={opt.value}
                        type="button"
                        onClick={() => {
                          applyTheme(opt.value)
                          notifyUiThemeChanged()
                          setProfile(prev => ({ ...prev, theme: opt.value }))
                        }}
                        className={cn(
                          "flex flex-col items-start gap-2 rounded-md border p-3 text-left transition-colors",
                          active
                            ? "border-primary bg-[var(--color-surface-active)] text-foreground"
                            : "border-border bg-card text-muted-foreground hover:bg-[var(--color-surface-hover)] hover:text-foreground"
                        )}
                      >
                        <Icon className="h-4 w-4" />
                        <div>
                          <div className="text-xs font-medium text-foreground">{opt.label}</div>
                          <div className="mt-0.5 text-[11px] text-muted-foreground">{opt.desc}</div>
                        </div>
                      </button>
                    )
                  })}
                </div>
              </div>
            )}

            {activeTab === "profile" && (
              <div className="divide-y divide-border">
                <div className="flex items-center justify-between gap-4 pb-4">
                  <div className="flex items-center gap-3">
                    <img
                      src={profile.avatar_url || "/avater.jpg"}
                      alt={profile.display_name}
                      className="h-11 w-11 rounded-md border border-border object-cover"
                      onError={event => {
                        event.currentTarget.onerror = null
                        event.currentTarget.src = "/avater.jpg"
                      }}
                    />
                    <div>
                      <div className="text-xs font-medium text-foreground">管理员头像</div>
                      <div className="text-[11px] text-muted-foreground">支持 PNG / JPG / WebP，不超过 5MB</div>
                    </div>
                  </div>
                  <input ref={fileInputRef} type="file" accept="image/*" className="hidden" onChange={handleAvatarUpload} />
                  <Button variant="outline" size="xs" onClick={() => fileInputRef.current?.click()}>
                    <Upload className="h-3.5 w-3.5" />
                    上传图片
                  </Button>
                </div>

                <div className="grid gap-2 py-3.5 sm:grid-cols-[160px_1fr] sm:items-center">
                  <div>
                    <div className="text-xs font-medium text-foreground">显示名称</div>
                    <div className="text-[11px] text-muted-foreground">用于侧栏底部展示</div>
                  </div>
                  <Input
                    value={profile.display_name}
                    onChange={e => setProfile(prev => ({ ...prev, display_name: e.target.value }))}
                  />
                </div>

                <div className="grid gap-2 py-3.5 sm:grid-cols-[160px_1fr] sm:items-center">
                  <div>
                    <div className="text-xs font-medium text-foreground">管理员用户名</div>
                    <div className="text-[11px] text-muted-foreground">登录 Hexgate 控制台的唯一账号</div>
                  </div>
                  <Input
                    value={admin.user}
                    onChange={e => setAdmin(prev => ({ ...prev, user: e.target.value }))}
                  />
                </div>

                <div className="grid gap-2 py-3.5 sm:grid-cols-[160px_1fr] sm:items-center">
                  <div>
                    <div className="text-xs font-medium text-foreground">管理员密码</div>
                    <div className="text-[11px] text-muted-foreground">留空或保持现状不修改</div>
                  </div>
                  <Input
                    type="password"
                    value={admin.password}
                    placeholder="输入新密码"
                    onChange={e => setAdmin(prev => ({ ...prev, password: e.target.value }))}
                  />
                </div>
              </div>
            )}

            {activeTab === "about" && (
              <div className="space-y-4">
                <div className="flex items-center justify-between border-b border-border pb-3">
                  <div>
                    <div className="text-sm font-semibold text-foreground">Hexgate</div>
                    <div className="text-xs text-muted-foreground">多网盘存储 → Emby 302 播放与媒体管理平台</div>
                  </div>
                  <span className="rounded border border-border bg-muted px-2 py-0.5 font-mono text-xs text-foreground">
                    v{CURRENT_VERSION}
                  </span>
                </div>
                <div className="space-y-2.5">
                  {visibleVersionHistory.slice(0, 8).map(item => (
                    <div key={item.version} className="border-b border-border pb-2.5 last:border-0">
                      <div className="flex items-center justify-between font-mono text-[11px]">
                        <span className="font-medium text-foreground">v{item.version}</span>
                        <span className="text-muted-foreground">{item.date}</span>
                      </div>
                      <p className="mt-1 text-xs leading-relaxed text-muted-foreground">{item.log}</p>
                    </div>
                  ))}
                </div>
              </div>
            )}
          </div>
        </div>
      </div>
    </div>
  )
}
