import { Suspense, lazy, useCallback, useEffect, useMemo, useState } from "react"
import { useNavigate, useParams, useSearchParams } from "react-router-dom"
import {
  Bell,
  ChevronLeft,
  ChevronRight,
  Cloud,
  CreditCard,
  Download,
  Globe,
  Puzzle,
  ScrollText,
  Search,
  Tv,
  Workflow,
  type LucideIcon,
} from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { SegmentedControl } from "@/components/ui/segmented-control"
import { Switch } from "@/components/ui/switch"
import { cn } from "@/lib/utils"
import { useUiModulePrefs } from "@/lib/uiModules"
import { useLayoutContext } from "@/lib/layoutContext"

const ConfigPage = lazy(() => import("@/pages/Config"))
const PlaybackMonitorPage = lazy(() => import("@/pages/PlaybackMonitor"))
const SourcePluginsPanel = lazy(() => import("@/pages/subscriptions/SourcePluginsPanel"))
const DownloadersPanel = lazy(() => import("@/pages/subscriptions/DownloadersPanel"))
const PluginPackagesPanel = lazy(() => import("@/pages/settings/PluginPackagesPanel"))
const AccountAndAboutPanel = lazy(() => import("@/pages/settings/AccountAndAboutPanel"))

function SettingsPanelFallback() {
  return (
    <div className="animate-pulse space-y-4">
      <div className="h-28 rounded-[12px] bg-[var(--hg-settings-group)]" />
      <div className="h-44 rounded-[12px] bg-[var(--hg-settings-group)]" />
    </div>
  )
}

export type SettingsSectionId =
  | "general"
  | "emby"
  | "notify"
  | "extensions"

type SettingsCategory = {
  id: SettingsSectionId
  label: string
  subtitle: string
  icon: LucideIcon
  keywords: string
}

type MobileOpsEntry = {
  to: string
  label: string
  subtitle: string
  icon: LucideIcon
  keywords: string
}

type SettingsSearchShortcut = {
  label: string
  desc: string
  icon: LucideIcon
  targetPath: string
  keywords: string
}

const MOBILE_OPS_ENTRIES: MobileOpsEntry[] = [
  {
    to: "/emby",
    label: "Emby",
    subtitle: "活跃审计 · 直链缓存 · 片头片尾 · 用户",
    icon: Tv,
    keywords: "emby 播放 活跃 审计 直链 缓存 片头 片尾 用户",
  },
  {
    to: "/storage",
    label: "存储与文件",
    subtitle: "115 号池扫码 · 网盘插件 · 文件管理",
    icon: Cloud,
    keywords: "storage 115 网盘 号池 扫码 cookie webdav 文件管理 云端",
  },
  {
    to: "/pipeline",
    label: "媒体管线",
    subtitle: "STRM 生成 · 识别整理 · 上传监控",
    icon: Workflow,
    keywords: "pipeline strm 生成 识别 整理 上传 监控 刮削",
  },
  {
    to: "/downloaders",
    label: "下载器",
    subtitle: "qBittorrent / Transmission 任务管理",
    icon: Download,
    keywords: "downloader qbittorrent transmission 下载器 种子 做种 龟速",
  },
  {
    to: "/payments",
    label: "支付与积分",
    subtitle: "套餐商品 · 订单流水 · 积分运营",
    icon: CreditCard,
    keywords: "payment 支付 套餐 订单 积分 对账 易支付 退款",
  },
  {
    to: "/logs",
    label: "系统日志",
    subtitle: "实时日志追踪与异常排查",
    icon: ScrollText,
    keywords: "logs 日志 报错 异常 调试 排查",
  },
]

const CATEGORIES: SettingsCategory[] = [
  {
    id: "general",
    label: "基础与偏好",
    subtitle: "网络接入、TMDB 密钥、外观主题、管理员凭据与版本",
    icon: Globe,
    keywords: "ip host domain proxy webhook api key tmdb admin profile password avatar theme dark light about version 网络 代理 域名 管理员 密码 头像 主题 关于",
  },
  {
    id: "emby",
    label: "Emby 接入与风控",
    subtitle: "Emby 服务器接入、302 预热、删除联动、影子库与并发/IP 风控",
    icon: Tv,
    keywords: "emby 302 预热 删除联动 webhook 影子库 风控 ip 并发 客户端 白名单 rules config 接入 服务器",
  },
  {
    id: "notify",
    label: "通知通道",
    subtitle: "事件点选、Bark、企业微信应用、Server 酱、Webhook 与 SMTP",
    icon: Bell,
    keywords: "notify notification smtp 邮件 bark serverchan 企微 webhook 推送 测试通知",
  },
  {
    id: "extensions",
    label: "扩展与协作",
    subtitle: "主导航模块显隐、资源源顺位、下载器与外置插件管理",
    icon: Puzzle,
    keywords: "source plugin downloader pansou tg pt anime mikan nyaa dmhy 动漫 qbittorrent transmission hexpool 协作 插件 下载器 订阅源 模块 排序 优先级 上传 链接 安装",
  },
]

const SEARCH_SHORTCUTS: SettingsSearchShortcut[] = [
  ...MOBILE_OPS_ENTRIES.map(op => ({
    label: op.label,
    desc: `运维与资料库 · ${op.subtitle}`,
    icon: op.icon,
    targetPath: op.to,
    keywords: op.keywords,
  })),
  { label: "网络接入、代理与 TMDB 密钥", desc: "系统配置 · 基础与偏好", icon: Globe, targetPath: "/settings/general", keywords: "ip host domain proxy tmdb webhook api key 网络 代理 域名 刮削" },
  { label: "管理员账号、密码与外观主题", desc: "系统配置 · 基础与偏好", icon: Globe, targetPath: "/settings/general", keywords: "admin profile password avatar theme dark light about version 管理员 密码 头像 主题 深色 浅色 关于" },
  { label: "Emby 服务器、302 预热与删除联动", desc: "系统配置 · Emby 接入与风控", icon: Tv, targetPath: "/settings/emby", keywords: "emby server 302 预热 删除联动 webhook 影子库" },
  { label: "播放并发限制与异地 IP 风控规则", desc: "系统配置 · Emby 接入与风控", icon: Tv, targetPath: "/settings/emby", keywords: "风控 ip 并发 客户端 白名单 拦截 risk concurrent" },
  { label: "Bark / 企微 / SMTP / Webhook 通知", desc: "系统配置 · 通知通道", icon: Bell, targetPath: "/settings/notify", keywords: "notify bark wechat 企微 smtp 邮件 serverchan webhook 推送" },
  { label: "资源订阅源与 HexPool 协作", desc: "系统配置 · 扩展与协作", icon: Puzzle, targetPath: "/settings/extensions?tab=sources", keywords: "source pansou tg pt anime mikan nyaa hexpool 订阅源 协作 秒传" },
  { label: "下载器实例与硬链规则（qB / TR）", desc: "系统配置 · 扩展与协作", icon: Puzzle, targetPath: "/settings/extensions?tab=downloaders", keywords: "downloader qbittorrent transmission 下载器 硬链" },
  { label: "外置插件包上传与链接安装", desc: "系统配置 · 扩展与协作", icon: Puzzle, targetPath: "/settings/extensions?tab=packages", keywords: "plugin package 插件 外置 上传 安装" },
]

function resolveSectionId(raw?: string): { id: SettingsSectionId; explicit: boolean; openHexPool?: boolean } {
  if (!raw) return { id: "general", explicit: false }
  if (raw === "account") return { id: "general", explicit: true }
  if (raw === "hexpool") return { id: "extensions", explicit: true, openHexPool: true }
  const found = CATEGORIES.find(c => c.id === raw)
  return found ? { id: found.id, explicit: true } : { id: "general", explicit: false }
}

function GeneralSettingsCombined() {
  return (
    <div className="space-y-6">
      <ConfigPage section="system" />
      <AccountAndAboutPanel />
    </div>
  )
}

function EmbyConfigAndRules() {
  return (
    <ConfigPage
      section="emby"
      renderAfter={({ config, updateConfig, savedTick }) => (
        <Suspense fallback={<SettingsPanelFallback />}>
          <PlaybackMonitorPage
            mode="rules"
            externalConfig={config}
            onExternalUpdateConfig={updateConfig}
            externalSavedTick={savedTick}
          />
        </Suspense>
      )}
    />
  )
}

type ExtensionsTab = "sources" | "downloaders" | "packages"

function parseExtensionsTab(raw: string | null | undefined, fallback: ExtensionsTab = "sources"): ExtensionsTab {
  if (raw === "downloaders") return "downloaders"
  if (raw === "packages" || raw === "plugins") return "packages"
  if (raw === "sources" || raw === "general" || raw === "pt" || raw === "hexpool") return "sources"
  return fallback
}

function ExtensionsSettingsCombined({ initialOpenHexPool = false }: { initialOpenHexPool?: boolean }) {
  const [searchParams, setSearchParams] = useSearchParams()
  const [modulePrefs, updateModulePrefs] = useUiModulePrefs()
  const [extTab, setExtTab] = useState<ExtensionsTab>(() => parseExtensionsTab(searchParams.get("tab"), "sources"))
  const [sourceCount, setSourceCount] = useState<number | null>(null)
  const [downloaderCount, setDownloaderCount] = useState<number | null>(null)
  const [packageCount, setPackageCount] = useState<number | null>(null)

  const shouldOpenHexPool = initialOpenHexPool || searchParams.get("tab") === "hexpool"

  useEffect(() => {
    const paramTab = searchParams.get("tab")
    if (paramTab) {
      setExtTab(parseExtensionsTab(paramTab, "sources"))
    } else {
      setExtTab("sources")
    }
  }, [searchParams])

  const handleTabChange = (next: ExtensionsTab) => {
    setExtTab(next)
    setSearchParams({ tab: next }, { replace: true })
  }

  const handleSourceCount = useCallback((count: number) => {
    setSourceCount(count)
  }, [])

  const handleDownloaderCount = useCallback((count: number) => {
    setDownloaderCount(count)
  }, [])

  const handlePackageCount = useCallback((count: number) => {
    setPackageCount(count)
  }, [])

  const tabBar = (
    <SegmentedControl
      value={extTab}
      onChange={handleTabChange}
      options={[
        {
          value: "sources",
          label: (
            <>
              <span className="sm:hidden">资源源{sourceCount !== null ? ` (${sourceCount})` : ""}</span>
              <span className="hidden sm:inline">{sourceCount !== null ? `资源源 (${sourceCount})` : "资源源"}</span>
            </>
          ),
        },
        {
          value: "downloaders",
          label: (
            <>
              <span className="sm:hidden">下载器{downloaderCount !== null ? ` (${downloaderCount})` : ""}</span>
              <span className="hidden sm:inline">{downloaderCount !== null ? `下载器与硬链 (${downloaderCount})` : "下载器与硬链"}</span>
            </>
          ),
        },
        {
          value: "packages",
          label: (
            <>
              <span className="sm:hidden">插件包{packageCount !== null ? ` (${packageCount})` : ""}</span>
              <span className="hidden sm:inline">{packageCount !== null ? `插件包管理 (${packageCount})` : "插件包管理"}</span>
            </>
          ),
        },
      ]}
      className="w-fit max-w-full overflow-x-auto"
    />
  )

  return (
    <div className="space-y-5">
      {/* Apple Inset Grouped Module Visibility Toggle */}
      <section className="space-y-2">
        <div className="px-3 text-[12px] font-medium text-muted-foreground">主导航模块显隐</div>
        <div className="hg-inset-group divide-y divide-border">
          <label className="flex cursor-pointer items-center justify-between gap-4 px-4 py-3.5">
            <div className="min-w-0">
              <div className="flex items-center gap-2">
                <span className="text-[14px] font-medium text-foreground">资源订阅与追更</span>
                <Badge variant={modulePrefs.subscriptions ? "success" : "outline"}>
                  {modulePrefs.subscriptions ? "已显示" : "已隐藏"}
                </Badge>
              </div>
              <div className="mt-0.5 text-xs text-muted-foreground">关闭后从侧边栏与移动端底栏隐藏订阅入口，不影响已有配置</div>
            </div>
            <Switch
              checked={modulePrefs.subscriptions}
              onCheckedChange={v => updateModulePrefs({ subscriptions: v })}
            />
          </label>
        </div>
      </section>

      <div className="space-y-4">
        <Suspense fallback={<SettingsPanelFallback />}>
          {extTab === "downloaders" ? (
            <DownloadersPanel tabBar={tabBar} onCountChange={handleDownloaderCount} />
          ) : extTab === "packages" ? (
            <PluginPackagesPanel tabBar={tabBar} onCountChange={handlePackageCount} />
          ) : (
            <SourcePluginsPanel
              tabBar={tabBar}
              initialOpenHexPool={shouldOpenHexPool}
              onTotalCountChange={handleSourceCount}
            />
          )}
        </Suspense>
      </div>
    </div>
  )
}

export default function SettingsCenter({ forcedSection }: { forcedSection?: SettingsSectionId } = {}) {
  const { section } = useParams<{ section?: string }>()
  const navigate = useNavigate()
  const layoutCtx = useLayoutContext()
  const [searchQuery, setSearchQuery] = useState("")

  const resolved = useMemo(() => resolveSectionId(forcedSection ?? section), [forcedSection, section])
  const activeId = resolved.id
  const hasExplicitSection = resolved.explicit
  const activeCategory = CATEGORIES.find(c => c.id === activeId) ?? CATEGORIES[0]

  const matchedShortcuts = useMemo(() => {
    const q = searchQuery.trim().toLowerCase()
    if (!q) return []
    return SEARCH_SHORTCUTS.filter(
      item =>
        item.label.toLowerCase().includes(q) ||
        item.desc.toLowerCase().includes(q) ||
        item.keywords.toLowerCase().includes(q)
    )
  }, [searchQuery])

  const selectCategory = (id: SettingsSectionId) => {
    setSearchQuery("")
    navigate(`/settings/${id}`)
  }

  const openShortcut = (path: string) => {
    setSearchQuery("")
    navigate(path)
  }

  const isSearching = Boolean(searchQuery.trim())
  const profileName = layoutCtx?.profile.display_name || "admin"
  const profileInitials = profileName.slice(0, 2).toUpperCase()
  const profileAvatar = layoutCtx?.profile.avatar_url

  return (
    <div className="space-y-5">
      {/* Apple System Settings Header + Unified Live Search */}
      <div
        className={cn(
          "flex flex-col gap-3 sm:flex-row sm:items-end sm:justify-between",
          hasExplicitSection && "hidden lg:flex"
        )}
      >
        <div className="min-w-0">
          <h1 className="hg-page-title">系统设置</h1>
          <p className="mt-1 hidden text-[13px] text-muted-foreground lg:block">
            所有系统参数、风控策略、通知与扩展统一集中管理
          </p>
        </div>

        <div className="relative w-full sm:w-68">
          <Search className="pointer-events-none absolute left-3 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" />
          <input
            type="search"
            value={searchQuery}
            onChange={e => setSearchQuery(e.target.value)}
            placeholder="搜索运维页或配置（115 / 302 / TMDB / Bark）"
            className="h-9 w-full rounded-[10px] bg-black/[0.06] pl-9 pr-3 text-[13.5px] text-foreground outline-none transition-colors placeholder:text-muted-foreground focus:bg-[var(--hg-settings-group)] focus:ring-2 focus:ring-ring dark:bg-white/[0.1] dark:focus:bg-[var(--hg-settings-group)]"
          />
        </div>
      </div>

      {/* Desktop Top Apple Segmented Category Bar (ZERO Double Sidebar) */}
      {!isSearching && (
        <nav
          aria-label="设置分类"
          className="hidden lg:grid grid-cols-4 gap-1 rounded-[10px] bg-black/[0.06] p-[3px] dark:bg-white/[0.09]"
        >
          {CATEGORIES.map(cat => {
            const Icon = cat.icon
            const active = cat.id === activeId
            return (
              <button
                key={cat.id}
                type="button"
                onClick={() => selectCategory(cat.id)}
                aria-current={active ? "page" : undefined}
                className={cn(
                  "flex h-8.5 items-center justify-center gap-2 rounded-[7px] px-3 text-[13px] transition-all cursor-pointer",
                  active
                    ? "bg-white font-semibold text-foreground shadow-[0_1px_3px_rgba(0,0,0,0.12)] dark:bg-[#3a3a3c]"
                    : "font-medium text-muted-foreground hover:text-foreground"
                )}
              >
                <Icon className={cn("h-3.5 w-3.5 shrink-0", active ? "text-primary" : "text-muted-foreground")} strokeWidth={active ? 2.2 : 1.9} />
                <span className="truncate">{cat.label}</span>
              </button>
            )
          })}
        </nav>
      )}

      {/* Mobile Native iOS Settings Root: Profile Card + 运维与资料库 (6) + 系统配置 (4) */}
      {!hasExplicitSection && !isSearching && (
        <div className="space-y-6 lg:hidden">
          {/* Group 0: Admin Profile Card */}
          <div className="hg-inset-group">
            <button
              type="button"
              onClick={() => selectCategory("general")}
              className="flex w-full items-center justify-between gap-3 px-4 py-3.5 text-left transition-colors active:bg-[var(--color-surface-hover)] cursor-pointer"
            >
              <div className="flex min-w-0 items-center gap-3.5">
                {profileAvatar && profileAvatar !== "/avater.jpg" ? (
                  <img
                    src={profileAvatar}
                    alt={profileName}
                    className="h-12 w-12 shrink-0 rounded-full object-cover ring-1 ring-black/10 dark:ring-white/15"
                    onError={event => {
                      event.currentTarget.onerror = null
                      event.currentTarget.src = "/avater.jpg"
                    }}
                  />
                ) : (
                  <span className="flex h-12 w-12 shrink-0 items-center justify-center rounded-full bg-primary text-[16px] font-semibold text-primary-foreground">
                    {profileInitials}
                  </span>
                )}
                <div className="min-w-0">
                  <div className="truncate text-[16px] font-semibold text-foreground">{profileName}</div>
                  <div className="truncate text-[12.5px] text-muted-foreground">管理员凭据 · 外观主题 · 关于 Hexgate</div>
                </div>
              </div>
              <ChevronRight className="h-4.5 w-4.5 shrink-0 text-muted-foreground/60" />
            </button>
          </div>

          {/* Group 1: 运维与资料库 (Moved out of Mobile Home for Apple Podcasts Purity) */}
          <section className="space-y-2">
            <div className="px-3 text-[12px] font-medium text-muted-foreground">运维与资料库</div>
            <div className="hg-inset-group divide-y divide-border/80">
              {MOBILE_OPS_ENTRIES.map(entry => {
                const Icon = entry.icon
                return (
                  <button
                    key={entry.to}
                    type="button"
                    onClick={() => navigate(entry.to)}
                    className="flex w-full items-center justify-between gap-3 px-4 py-3 text-left transition-colors active:bg-[var(--color-surface-hover)] cursor-pointer"
                  >
                    <div className="flex min-w-0 items-center gap-3">
                      <Icon className="h-[19px] w-[19px] shrink-0 text-primary" strokeWidth={1.9} />
                      <div className="min-w-0">
                        <div className="text-[14.5px] font-medium text-foreground">{entry.label}</div>
                        <div className="truncate text-[12px] text-muted-foreground">{entry.subtitle}</div>
                      </div>
                    </div>
                    <ChevronRight className="h-4.5 w-4.5 shrink-0 text-muted-foreground/60" />
                  </button>
                )
              })}
            </div>
          </section>

          {/* Group 2: 系统配置 */}
          <section className="space-y-2">
            <div className="px-3 text-[12px] font-medium text-muted-foreground">系统配置</div>
            <div className="hg-inset-group divide-y divide-border/80">
              {CATEGORIES.map(cat => {
                const Icon = cat.icon
                return (
                  <button
                    key={cat.id}
                    type="button"
                    onClick={() => selectCategory(cat.id)}
                    className="flex w-full items-center justify-between gap-3 px-4 py-3 text-left transition-colors active:bg-[var(--color-surface-hover)] cursor-pointer"
                  >
                    <div className="flex min-w-0 items-center gap-3">
                      <Icon className="h-[19px] w-[19px] shrink-0 text-primary" strokeWidth={1.9} />
                      <div className="min-w-0">
                        <div className="text-[14.5px] font-medium text-foreground">{cat.label}</div>
                        <div className="truncate text-[12px] text-muted-foreground">{cat.subtitle}</div>
                      </div>
                    </div>
                    <ChevronRight className="h-4.5 w-4.5 shrink-0 text-muted-foreground/60" />
                  </button>
                )
              })}
            </div>
            <p className="px-3 pt-1 text-[12px] text-muted-foreground">
              所有设置修改自动生效；移动端运维入口与系统配置均集中在此处统一管理。
            </p>
          </section>
        </div>
      )}

      {/* Search Results (Both Desktop & Mobile — Covers Both Ops Pages & Config Sections) */}
      {isSearching ? (
        <div className="space-y-2">
          <div className="px-3 text-[12px] text-muted-foreground">
            搜索 “{searchQuery.trim()}” 找到 {matchedShortcuts.length} 项
          </div>
          <div className="hg-inset-group divide-y divide-border/80">
            {matchedShortcuts.length === 0 ? (
              <div className="p-8 text-center text-[13px] text-muted-foreground">
                未找到匹配项，试试“115”、“日志”、“302”、“TMDB”、“风控”、“Bark”或“下载器”。
              </div>
            ) : (
              matchedShortcuts.map(item => {
                const Icon = item.icon
                return (
                  <button
                    key={`${item.targetPath}-${item.label}`}
                    type="button"
                    onClick={() => openShortcut(item.targetPath)}
                    className="flex w-full items-center justify-between gap-4 px-4 py-3 text-left transition-colors hover:bg-[var(--color-surface-hover)] cursor-pointer"
                  >
                    <div className="flex min-w-0 items-center gap-3">
                      <Icon className="h-[18px] w-[18px] shrink-0 text-primary" strokeWidth={1.9} />
                      <div className="min-w-0">
                        <div className="text-[14px] font-medium text-foreground">{item.label}</div>
                        <div className="truncate text-xs text-muted-foreground">{item.desc}</div>
                      </div>
                    </div>
                    <ChevronRight className="h-4 w-4 shrink-0 text-muted-foreground/60" />
                  </button>
                )
              })
            )}
          </div>
        </div>
      ) : (
        /* Active Section Content */
        <section
          className={cn(
            "min-w-0 space-y-5",
            !hasExplicitSection && "hidden lg:block"
          )}
        >
          {/* Mobile Push-View Back Bar */}
          <div className="lg:hidden">
            <button
              type="button"
              onClick={() => navigate("/settings")}
              className="inline-flex items-center gap-0.5 text-[15px] font-medium text-primary cursor-pointer"
            >
              <ChevronLeft className="h-5 w-5 -ml-1" />
              <span>系统设置</span>
            </button>
          </div>

          <header className="space-y-0.5">
            <h2 className="text-[24px] sm:text-[26px] font-bold tracking-[-0.03em] text-foreground">
              {activeCategory.label}
            </h2>
            <p className="text-[12.5px] text-muted-foreground">{activeCategory.subtitle}</p>
          </header>

          <Suspense fallback={<SettingsPanelFallback />}>
            {activeId === "general" && <GeneralSettingsCombined />}
            {activeId === "emby" && <EmbyConfigAndRules />}
            {activeId === "notify" && <ConfigPage section="notification" />}
            {activeId === "extensions" && <ExtensionsSettingsCombined initialOpenHexPool={Boolean(resolved.openHexPool)} />}
          </Suspense>
        </section>
      )}
    </div>
  )
}
