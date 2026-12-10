import { useEffect, useRef, useState } from "react"
import { useNavigate } from "react-router-dom"
import {
  Info,
  LogOut,
  Palette,
  UserRound,
  type LucideIcon,
} from "lucide-react"
import { clearToken, cn } from "@/lib/utils"
import { clearApiQueryCache } from "@/lib/query"
import type { ProfileData } from "@/lib/config"
import type { AccountSettingsTab } from "@/components/AccountSettingsDialog"

type AccountMenuProps = {
  profile: ProfileData
  collapsed: boolean
  onOpenSettings: (tab: AccountSettingsTab) => void
}

function MenuItem({ icon: Icon, label, onClick, destructive }: { icon: LucideIcon; label: string; onClick: () => void; destructive?: boolean }) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={cn(
        "flex h-8 w-full items-center gap-2.5 rounded px-2.5 text-left text-xs transition-colors",
        destructive
          ? "text-destructive hover:bg-destructive/10"
          : "text-muted-foreground hover:bg-[var(--color-surface-active)] hover:text-foreground"
      )}
    >
      <Icon className="h-3.5 w-3.5 shrink-0" />
      <span className="min-w-0 flex-1 truncate">{label}</span>
    </button>
  )
}

export default function AccountMenu({ profile, collapsed, onOpenSettings }: AccountMenuProps) {
  const navigate = useNavigate()
  const [open, setOpen] = useState(false)
  const containerRef = useRef<HTMLDivElement>(null)
  const displayName = profile.display_name || "admin"
  const initials = displayName.slice(0, 2).toUpperCase()

  useEffect(() => {
    if (!open) return
    const handlePointerDown = (event: PointerEvent) => {
      if (!containerRef.current?.contains(event.target as Node)) setOpen(false)
    }
    const handleKeyDown = (event: KeyboardEvent) => {
      if (event.key === "Escape") setOpen(false)
    }
    document.addEventListener("pointerdown", handlePointerDown)
    document.addEventListener("keydown", handleKeyDown)
    return () => {
      document.removeEventListener("pointerdown", handlePointerDown)
      document.removeEventListener("keydown", handleKeyDown)
    }
  }, [open])

  const openSettings = (tab: AccountSettingsTab) => {
    setOpen(false)
    onOpenSettings(tab)
  }

  const handleLogout = () => {
    clearToken()
    clearApiQueryCache()
    setOpen(false)
    navigate("/login", { replace: true })
  }

  return (
    <div ref={containerRef} className="relative">
      <button
        type="button"
        onClick={() => setOpen(v => !v)}
        className={cn(
          "flex w-full items-center rounded-md p-1.5 text-left transition-colors hover:bg-[var(--color-surface-hover)]",
          open && "bg-[var(--color-surface-active)]",
          collapsed ? "justify-center" : "gap-2.5"
        )}
        aria-haspopup="menu"
        aria-expanded={open}
        title={collapsed ? displayName : undefined}
      >
        {profile.avatar_url && profile.avatar_url !== "/avater.jpg" ? (
          <img
            src={profile.avatar_url}
            alt={displayName}
            className="h-6.5 w-6.5 shrink-0 rounded border border-border object-cover"
            onError={event => {
              event.currentTarget.onerror = null
              event.currentTarget.src = "/avater.jpg"
            }}
          />
        ) : (
          <span className="flex h-6.5 w-6.5 shrink-0 items-center justify-center rounded border border-border bg-[var(--color-surface-active)] font-mono text-[10px] font-semibold text-foreground">
            {initials}
          </span>
        )}
        {!collapsed && (
          <span className="min-w-0 flex-1">
            <span className="block truncate text-xs font-medium text-foreground">{displayName}</span>
            <span className="flex items-center gap-1.5 text-[10.5px] text-muted-foreground">
              <span className="h-1.5 w-1.5 rounded-full bg-success" />
              系统管理员
            </span>
          </span>
        )}
      </button>

      <div
        className={cn(
          "absolute bottom-full left-0 z-30 mb-2 w-52 overflow-hidden rounded-md border border-[var(--hg-hairline-strong)] bg-popover p-1 text-popover-foreground shadow-xl transition-opacity duration-120",
          open ? "opacity-100" : "pointer-events-none opacity-0"
        )}
        role="menu"
      >
        <div className="border-b border-border px-2.5 py-2">
          <div className="truncate text-xs font-medium text-foreground">{displayName}</div>
          <div className="mt-0.5 text-[11px] text-muted-foreground">管理员控制台</div>
        </div>
        <div className="py-1">
          <MenuItem icon={Palette} label="外观与主题" onClick={() => openSettings("personalization")} />
          <MenuItem icon={UserRound} label="管理员资料" onClick={() => openSettings("profile")} />
          <MenuItem icon={Info} label="关于 Hexgate" onClick={() => openSettings("about")} />
        </div>
        <div className="border-t border-border pt-1">
          <MenuItem icon={LogOut} label="退出登录" destructive onClick={handleLogout} />
        </div>
      </div>
    </div>
  )
}
