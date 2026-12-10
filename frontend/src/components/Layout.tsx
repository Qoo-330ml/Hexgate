import { useCallback, useEffect, useState } from "react"
import { Outlet, NavLink, useLocation, useNavigate } from "react-router-dom"
import {
  FolderOpen,
  LayoutDashboard,
  Menu,
  Moon,
  PanelLeft,
  ScrollText,
  Search,
  Settings,
  Sparkles,
  Sun,
  Tv,
  Workflow,
  X,
  type LucideIcon,
} from "lucide-react"
import { apiFetch, applyTheme, applyUiTheme, cn } from "@/lib/utils"
import { normalizeTheme, type ProfileData } from "@/lib/config"
import { useTheme } from "@/lib/theme"
import { CURRENT_VERSION } from "@/lib/version"
import { HexgateLogo } from "@/components/HexgateLogo"
import AccountMenu from "@/components/AccountMenu"
import CommandPalette from "@/components/CommandPalette"

type NavItem = {
  to: string
  label: string
  icon: LucideIcon
  end?: boolean
}

type NavGroup = {
  label: string
  items: NavItem[]
}

const navGroups: NavGroup[] = [
  {
    label: "工作台",
    items: [
      { to: "/", label: "总览", icon: LayoutDashboard, end: true },
      { to: "/emby", label: "Emby 媒体", icon: Tv },
    ],
  },
  {
    label: "媒体流",
    items: [
      { to: "/discover", label: "订阅与协作", icon: Sparkles },
      { to: "/pipeline", label: "媒体管线", icon: Workflow },
      { to: "/files", label: "文件管理", icon: FolderOpen },
      { to: "/logs", label: "系统日志", icon: ScrollText },
    ],
  },
]

function getPageMeta(pathname: string): { group: string; label: string } {
  if (pathname.startsWith("/settings")) {
    return { group: "系统", label: "设置中心" }
  }
  for (const group of navGroups) {
    for (const item of group.items) {
      const match = item.end
        ? pathname === item.to
        : pathname === item.to || pathname.startsWith(`${item.to}/`)
      if (match) return { group: group.label, label: item.label }
    }
  }
  return { group: "工作台", label: "总览" }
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
  const { colorMode, setColorMode } = useTheme()
  const [sidebarCollapsed, setSidebarCollapsed] = useState(false)
  const [mobileOpen, setMobileOpen] = useState(false)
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
    window.addEventListener("hexgate:profile-updated", loadProfile)
    return () => window.removeEventListener("hexgate:profile-updated", loadProfile)
  }, [loadProfile])

  useEffect(() => {
    setMobileOpen(false)
  }, [location.pathname])

  const pageMeta = getPageMeta(location.pathname)
  const isSettingsRoute = location.pathname.startsWith("/settings")

  const renderSidebarContent = (collapsed: boolean) => (
    <div className="flex h-full flex-col bg-[var(--color-sidebar)] backdrop-blur-2xl">
      {/* Brand Header */}
      <div
        className={cn(
          "flex h-13 shrink-0 items-center px-3.5",
          collapsed ? "justify-center" : "justify-between"
        )}
      >
        <NavLink to="/" className="flex items-center gap-2.5 text-foreground">
          <span className="flex h-7 w-7 shrink-0 items-center justify-center rounded-[9px] bg-gradient-to-br from-[#007aff] to-[#5856d6] text-white shadow-[0_2px_8px_rgba(0,122,255,0.32)]">
            <HexgateLogo className="h-4 w-4 text-white" />
          </span>
          {!collapsed && (
            <span className="flex items-baseline gap-1.5">
              <span className="text-[15px] font-semibold tracking-[-0.02em]">Hexgate</span>
              <span className="font-mono text-[10.5px] text-muted-foreground">
                {CURRENT_VERSION}
              </span>
            </span>
          )}
        </NavLink>
        {!collapsed && (
          <button
            type="button"
            onClick={() => setSidebarCollapsed(true)}
            className="hidden h-7 w-7 items-center justify-center rounded-lg text-muted-foreground transition-colors hover:bg-[var(--color-surface-hover)] hover:text-foreground md:flex"
            title="折叠侧栏"
            aria-label="折叠侧栏"
          >
            <PanelLeft className="h-4 w-4" />
          </button>
        )}
      </div>

      {/* Streamlined 5 Workspace Entries */}
      <nav className="flex-1 overflow-y-auto px-2.5 py-2">
        {navGroups.map(group => (
          <div key={group.label} className="mb-5 last:mb-0">
            {!collapsed && (
              <div className="px-2.5 pb-1.5 text-[11px] font-semibold tracking-[0.02em] text-muted-foreground/80">
                {group.label}
              </div>
            )}
            <div className="space-y-1">
              {group.items.map(item => {
                const Icon = item.icon
                return (
                  <NavLink
                    key={item.to}
                    to={item.to}
                    end={item.end}
                    title={collapsed ? item.label : undefined}
                    className={({ isActive }) =>
                      cn(
                        "flex h-9 items-center rounded-[10px] text-[13.5px] transition-all duration-150",
                        collapsed ? "justify-center px-0" : "gap-2.5 px-2.5",
                        isActive
                          ? "bg-[var(--color-surface-active)] font-semibold text-primary"
                          : "font-normal text-foreground/80 hover:bg-[var(--color-surface-hover)] hover:text-foreground"
                      )
                    }
                  >
                    <Icon className="h-4 w-4 shrink-0" />
                    {!collapsed && <span className="truncate">{item.label}</span>}
                  </NavLink>
                )
              })}
            </div>
          </div>
        ))}
      </nav>

      {/* Unified Settings Center + Account Footer */}
      <div className="shrink-0 space-y-1.5 border-t border-border p-2.5">
        <NavLink
          to="/settings"
          title={collapsed ? "设置中心" : undefined}
          className={({ isActive }) =>
            cn(
              "flex h-9 items-center rounded-[10px] text-[13.5px] transition-all duration-150",
              collapsed ? "justify-center px-0" : "gap-2.5 px-2.5",
              isActive
                ? "bg-[var(--color-surface-active)] font-semibold text-primary"
                : "font-normal text-foreground/80 hover:bg-[var(--color-surface-hover)] hover:text-foreground"
            )
          }
        >
          <Settings className="h-4 w-4 shrink-0" />
          {!collapsed && (
            <>
              <span className="flex-1 truncate">设置中心</span>
              <span className="rounded-full bg-secondary px-2 py-0.5 text-[10.5px] font-medium text-muted-foreground">
                8 类
              </span>
            </>
          )}
        </NavLink>

        <AccountMenu
          profile={profile}
          collapsed={collapsed}
          onOpenAccountSettings={() => navigate("/settings/account")}
        />
      </div>
    </div>
  )

  return (
    <div className="flex h-dvh overflow-hidden bg-background text-foreground">
      {/* Desktop Frosted Source List Sidebar */}
      <aside
        className={cn(
          "hidden shrink-0 border-r border-border transition-[width] duration-200 md:block",
          sidebarCollapsed ? "w-[68px]" : "w-[232px]"
        )}
      >
        {renderSidebarContent(sidebarCollapsed)}
      </aside>

      {/* Mobile Drawer */}
      {mobileOpen && (
        <div
          className="fixed inset-0 z-[1100] bg-black/40 backdrop-blur-xs md:hidden"
          onMouseDown={(e) => {
            if (e.target === e.currentTarget) setMobileOpen(false)
          }}
        >
          <aside className="relative h-full w-64 border-r border-border shadow-2xl">
            <button
              type="button"
              onClick={() => setMobileOpen(false)}
              className="absolute right-3 top-3 z-10 flex h-7 w-7 items-center justify-center rounded-full bg-secondary/80 text-muted-foreground hover:text-foreground"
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
        {/* Frosted Apple Top Bar */}
        <header className="hg-glass sticky top-0 z-30 flex h-13 shrink-0 items-center justify-between gap-3 border-b border-border px-4 sm:px-6">
          <div className="flex min-w-0 items-center gap-2.5 text-[13px] text-muted-foreground">
            <button
              type="button"
              onClick={() => setMobileOpen(true)}
              className="flex h-8 w-8 items-center justify-center rounded-xl bg-secondary/70 text-muted-foreground hover:text-foreground md:hidden"
              aria-label="打开导航"
            >
              <Menu className="h-4 w-4" />
            </button>
            {sidebarCollapsed && (
              <button
                type="button"
                onClick={() => setSidebarCollapsed(false)}
                className="hidden h-8 w-8 items-center justify-center rounded-xl bg-secondary/70 text-muted-foreground hover:text-foreground md:flex"
                title="展开侧栏"
                aria-label="展开侧栏"
              >
                <PanelLeft className="h-4 w-4" />
              </button>
            )}
            <span className="hidden text-muted-foreground/80 sm:inline">{pageMeta.group}</span>
            <span className="hidden text-muted-foreground/50 sm:inline">/</span>
            <span className="truncate text-[14px] font-semibold tracking-[-0.015em] text-foreground">
              {pageMeta.label}
            </span>
          </div>

          <div className="flex items-center gap-2">
            <button
              type="button"
              onClick={() => setCmdkOpen(true)}
              className="flex h-8.5 items-center justify-between gap-4 rounded-xl border border-border bg-secondary/65 px-3 text-[12.5px] text-muted-foreground transition-all hover:border-[var(--hg-hairline-strong)] hover:bg-card hover:text-foreground sm:min-w-[224px]"
            >
              <span className="flex items-center gap-2">
                <Search className="h-3.5 w-3.5" />
                <span className="hidden sm:inline">搜索页面或任意设置...</span>
              </span>
              <kbd className="rounded-md border border-border bg-card px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
                ⌘K
              </kbd>
            </button>
            <button
              type="button"
              onClick={() => setColorMode(isDark ? "light" : "dark")}
              className="flex h-8.5 w-8.5 items-center justify-center rounded-xl border border-border bg-card text-muted-foreground shadow-xs transition-colors hover:border-[var(--hg-hairline-strong)] hover:text-foreground"
              title={isDark ? "切换为浅色模式" : "切换为深色模式"}
              aria-label={isDark ? "切换为浅色模式" : "切换为深色模式"}
            >
              {isDark ? <Sun className="h-4 w-4" /> : <Moon className="h-4 w-4" />}
            </button>
          </div>
        </header>

        {/* Scrollable Workspace */}
        <main className="min-w-0 flex-1 overflow-y-auto overflow-x-hidden">
          <div
            className={cn(
              "w-full",
              isSettingsRoute
                ? "px-4 py-4 sm:px-6 sm:py-5"
                : "px-4 py-5 sm:px-6 sm:py-6"
            )}
          >
            <Outlet />
          </div>
        </main>
      </div>

      <CommandPalette open={cmdkOpen} onOpenChange={setCmdkOpen} />
    </div>
  )
}
