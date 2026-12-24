import { Suspense, lazy, useCallback, useEffect, useMemo, useState } from "react"
import { NavLink, Outlet, useLocation, useNavigate } from "react-router-dom"
import {
  ChevronLeft,
  ChevronRight,
  Cloud,
  CreditCard,
  Download,
  LayoutDashboard,
  Link2,
  ScrollText,
  Search,
  Settings,
  Sparkles,
  Tv,
  Workflow,
  type LucideIcon,
} from "lucide-react"
import { apiFetch, applyTheme, applyUiTheme, cn } from "@/lib/utils"
import { normalizeTheme, type ProfileData } from "@/lib/config"
import { useUiModulePrefs } from "@/lib/uiModules"
import { startServerEvents, stopServerEvents } from "@/lib/sse"
import { HexgateLogo } from "@/components/HexgateLogo"
import AccountMenu from "@/components/AccountMenu"
import MobileBottomDock, { type DockNavItem } from "@/components/MobileBottomDock"

const CommandPalette = lazy(() => import("@/components/CommandPalette"))
const SmartLinkSubmitDialog = lazy(() => import("@/components/SmartLinkSubmitDialog"))

const defaultProfile: ProfileData = {
  display_name: "admin",
  email: "",
  avatar_url: "/avater.jpg",
  theme: "system",
  ui_theme: "default",
}

type SidebarItem = {
  to: string
  label: string
  icon: LucideIcon
  end?: boolean
}

type SidebarGroup = {
  label: string
  items: SidebarItem[]
}

const HOME_SUB_PREFIXES = ["/emby", "/storage", "/pipeline", "/downloaders", "/payments", "/logs"]

const ROUTE_LABELS: Array<{ prefix: string; label: string; exact?: boolean }> = [
  { prefix: "/", label: "主页", exact: true },
  { prefix: "/emby", label: "Emby" },
  { prefix: "/discover", label: "订阅发现" },
  { prefix: "/storage", label: "存储与文件" },
  { prefix: "/pipeline", label: "媒体管线" },
  { prefix: "/downloaders", label: "下载器" },
  { prefix: "/payments", label: "支付与积分" },
  { prefix: "/logs", label: "系统日志" },
  { prefix: "/settings", label: "系统设置" },
]

function isPathActive(pathname: string, to: string, end?: boolean) {
  if (end) return pathname === to
  return pathname === to || pathname.startsWith(`${to}/`)
}

function getRouteLabel(pathname: string) {
  for (const item of ROUTE_LABELS) {
    if (item.exact ? pathname === item.prefix : pathname === item.prefix || pathname.startsWith(`${item.prefix}/`)) {
      return item.label
    }
  }
  return "Hexgate"
}

export default function Layout() {
  const location = useLocation()
  const navigate = useNavigate()
  const [modulePrefs] = useUiModulePrefs()
  const [cmdkOpen, setCmdkOpen] = useState(false)
  const [cmdkMounted, setCmdkMounted] = useState(false)
  const [linkSubmitOpen, setLinkSubmitOpen] = useState(false)
  const [linkSubmitMounted, setLinkSubmitMounted] = useState(false)
  const [profile, setProfile] = useState<ProfileData>(defaultProfile)

  const openCmdk = useCallback((next: boolean | ((prev: boolean) => boolean)) => {
    setCmdkOpen(prev => {
      const resolved = typeof next === "function" ? next(prev) : next
      if (resolved) setCmdkMounted(true)
      return resolved
    })
  }, [])

  const openLinkSubmit = useCallback((next: boolean) => {
    if (next) setLinkSubmitMounted(true)
    setLinkSubmitOpen(next)
  }, [])

  useEffect(() => {
    const handleGlobalKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
        e.preventDefault()
        openCmdk(prev => !prev)
      } else if ((e.metaKey || e.ctrlKey) && e.key === ",") {
        e.preventDefault()
        navigate("/settings")
      }
    }
    const handleOpenLinkSubmit = () => openLinkSubmit(true)
    window.addEventListener("keydown", handleGlobalKey)
    window.addEventListener("hexgate:open-link-submit", handleOpenLinkSubmit)
    return () => {
      window.removeEventListener("keydown", handleGlobalKey)
      window.removeEventListener("hexgate:open-link-submit", handleOpenLinkSubmit)
    }
  }, [navigate, openCmdk, openLinkSubmit])

  const desktopGroups = useMemo<SidebarGroup[]>(() => {
    return [
      {
        label: "概览",
        items: [
          { to: "/", label: "主页", icon: LayoutDashboard, end: true },
          { to: "/emby", label: "Emby", icon: Tv },
        ],
      },
      {
        label: "资料库",
        items: [
          ...(modulePrefs.subscriptions
            ? [{ to: "/discover", label: "订阅发现", icon: Sparkles }]
            : []),
          { to: "/storage", label: "存储与文件", icon: Cloud },
          { to: "/pipeline", label: "媒体管线", icon: Workflow },
          { to: "/downloaders", label: "下载器", icon: Download },
        ],
      },
      {
        label: "运维",
        items: [
          { to: "/payments", label: "支付与积分", icon: CreditCard },
          { to: "/logs", label: "系统日志", icon: ScrollText },
        ],
      },
    ]
  }, [modulePrefs.subscriptions])

  // 移动端底部胶囊严格保持「主页 / 订阅 / 设置」三项
  const mobileDockItems = useMemo<DockNavItem[]>(() => {
    return [
      {
        to: "/",
        label: "主页",
        shortLabel: "主页",
        icon: LayoutDashboard,
        end: true,
        mobilePrimary: true,
        matchPrefixes: HOME_SUB_PREFIXES,
      },
      ...(modulePrefs.subscriptions
        ? [{ to: "/discover", label: "订阅", shortLabel: "订阅", icon: Sparkles, mobilePrimary: true }]
        : []),
      { to: "/settings", label: "设置", shortLabel: "设置", icon: Settings, mobilePrimary: true },
    ]
  }, [modulePrefs.subscriptions])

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
    startServerEvents()
    return () => stopServerEvents()
  }, [])

  useEffect(() => {
    loadProfile()
    window.addEventListener("hexgate:profile-updated", loadProfile)
    return () => window.removeEventListener("hexgate:profile-updated", loadProfile)
  }, [loadProfile])

  const isSettingsRoute = location.pathname === "/settings" || location.pathname.startsWith("/settings/")
  const isMobileHomeSubRoute = HOME_SUB_PREFIXES.some(
    prefix => location.pathname === prefix || location.pathname.startsWith(`${prefix}/`)
  )
  const currentTitle = getRouteLabel(location.pathname)

  return (
    <div className="relative flex h-dvh w-full overflow-hidden bg-background text-foreground">
      {/* Desktop: Apple Podcasts Style Translucent Left Sidebar (lg and up) */}
      <aside
        aria-label="主导航"
        className="hg-sidebar-shell hidden w-[228px] shrink-0 flex-col border-r border-border lg:flex select-none"
      >
        {/* Brand */}
        <div className="flex h-13 shrink-0 items-center justify-between px-4">
          <NavLink to="/" className="group flex items-center gap-2.5 text-foreground">
            <span className="flex h-7 w-7 shrink-0 items-center justify-center rounded-[8px] bg-primary text-primary-foreground shadow-xs transition-transform duration-150 group-hover:scale-[1.04]">
              <HexgateLogo className="h-[15px] w-[15px] text-primary-foreground" />
            </span>
            <span className="text-[15px] font-bold tracking-[-0.025em]">Hexgate</span>
          </NavLink>
        </div>

        {/* Compact Apple Search Trigger */}
        <div className="px-3 pb-2">
          <button
            type="button"
            onClick={() => openCmdk(true)}
            className="flex h-8.5 w-full items-center justify-between gap-2 rounded-[10px] border border-transparent bg-secondary/80 px-2.5 text-[12.5px] text-muted-foreground transition-colors hover:border-border hover:bg-secondary hover:text-foreground cursor-pointer"
            aria-label="搜索页面或设置 (⌘K)"
          >
            <span className="flex items-center gap-2">
              <Search className="h-3.5 w-3.5" />
              <span>搜索</span>
            </span>
            <kbd className="rounded border border-border bg-background/80 px-1.5 py-0.2 font-mono text-[10px] text-muted-foreground">
              ⌘K
            </kbd>
          </button>
        </div>

        {/* Grouped Navigation — Single Brand Accent Icons */}
        <nav className="flex-1 overflow-y-auto px-2.5 py-2 space-y-4">
          {desktopGroups.map(group => (
            <div key={group.label}>
              <div className="px-2.5 pb-1 text-[11px] font-semibold tracking-[0.01em] text-muted-foreground/80">
                {group.label}
              </div>
              <div className="space-y-0.5">
                {group.items.map(item => {
                  const Icon = item.icon
                  const active = isPathActive(location.pathname, item.to, item.end)
                  return (
                    <NavLink
                      key={item.to}
                      to={item.to}
                      end={item.end}
                      aria-current={active ? "page" : undefined}
                      className={cn(
                        "flex h-9 items-center gap-2.5 rounded-[10px] px-2.5 text-[13.5px] transition-colors",
                        active
                          ? "bg-[var(--color-surface-active)] font-semibold text-foreground"
                          : "font-medium text-foreground/82 hover:bg-[var(--color-surface-hover)] hover:text-foreground"
                      )}
                    >
                      <Icon
                        className={cn("h-[16px] w-[16px] shrink-0 text-primary", !active && "opacity-90")}
                        strokeWidth={active ? 2.2 : 1.9}
                      />
                      <span className="min-w-0 flex-1 truncate">{item.label}</span>
                    </NavLink>
                  )
                })}
              </div>
            </div>
          ))}
        </nav>

        {/* Pinned Footer: Unified Settings + Admin Account */}
        <div className="shrink-0 space-y-1.5 border-t border-border p-2.5">
          <NavLink
            to="/settings"
            aria-current={isSettingsRoute ? "page" : undefined}
            className={cn(
              "flex h-9 items-center gap-2.5 rounded-[10px] px-2.5 text-[13.5px] transition-colors",
              isSettingsRoute
                ? "bg-[var(--color-surface-active)] font-semibold text-foreground"
                : "font-medium text-foreground/82 hover:bg-[var(--color-surface-hover)] hover:text-foreground"
            )}
          >
            <Settings
              className={cn("h-[16px] w-[16px] shrink-0 text-primary", !isSettingsRoute && "opacity-90")}
              strokeWidth={isSettingsRoute ? 2.2 : 1.9}
            />
            <span className="min-w-0 flex-1 truncate">系统设置</span>
            <kbd className="rounded border border-border bg-background/70 px-1.5 py-0.2 font-mono text-[10px] text-muted-foreground">
              ⌘,
            </kbd>
          </NavLink>

          <div className="pt-0.5">
            <AccountMenu
              profile={profile}
              fullWidth
              placement="top"
              onOpenAccountSettings={() => navigate("/settings/general")}
            />
          </div>
        </div>
      </aside>

      {/* Right Main Column */}
      <div
        className={cn(
          "flex min-w-0 flex-1 flex-col overflow-hidden",
          isSettingsRoute ? "hg-settings-stage bg-[var(--hg-settings-canvas)]" : "bg-background"
        )}
      >
        {/* Desktop Minimal Top Toolbar (Clean, Calm, No Live Capsule) */}
        <header className="hg-glass sticky top-0 z-30 hidden h-12 shrink-0 items-center justify-between border-b border-border/80 px-5 lg:flex">
          <div className="flex min-w-0 items-center gap-1.5">
            <button
              type="button"
              onClick={() => navigate(-1)}
              className="flex h-7.5 w-7.5 items-center justify-center rounded-lg text-muted-foreground transition-colors hover:bg-[var(--color-surface-hover)] hover:text-foreground cursor-pointer"
              aria-label="后退"
              title="后退"
            >
              <ChevronLeft className="h-4 w-4" />
            </button>
            <button
              type="button"
              onClick={() => navigate(1)}
              className="flex h-7.5 w-7.5 items-center justify-center rounded-lg text-muted-foreground transition-colors hover:bg-[var(--color-surface-hover)] hover:text-foreground cursor-pointer"
              aria-label="前进"
              title="前进"
            >
              <ChevronRight className="h-4 w-4" />
            </button>
            <span className="ml-1.5 truncate text-[13px] font-semibold text-muted-foreground">
              {currentTitle}
            </span>
          </div>

          <div className="flex shrink-0 items-center gap-2">
            <button
              type="button"
              onClick={() => openLinkSubmit(true)}
              className="inline-flex h-7.5 items-center gap-1.5 rounded-lg border border-border bg-surface px-2.5 text-[12.5px] font-medium text-foreground transition-colors hover:border-[var(--hg-hairline-strong)] hover:bg-secondary/60 cursor-pointer"
              title="智能链接提交（磁力 / ED2K / 种子 / 115 分享）"
            >
              <Link2 className="h-3.5 w-3.5 text-primary" />
              <span>链接提交</span>
            </button>
          </div>
        </header>

        {/* Mobile & Tablet Compact Header (< lg) */}
        <header className="hg-glass pt-safe sticky top-0 z-30 shrink-0 border-b border-border/80 lg:hidden">
          <div className="mx-auto flex h-12 w-full items-center justify-between gap-3 px-4">
            {isMobileHomeSubRoute ? (
              <button
                type="button"
                onClick={() => navigate("/")}
                className="inline-flex shrink-0 items-center gap-0.5 text-[14.5px] font-medium text-primary cursor-pointer"
              >
                <ChevronLeft className="h-4.5 w-4.5" />
                <span>主页</span>
              </button>
            ) : (
              <NavLink to="/" className="flex shrink-0 items-center gap-2 text-foreground">
                <span className="flex h-6.5 w-6.5 shrink-0 items-center justify-center rounded-[7px] bg-primary text-primary-foreground">
                  <HexgateLogo className="h-[14px] w-[14px] text-primary-foreground" />
                </span>
                <span className="text-[15px] font-bold tracking-[-0.025em]">Hexgate</span>
              </NavLink>
            )}

            {isMobileHomeSubRoute && (
              <span className="min-w-0 truncate text-[14.5px] font-semibold text-foreground">
                {currentTitle}
              </span>
            )}

            <div className="flex shrink-0 items-center gap-1.5">
              <button
                type="button"
                onClick={() => openCmdk(true)}
                className="flex h-8 w-8 items-center justify-center rounded-full bg-secondary/80 text-muted-foreground transition-colors hover:bg-secondary hover:text-foreground cursor-pointer"
                aria-label="搜索页面或设置 (⌘K)"
                title="搜索页面或设置 (⌘K)"
              >
                <Search className="h-3.5 w-3.5" />
              </button>

              <AccountMenu
                profile={profile}
                placement="bottom"
                onOpenAccountSettings={() => navigate("/settings/general")}
              />
            </div>
          </div>
        </header>

        {/* Main Scrollable Viewport — Dynamic Readable Width */}
        <main className="min-w-0 flex-1 overflow-y-auto overflow-x-hidden [-webkit-overflow-scrolling:touch]">
          <div
            key={location.pathname.split("/")[1] || "home"}
            className={cn(
              "mdy-page-enter mx-auto w-full px-4 pt-4 pb-[calc(var(--mobile-dock-clearance)+env(safe-area-inset-bottom,0px)+16px)] sm:px-6 lg:px-8 lg:pt-6 lg:pb-12",
              isSettingsRoute ? "max-w-[980px]" : "max-w-[1360px]"
            )}
          >
            <Outlet />
          </div>
        </main>
      </div>

      {/* Mobile Bottom Dock Only (3 items: 主页 / 订阅 / 设置) */}
      <MobileBottomDock items={mobileDockItems} />

      {cmdkMounted && (
        <Suspense fallback={null}>
          <CommandPalette
            open={cmdkOpen}
            onOpenChange={openCmdk}
            onOpenLinkSubmit={() => openLinkSubmit(true)}
          />
        </Suspense>
      )}

      {linkSubmitMounted && (
        <Suspense fallback={null}>
          <SmartLinkSubmitDialog
            open={linkSubmitOpen}
            onOpenChange={openLinkSubmit}
            onSubmitted={res => {
              window.dispatchEvent(new CustomEvent("hexgate:link-submitted", { detail: res }))
            }}
          />
        </Suspense>
      )}
    </div>
  )
}
