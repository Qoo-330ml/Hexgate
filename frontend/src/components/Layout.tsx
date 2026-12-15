import { useCallback, useEffect, useState } from "react"
import { NavLink, Outlet, useLocation, useNavigate } from "react-router-dom"
import {
  FolderOpen,
  LayoutDashboard,
  Moon,
  ScrollText,
  Search,
  Settings,
  Sparkles,
  Sun,
  Tv,
  Workflow,
} from "lucide-react"
import { apiFetch, applyTheme, applyUiTheme, cn, CONFIG_CONFLICT_EVENT } from "@/lib/utils"
import { normalizeTheme, type ProfileData } from "@/lib/config"
import { startServerEvents, stopServerEvents } from "@/lib/sse"
import { useTheme } from "@/lib/theme"
import { useToast } from "@/lib/toast"
import { CURRENT_VERSION } from "@/lib/version"
import { HexgateLogo } from "@/components/HexgateLogo"
import AccountMenu from "@/components/AccountMenu"
import CommandPalette from "@/components/CommandPalette"
import DesktopBottomDock, { type DockNavItem } from "@/components/DesktopBottomDock"
import MobileBottomDock from "@/components/MobileBottomDock"

const DOCK_ITEMS: DockNavItem[] = [
  { to: "/", label: "总览", shortLabel: "总览", icon: LayoutDashboard, end: true, mobilePrimary: true },
  { to: "/discover", label: "订阅与协作", shortLabel: "订阅", icon: Sparkles, mobilePrimary: true },
  { to: "/pipeline", label: "媒体管线", shortLabel: "管线", icon: Workflow, mobilePrimary: true },
  { to: "/emby", label: "Emby 媒体", shortLabel: "Emby", icon: Tv, mobilePrimary: true },
  { to: "/files", label: "文件管理", shortLabel: "文件", icon: FolderOpen, mobilePrimary: false },
  { to: "/logs", label: "系统日志", shortLabel: "日志", icon: ScrollText, mobilePrimary: false },
  { to: "/settings", label: "设置中心", shortLabel: "设置", icon: Settings, mobilePrimary: true },
]

function getPageLabel(pathname: string): string {
  if (pathname.startsWith("/settings")) return "设置中心"
  const matched = DOCK_ITEMS.find(item =>
    item.end ? pathname === item.to : pathname === item.to || pathname.startsWith(`${item.to}/`)
  )
  return matched ? matched.label : "总览"
}

const defaultProfile: ProfileData = {
  display_name: "admin",
  email: "",
  avatar_url: "/avater.jpg",
  theme: "system",
  ui_theme: "default",
}

export default function Layout() {
  const location = useLocation()
  const navigate = useNavigate()
  const { toast } = useToast()
  const { colorMode, setColorMode } = useTheme()
  const [cmdkOpen, setCmdkOpen] = useState(false)
  const [profile, setProfile] = useState<ProfileData>(defaultProfile)

  const isDark =
    colorMode === "dark" ||
    (colorMode === "system" &&
      typeof window !== "undefined" &&
      window.matchMedia("(prefers-color-scheme: dark)").matches)

  const loadProfile = useCallback(() => {
    apiFetch("/api/profile")
      .then(r => r.json())
      .then(data => {
        const nextProfile: ProfileData = {
          display_name: data?.data?.display_name || defaultProfile.display_name,
          email: data?.data?.email ?? "",
          avatar_url: data?.data?.avatar_url || defaultProfile.avatar_url,
          theme: normalizeTheme(data?.data?.theme),
          ui_theme: "default",
        }
        setProfile(nextProfile)
        applyTheme(nextProfile.theme)
        applyUiTheme("default")
      })
      .catch(() => {
        setProfile(defaultProfile)
      })
  }, [])

  useEffect(() => {
    loadProfile()
    startServerEvents()
    const handleConfigConflict = () => {
      toast({
        variant: "error",
        text: "检测到配置在其他页面被修改，本次保存已拦截，请刷新页面获取最新配置",
      })
    }
    window.addEventListener("hexgate:profile-updated", loadProfile)
    window.addEventListener(CONFIG_CONFLICT_EVENT, handleConfigConflict)
    return () => {
      window.removeEventListener("hexgate:profile-updated", loadProfile)
      window.removeEventListener(CONFIG_CONFLICT_EVENT, handleConfigConflict)
      stopServerEvents()
    }
  }, [loadProfile, toast])

  const pageLabel = getPageLabel(location.pathname)
  const isSettingsRoute = location.pathname.startsWith("/settings")

  return (
    <div className="relative flex h-dvh flex-col overflow-hidden bg-background text-foreground">
      {/* Minimal Mediary Top Utility Bar (No heavy left sidebar) */}
      <header className="hg-glass pt-safe sticky top-0 z-30 shrink-0 border-b border-border/80">
        <div className="mx-auto flex h-14 w-full max-w-[1320px] items-center justify-between gap-3 px-4 sm:px-7">
          {/* Left: Brand + Current Workspace */}
          <div className="flex min-w-0 items-center gap-2.5 sm:gap-3">
            <NavLink to="/" className="flex shrink-0 items-center gap-2.5 text-foreground group">
              <span className="flex h-8 w-8 shrink-0 items-center justify-center rounded-[10px] bg-gradient-to-br from-[var(--mdy-accent)] to-[#6d5dfc] text-white shadow-[0_6px_18px_color-mix(in_srgb,var(--mdy-accent)_32%,transparent)] transition-transform duration-200 group-hover:scale-[1.04]">
                <HexgateLogo className="h-[18px] w-[18px] text-white" />
              </span>
              <span className="flex items-baseline gap-1.5">
                <span className="text-[15.5px] font-bold tracking-[-0.025em]">Hexgate</span>
                <span className="hidden font-mono text-[10.5px] text-muted-foreground sm:inline">
                  v{CURRENT_VERSION}
                </span>
              </span>
            </NavLink>

            <span className="hidden h-4 w-px bg-border sm:inline-block" />

            <span className="truncate rounded-full bg-secondary/80 px-2.5 py-0.5 text-[12px] font-medium text-muted-foreground">
              {pageLabel}
            </span>
          </div>

          {/* Right: Mobile Quick Links (Files & Logs) + Search + Theme + Account */}
          <div className="flex shrink-0 items-center gap-1.5 sm:gap-2">
            {/* Mobile-only 1-tap access to secondary workspaces (Files & Logs) */}
            <NavLink
              to="/files"
              className={({ isActive }) =>
                cn(
                  "flex h-8.5 w-8.5 items-center justify-center rounded-full border border-border bg-card text-muted-foreground transition-colors md:hidden",
                  isActive && "border-primary/40 bg-[var(--color-surface-active)] text-primary"
                )
              }
              title="文件管理"
              aria-label="文件管理"
            >
              <FolderOpen className="h-4 w-4" />
            </NavLink>
            <NavLink
              to="/logs"
              className={({ isActive }) =>
                cn(
                  "flex h-8.5 w-8.5 items-center justify-center rounded-full border border-border bg-card text-muted-foreground transition-colors md:hidden",
                  isActive && "border-primary/40 bg-[var(--color-surface-active)] text-primary"
                )
              }
              title="系统日志"
              aria-label="系统日志"
            >
              <ScrollText className="h-4 w-4" />
            </NavLink>

            <button
              type="button"
              onClick={() => setCmdkOpen(true)}
              className="flex h-8.5 w-8.5 items-center justify-center rounded-full border border-border bg-card text-[12.5px] text-muted-foreground transition-all hover:border-[var(--hg-hairline-strong)] hover:bg-[hsl(var(--bg-card-hover))] hover:text-foreground sm:w-auto sm:gap-3 sm:px-3.5 cursor-pointer"
              aria-label="搜索页面或设置"
            >
              <span className="flex items-center gap-2">
                <Search className="h-3.5 w-3.5" />
                <span className="hidden sm:inline">搜索页面或设置...</span>
              </span>
              <kbd className="hidden rounded-md border border-border bg-secondary px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground sm:inline-block">
                ⌘K
              </kbd>
            </button>

            <button
              type="button"
              onClick={() => setColorMode(isDark ? "light" : "dark")}
              className="flex h-8.5 w-8.5 items-center justify-center rounded-full border border-border bg-card text-muted-foreground transition-colors hover:border-[var(--hg-hairline-strong)] hover:bg-[hsl(var(--bg-card-hover))] hover:text-foreground cursor-pointer"
              title={isDark ? "切换为浅色模式" : "切换为深色模式"}
              aria-label={isDark ? "切换为浅色模式" : "切换为深色模式"}
            >
              {isDark ? <Sun className="h-4 w-4" /> : <Moon className="h-4 w-4" />}
            </button>

            <AccountMenu
              profile={profile}
              placement="bottom"
              onOpenAccountSettings={() => navigate("/settings/account")}
            />
          </div>
        </div>
      </header>

      {/* Main Scrollable Stage — Centered Airy Viewport with Dock Clearance */}
      <main className="min-w-0 flex-1 overflow-y-auto overflow-x-hidden [-webkit-overflow-scrolling:touch]">
        <div
          key={location.pathname.split("/")[1] || "home"}
          className={cn(
            "mdy-page-enter mx-auto w-full max-w-[1320px] px-4 sm:px-7",
            isSettingsRoute
              ? "pt-5 pb-[calc(var(--mobile-dock-clearance)+env(safe-area-inset-bottom,0px)+12px)] md:pt-6 md:pb-[calc(var(--desktop-dock-clearance)+18px)]"
              : "pt-5 pb-[calc(var(--mobile-dock-clearance)+env(safe-area-inset-bottom,0px)+12px)] md:pt-7 md:pb-[calc(var(--desktop-dock-clearance)+18px)]"
          )}
        >
          <Outlet />
        </div>
      </main>

      {/* Mediary Liquid Glass Floating Bottom Dock (Desktop + Mobile) */}
      <DesktopBottomDock items={DOCK_ITEMS} onOpenSearch={() => setCmdkOpen(true)} />
      <MobileBottomDock items={DOCK_ITEMS} />

      <CommandPalette open={cmdkOpen} onOpenChange={setCmdkOpen} />
    </div>
  )
}
