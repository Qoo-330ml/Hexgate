import { useCallback, useEffect, useState } from "react"
import { Outlet, NavLink, useLocation } from "react-router-dom"
import {
  Activity,
  FolderOpen,
  FolderSync,
  HardDrive,
  Info,
  LayoutDashboard,
  Menu,
  Moon,
  Network,
  PanelLeft,
  Play,
  Rss,
  ScrollText,
  Search,
  Settings,
  Sun,
  Upload,
  Users,
  X,
  type LucideIcon,
} from "lucide-react"
import { apiFetch, applyTheme, applyUiTheme, cn } from "@/lib/utils"
import { normalizeTheme, type ProfileData } from "@/lib/config"
import { useTheme } from "@/lib/theme"
import { CURRENT_VERSION } from "@/lib/version"
import { HexgateLogo } from "@/components/HexgateLogo"
import AccountMenu from "@/components/AccountMenu"
import AccountSettingsDialog, { type AccountSettingsTab } from "@/components/AccountSettingsDialog"
import CommandPalette from "@/components/CommandPalette"

type NavItem = {
  to: string
  label: string
  icon: LucideIcon
}

type NavGroup = {
  label: string
  items: NavItem[]
}

const navGroups: NavGroup[] = [
  {
    label: "总控与实时",
    items: [
      { to: "/", label: "控制台首页", icon: LayoutDashboard },
      { to: "/monitor", label: "Emby 监控", icon: Activity },
      { to: "/users", label: "Emby 用户", icon: Users },
    ],
  },
  {
    label: "直连与媒体管线",
    items: [
      { to: "/account", label: "存储池", icon: HardDrive },
      { to: "/subscriptions", label: "资源订阅", icon: Rss },
      { to: "/hexpool", label: "HexPool 协作", icon: Network },
      { to: "/playback/strm", label: "STRM 任务", icon: Play },
      { to: "/files/organizer", label: "识别整理", icon: FolderSync },
      { to: "/files", label: "文件管理", icon: FolderOpen },
      { to: "/upload", label: "上传监控", icon: Upload },
    ],
  },
  {
    label: "系统与运维",
    items: [
      { to: "/logs", label: "系统日志", icon: ScrollText },
      { to: "/config", label: "系统设置", icon: Settings },
      { to: "/about", label: "关于", icon: Info },
    ],
  },
]

function getBreadcrumb(pathname: string) {
  for (const group of navGroups) {
    for (const item of group.items) {
      const match = item.to === "/" || item.to === "/files"
        ? pathname === item.to
        : pathname === item.to || pathname.startsWith(`${item.to}/`)
      if (match) return { group: group.label, label: item.label }
    }
  }
  return { group: "总控与实时", label: "控制台首页" }
}

const defaultProfile: ProfileData = {
  display_name: "admin",
  email: "",
  avatar_url: "/avater.jpg",
  theme: "dark",
  ui_theme: "default",
}

export default function Layout() {
  const location = useLocation()
  const { colorMode, setColorMode } = useTheme()
  const [sidebarCollapsed, setSidebarCollapsed] = useState(false)
  const [mobileOpen, setMobileOpen] = useState(false)
  const [cmdkOpen, setCmdkOpen] = useState(false)
  const [profile, setProfile] = useState<ProfileData>(defaultProfile)
  const [accountSettingsOpen, setAccountSettingsOpen] = useState(false)
  const [accountSettingsTab, setAccountSettingsTab] = useState<AccountSettingsTab>("profile")

  const isDark = colorMode === "dark" || (colorMode === "system" && typeof window !== "undefined" && window.matchMedia("(prefers-color-scheme: dark)").matches)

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
    window.addEventListener("hexgate:profile-updated", loadProfile)
    return () => window.removeEventListener("hexgate:profile-updated", loadProfile)
  }, [loadProfile])

  useEffect(() => {
    setMobileOpen(false)
  }, [location.pathname])

  const visibleGroups = navGroups

  const currentBreadcrumb = getBreadcrumb(location.pathname)

  const openAccountSettings = (tab: AccountSettingsTab) => {
    setAccountSettingsTab(tab)
    setAccountSettingsOpen(true)
  }

  const renderSidebarContent = (collapsed: boolean) => (
    <div className="flex h-full flex-col bg-[var(--color-sidebar)]">
      {/* Brand header (48px) */}
      <div className={cn("flex h-12 shrink-0 items-center border-b border-border px-3", collapsed ? "justify-center" : "justify-between")}>
        <NavLink to="/" className="flex items-center gap-2 text-foreground">
          <HexgateLogo className="h-4.5 w-4.5 shrink-0" />
          {!collapsed && (
            <>
              <span className="text-[13.5px] font-semibold tracking-tight">Hexgate</span>
              <span className="rounded border border-border px-1 py-px font-mono text-[10px] text-muted-foreground">
                {CURRENT_VERSION}
              </span>
            </>
          )}
        </NavLink>
        {!collapsed && (
          <button
            type="button"
            onClick={() => setSidebarCollapsed(true)}
            className="hidden h-6 w-6 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-[var(--color-surface-hover)] hover:text-foreground md:flex"
            title="折叠侧栏"
            aria-label="折叠侧栏"
          >
            <PanelLeft className="h-3.5 w-3.5" />
          </button>
        )}
      </div>

      {/* Nav Groups */}
      <nav className="flex-1 overflow-y-auto px-2 py-2.5">
        {visibleGroups.map(group => (
          <div key={group.label} className="mb-4 last:mb-0">
            {!collapsed && (
              <div className="px-2 pb-1.5 text-[10.5px] font-medium uppercase tracking-wider text-muted-foreground">
                {group.label}
              </div>
            )}
            <div className="space-y-0.5">
              {group.items.map(item => {
                const Icon = item.icon
                return (
                  <NavLink
                    key={item.to}
                    to={item.to}
                    end={item.to === "/" || item.to === "/files"}
                    title={collapsed ? item.label : undefined}
                    className={({ isActive }) =>
                      cn(
                        "relative flex h-7.5 items-center rounded-[5px] text-[12.5px] transition-colors",
                        collapsed ? "justify-center px-0" : "gap-2 px-2",
                        isActive
                          ? "bg-[var(--color-surface-active)] font-medium text-foreground before:absolute before:bottom-1.5 before:left-0 before:top-1.5 before:w-0.5 before:rounded-full before:bg-foreground"
                          : "text-muted-foreground hover:bg-[var(--color-surface-hover)] hover:text-foreground"
                      )
                    }
                  >
                    <Icon className="h-3.5 w-3.5 shrink-0" />
                    {!collapsed && <span className="truncate">{item.label}</span>}
                  </NavLink>
                )
              })}
            </div>
          </div>
        ))}
      </nav>

      {/* Footer */}
      <div className="shrink-0 border-t border-border p-2">
        <AccountMenu
          profile={profile}
          collapsed={collapsed}
          onOpenSettings={openAccountSettings}
        />
      </div>
    </div>
  )

  return (
    <div className="flex h-screen overflow-hidden bg-background text-foreground">
      {/* Desktop Sidebar */}
      <aside
        className={cn(
          "hidden shrink-0 border-r border-border transition-[width] duration-150 md:block",
          sidebarCollapsed ? "w-14" : "w-56"
        )}
      >
        {renderSidebarContent(sidebarCollapsed)}
      </aside>

      {/* Mobile Drawer */}
      {mobileOpen && (
        <div
          className="fixed inset-0 z-[1100] bg-black/60 md:hidden"
          onMouseDown={(e) => {
            if (e.target === e.currentTarget) setMobileOpen(false)
          }}
        >
          <aside className="relative h-full w-60 border-r border-border shadow-2xl">
            <button
              type="button"
              onClick={() => setMobileOpen(false)}
              className="absolute right-2.5 top-3 z-10 flex h-6 w-6 items-center justify-center rounded text-muted-foreground hover:bg-[var(--color-surface-hover)] hover:text-foreground"
              aria-label="关闭导航"
            >
              <X className="h-4 w-4" />
            </button>
            {renderSidebarContent(false)}
          </aside>
        </div>
      )}

      {/* Main Column */}
      <div className="flex min-w-0 flex-1 flex-col">
        {/* Top Command Bar (48px) */}
        <header className="flex h-12 shrink-0 items-center justify-between gap-3 border-b border-border bg-background px-4 sm:px-5">
          <div className="flex min-w-0 items-center gap-2 text-xs text-muted-foreground">
            <button
              type="button"
              onClick={() => setMobileOpen(true)}
              className="flex h-7 w-7 items-center justify-center rounded border border-border text-muted-foreground hover:text-foreground md:hidden"
              aria-label="打开导航"
            >
              <Menu className="h-3.5 w-3.5" />
            </button>
            {sidebarCollapsed && (
              <button
                type="button"
                onClick={() => setSidebarCollapsed(false)}
                className="hidden h-7 w-7 items-center justify-center rounded border border-border text-muted-foreground hover:text-foreground md:flex"
                title="展开侧栏"
                aria-label="展开侧栏"
              >
                <PanelLeft className="h-3.5 w-3.5" />
              </button>
            )}
            <span className="hidden sm:inline">Hexgate</span>
            <span className="hidden sm:inline">/</span>
            <span className="hidden truncate sm:inline">{currentBreadcrumb.group}</span>
            <span className="hidden sm:inline">/</span>
            <span className="truncate font-medium text-foreground">{currentBreadcrumb.label}</span>
          </div>

          <div className="flex items-center gap-2">
            <button
              type="button"
              onClick={() => setCmdkOpen(true)}
              className="flex h-7 items-center justify-between gap-4 rounded-md border border-border bg-card px-2.5 text-xs text-muted-foreground transition-colors hover:border-[var(--hg-hairline-strong)] hover:text-foreground sm:min-w-[196px]"
            >
              <span className="flex items-center gap-1.5">
                <Search className="h-3.5 w-3.5" />
                <span className="hidden sm:inline">搜索页面或命令...</span>
              </span>
              <kbd className="rounded border border-border bg-muted px-1 py-px font-mono text-[10px]">⌘K</kbd>
            </button>
            <button
              type="button"
              onClick={() => setColorMode(isDark ? "light" : "dark")}
              className="flex h-7 w-7 items-center justify-center rounded-md border border-border bg-card text-muted-foreground transition-colors hover:border-[var(--hg-hairline-strong)] hover:text-foreground"
              title={isDark ? "切换为浅色模式" : "切换为深色模式"}
              aria-label={isDark ? "切换为浅色模式" : "切换为深色模式"}
            >
              {isDark ? <Sun className="h-3.5 w-3.5" /> : <Moon className="h-3.5 w-3.5" />}
            </button>
          </div>
        </header>

        {/* Scrollable Workspace */}
        <main className="min-w-0 flex-1 overflow-y-auto overflow-x-hidden">
          <div className="mx-auto w-full max-w-[1440px] px-4 py-5 sm:px-6 sm:py-6">
            <Outlet />
          </div>
        </main>
      </div>

      <CommandPalette
        open={cmdkOpen}
        onOpenChange={setCmdkOpen}
        onOpenSettings={openAccountSettings}
      />

      <AccountSettingsDialog
        open={accountSettingsOpen}
        initialTab={accountSettingsTab}
        onOpenChange={setAccountSettingsOpen}
        onProfileSaved={loadProfile}
      />
    </div>
  )
}
