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

type AccountMenuProps = {
  profile: ProfileData
  collapsed: boolean
  onOpenAccountSettings: () => void
}

function MenuItem({
  icon: Icon,
  label,
  onClick,
  destructive,
}: {
  icon: LucideIcon
  label: string
  onClick: () => void
  destructive?: boolean
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={cn(
        "flex h-8.5 w-full items-center gap-2.5 rounded-lg px-2.5 text-left text-[13px] transition-colors cursor-pointer",
        destructive
          ? "text-destructive hover:bg-destructive/10"
          : "text-foreground/85 hover:bg-[var(--color-surface-hover)] hover:text-foreground"
      )}
    >
      <Icon className="h-3.5 w-3.5 shrink-0 opacity-80" />
      <span className="min-w-0 flex-1 truncate">{label}</span>
    </button>
  )
}

export default function AccountMenu({
  profile,
  collapsed,
  onOpenAccountSettings,
}: AccountMenuProps) {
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

  const openUnifiedAccount = () => {
    setOpen(false)
    onOpenAccountSettings()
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
          "flex w-full items-center rounded-xl p-1.5 text-left transition-colors hover:bg-[var(--color-surface-hover)] cursor-pointer",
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
            className="h-7.5 w-7.5 shrink-0 rounded-full border border-border object-cover"
            onError={event => {
              event.currentTarget.onerror = null
              event.currentTarget.src = "/avater.jpg"
            }}
          />
        ) : (
          <span className="flex h-7.5 w-7.5 shrink-0 items-center justify-center rounded-full bg-gradient-to-br from-[#007aff] to-[#5856d6] text-[11px] font-semibold text-white">
            {initials}
          </span>
        )}
        {!collapsed && (
          <span className="min-w-0 flex-1">
            <span className="block truncate text-[13px] font-medium text-foreground">{displayName}</span>
            <span className="flex items-center gap-1.5 text-[11px] text-muted-foreground">
              <span className="h-1.5 w-1.5 rounded-full bg-success" />
              管理员
            </span>
          </span>
        )}
      </button>

      <div
        className={cn(
          "absolute bottom-full left-0 z-30 mb-2 w-56 overflow-hidden rounded-2xl border border-[var(--hg-hairline-strong)] bg-popover p-1.5 text-popover-foreground shadow-[var(--hg-shadow-elevated)] backdrop-blur-xl transition-all duration-150",
          open ? "scale-100 opacity-100" : "pointer-events-none scale-95 opacity-0"
        )}
        role="menu"
      >
        <div className="border-b border-border px-2.5 py-2">
          <div className="truncate text-[13px] font-semibold text-foreground">{displayName}</div>
          <div className="mt-0.5 text-[11.5px] text-muted-foreground">所有偏好已整合至设置中心</div>
        </div>
        <div className="py-1">
          <MenuItem icon={Palette} label="外观与主题" onClick={openUnifiedAccount} />
          <MenuItem icon={UserRound} label="管理员资料与密码" onClick={openUnifiedAccount} />
          <MenuItem icon={Info} label="关于 Hexgate" onClick={openUnifiedAccount} />
        </div>
        <div className="border-t border-border pt-1">
          <MenuItem icon={LogOut} label="退出登录" destructive onClick={handleLogout} />
        </div>
      </div>
    </div>
  )
}
