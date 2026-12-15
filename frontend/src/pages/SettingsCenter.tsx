import { useCallback, useMemo, useState } from "react"
import { useNavigate, useParams } from "react-router-dom"
import {
  Bell,
  ChevronLeft,
  ChevronRight,
  Cloud,
  Film,
  Globe,
  Network,
  Puzzle,
  Search,
  UserRound,
  Zap,
  type LucideIcon,
} from "lucide-react"
import { SegmentedControl } from "@/components/ui/segmented-control"
import { cn } from "@/lib/utils"
import ConfigPage from "@/pages/Config"
import AccountPage from "@/pages/Account"
import PlaybackMonitorPage from "@/pages/PlaybackMonitor"
import HexPoolPage from "@/pages/HexPool"
import SourcePluginsPanel from "@/pages/subscriptions/SourcePluginsPanel"
import DownloadersPanel from "@/pages/subscriptions/DownloadersPanel"
import PipelineRulesPanel from "@/pages/settings/PipelineRulesPanel"
import AccountAndAboutPanel from "@/pages/settings/AccountAndAboutPanel"

export type SettingsSectionId =
  | "general"
  | "emby"
  | "storage"
  | "extensions"
  | "pipeline"
  | "hexpool"
  | "notify"
  | "account"

type SettingsGroupId = "core" | "media" | "system"

type SettingsCategory = {
  id: SettingsSectionId
  group: SettingsGroupId
  label: string
  subtitle: string
  icon: LucideIcon
  color: string
  keywords: string
}

const GROUPS: Array<{ id: SettingsGroupId; label: string }> = [
  { id: "core", label: "核心服务" },
  { id: "media", label: "媒体与扩展" },
  { id: "system", label: "系统与偏好" },
]

const CATEGORIES: SettingsCategory[] = [
  {
    id: "general",
    group: "core",
    label: "通用与网络",
    subtitle: "本机地址、外网域名、出站代理与外部接口 API Key",
    icon: Globe,
    color: "#1d62f0",
    keywords: "ip host domain proxy webhook api key 网络 代理 外网 域名 通用",
  },
  {
    id: "emby",
    group: "core",
    label: "Emby 与播放风控",
    subtitle: "主/附加 Emby 302 接入、预热与多 IP / 客户端风控规则",
    icon: Film,
    color: "#24a159",
    keywords: "emby 302 预热 删除联动 webhook 影子库 风控 ip 并发 客户端 白名单 monitor",
  },
  {
    id: "storage",
    group: "core",
    label: "存储池与 115",
    subtitle: "115 主副号池扫码、流控同播策略与 WebDAV / OpenList 插件",
    icon: Cloud,
    color: "#0ea5e9",
    keywords: "115 cookie 扫码 开放平台 openlist webdav qps 签到 秒传 同播 访客清理 存储池",
  },
  {
    id: "extensions",
    group: "media",
    label: "资源源与下载器",
    subtitle: "网盘 / PT / 动漫 BT 资源源插件与 qBittorrent / Transmission 下载器",
    icon: Puzzle,
    color: "#6d5dfc",
    keywords: "source plugin downloader pansou tg pt anime mikan nyaa dmhy 动漫 qbittorrent transmission 插件 下载器 订阅源 硬链",
  },
  {
    id: "pipeline",
    group: "media",
    label: "媒体管线规则",
    subtitle: "TMDB 刮削、STRM 全局参数、分享转存、上传任务与本地根目录",
    icon: Zap,
    color: "#f59e0b",
    keywords: "tmdb fanart 刮削 strm 扩展名 延迟 整理 分享转存 上传 upload 根目录 local_roots",
  },
  {
    id: "hexpool",
    group: "media",
    label: "HexPool 协作",
    subtitle: "HexPool 网关接入、协作配额与节点设置",
    icon: Network,
    color: "#a855f7",
    keywords: "hexpool 协作 秒传 hub 网关 邀请码 共享 配额",
  },
  {
    id: "notify",
    group: "system",
    label: "通知通道",
    subtitle: "事件订阅、SMTP 邮件、Bark、企业微信应用、Server 酱与 Webhook",
    icon: Bell,
    color: "#ef4444",
    keywords: "notify notification smtp 邮件 bark serverchan 企微 webhook 推送 测试通知",
  },
  {
    id: "account",
    group: "system",
    label: "管理员、外观与关于",
    subtitle: "浅色/深色外观、管理员账号密码、头像与 Hexgate 版本记录",
    icon: UserRound,
    color: "#64748b",
    keywords: "admin profile password avatar theme dark light about version 管理员 密码 头像 主题 外观 关于 版本",
  },
]

function EmbySettingsCombined() {
  const [embySubTab, setEmbySubTab] = useState<"server" | "risk">("server")
  return (
    <div className="space-y-5">
      <SegmentedControl
        value={embySubTab}
        onChange={setEmbySubTab}
        options={[
          { value: "server", label: "Emby 服务器与联动" },
          { value: "risk", label: "IP 与客户端风控规则" },
        ]}
        className="w-fit max-w-full overflow-x-auto"
      />
      {embySubTab === "server" ? <ConfigPage section="emby" /> : <PlaybackMonitorPage mode="rules" />}
    </div>
  )
}

function ExtensionsSettingsCombined() {
  const [extTab, setExtTab] = useState<"general" | "pt" | "downloaders">("general")
  const [sourceCounts, setSourceCounts] = useState<{ general: number; pt: number } | null>(null)
  const [downloaderCount, setDownloaderCount] = useState<number | null>(null)

  const handleSourceCounts = useCallback((counts: { general: number; pt: number }) => {
    setSourceCounts(counts)
  }, [])

  const handleDownloaderCount = useCallback((count: number) => {
    setDownloaderCount(count)
  }, [])

  const tabBar = (
    <SegmentedControl
      value={extTab}
      onChange={setExtTab}
      options={[
        {
          value: "general",
          label: sourceCounts ? `网盘与动漫源 (${sourceCounts.general})` : "网盘与动漫源",
        },
        {
          value: "pt",
          label: sourceCounts ? `PT 站点 (${sourceCounts.pt})` : "PT 站点",
        },
        {
          value: "downloaders",
          label: downloaderCount !== null ? `下载器与硬链 (${downloaderCount})` : "下载器与硬链",
        },
      ]}
      className="w-fit max-w-full overflow-x-auto"
    />
  )

  return (
    <div className="space-y-4">
      {extTab === "downloaders" ? (
        <DownloadersPanel tabBar={tabBar} onCountChange={handleDownloaderCount} />
      ) : (
        <SourcePluginsPanel view={extTab} tabBar={tabBar} onCountsChange={handleSourceCounts} />
      )}
    </div>
  )
}

export default function SettingsCenter() {
  const { section } = useParams<{ section?: string }>()
  const navigate = useNavigate()
  const [searchQuery, setSearchQuery] = useState("")

  const hasExplicitSection = Boolean(section && CATEGORIES.some(c => c.id === section))

  const activeId: SettingsSectionId = useMemo(() => {
    const found = CATEGORIES.find(c => c.id === section)
    return found ? found.id : "general"
  }, [section])

  const activeCategory = CATEGORIES.find(c => c.id === activeId) ?? CATEGORIES[0]

  const matchedCategories = useMemo(() => {
    const q = searchQuery.trim().toLowerCase()
    if (!q) return []
    return CATEGORIES.filter(
      c =>
        c.label.toLowerCase().includes(q) ||
        c.subtitle.toLowerCase().includes(q) ||
        c.keywords.toLowerCase().includes(q)
    )
  }, [searchQuery])

  const selectCategory = (id: SettingsSectionId) => {
    setSearchQuery("")
    navigate(`/settings/${id}`)
  }

  const ActiveIcon = activeCategory.icon
  const isSearching = Boolean(searchQuery.trim())

  return (
    <div className="space-y-5">
      {/* Top Heading (Visible on desktop & mobile Hub root) */}
      <div className={cn("flex flex-wrap items-end justify-between gap-3", hasExplicitSection && "hidden lg:flex")}>
        <div>
          <h1 className="text-[22px] sm:text-[26px] font-bold tracking-[-0.03em] text-foreground">
            设置中心
          </h1>
          <p className="mt-1 text-[12.5px] sm:text-[13px] text-muted-foreground">
            统一管理网络、Emby、115 存储池、资源源、管线规则与通知偏好
          </p>
        </div>
      </div>

      {/* Mobile Search Bar (When on Mobile Hub root) */}
      {!hasExplicitSection && (
        <div className="relative lg:hidden">
          <Search className="pointer-events-none absolute left-3.5 top-1/2 h-4 w-4 -translate-y-1/2 text-muted-foreground" />
          <input
            type="text"
            value={searchQuery}
            onChange={e => setSearchQuery(e.target.value)}
            placeholder="搜索设置（如 115 / 风控 / TMDB / 通知）"
            className="h-10.5 w-full rounded-2xl border border-border bg-card pl-10 pr-4 text-[14px] text-foreground shadow-[var(--hg-shadow-card)] outline-none transition-all placeholder:text-muted-foreground focus:border-primary focus:ring-2 focus:ring-ring"
          />
        </div>
      )}

      {/* Mobile Mediary Settings Hub (Grouped iOS/Mediary List) */}
      {!hasExplicitSection && !isSearching && (
        <div className="space-y-4 lg:hidden">
          {GROUPS.map(group => {
            const items = CATEGORIES.filter(c => c.group === group.id)
            return (
              <div key={group.id} className="space-y-2">
                <div className="px-2 text-[11px] font-semibold uppercase tracking-[0.06em] text-muted-foreground">
                  {group.label}
                </div>
                <div className="hg-inset-group divide-y divide-border/80">
                  {items.map(cat => {
                    const Icon = cat.icon
                    return (
                      <button
                        key={cat.id}
                        type="button"
                        onClick={() => selectCategory(cat.id)}
                        className="flex w-full items-center justify-between gap-3 px-4 py-3.5 text-left transition-colors active:bg-[var(--color-surface-hover)] cursor-pointer"
                      >
                        <div className="flex min-w-0 items-center gap-3">
                          <span
                            className="flex h-8 w-8 shrink-0 items-center justify-center rounded-[10px] text-white shadow-xs"
                            style={{ backgroundColor: cat.color }}
                          >
                            <Icon className="h-4 w-4" />
                          </span>
                          <div className="min-w-0">
                            <div className="text-[14px] font-semibold text-foreground">{cat.label}</div>
                            <div className="truncate text-[12px] text-muted-foreground">{cat.subtitle}</div>
                          </div>
                        </div>
                        <ChevronRight className="h-4 w-4 shrink-0 text-muted-foreground/75" />
                      </button>
                    )
                  })}
                </div>
              </div>
            )
          })}
        </div>
      )}

      {/* Desktop 2-Column Shell + Mobile Detail/Search Stage */}
      <div className="grid grid-cols-1 gap-6 lg:grid-cols-[232px_minmax(0,1fr)] lg:items-start">
        {/* Desktop Left Mediary Grouped Sidebar */}
        <aside className="hidden min-w-0 space-y-3 lg:sticky lg:top-6 lg:block">
          <div className="relative">
            <Search className="pointer-events-none absolute left-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
            <input
              type="text"
              value={searchQuery}
              onChange={e => setSearchQuery(e.target.value)}
              placeholder="搜索设置..."
              className="h-9.5 w-full rounded-xl border border-border bg-card pl-8.5 pr-3 text-[13px] text-foreground shadow-[var(--hg-shadow-card)] outline-none transition-all placeholder:text-muted-foreground focus:border-primary focus:ring-2 focus:ring-ring"
            />
          </div>

          <nav className="space-y-3">
            {GROUPS.map(group => {
              const items = CATEGORIES.filter(c => c.group === group.id)
              return (
                <div key={group.id} className="space-y-1">
                  <div className="px-3 pb-1 text-[11px] font-semibold uppercase tracking-[0.06em] text-muted-foreground/80">
                    {group.label}
                  </div>
                  {items.map(cat => {
                    const Icon = cat.icon
                    const active = !isSearching && cat.id === activeId
                    return (
                      <button
                        key={cat.id}
                        type="button"
                        onClick={() => selectCategory(cat.id)}
                        className={cn(
                          "flex w-full items-center gap-2.5 rounded-xl px-2.5 py-2 text-left text-[13.5px] transition-all cursor-pointer",
                          active
                            ? "bg-[var(--color-surface-active)] font-semibold text-primary"
                            : "font-medium text-muted-foreground hover:bg-card hover:text-foreground"
                        )}
                      >
                        <span
                          className="flex h-6.5 w-6.5 shrink-0 items-center justify-center rounded-[8px] text-white shadow-xs"
                          style={{ backgroundColor: cat.color }}
                        >
                          <Icon className="h-3.5 w-3.5" />
                        </span>
                        <span className="truncate">{cat.label}</span>
                      </button>
                    )
                  })}
                </div>
              )
            })}
          </nav>
        </aside>

        {/* Right Settings Stage */}
        <section
          className={cn(
            "min-w-0 max-w-[1040px] space-y-5",
            !hasExplicitSection && !isSearching && "hidden lg:block"
          )}
        >
          {isSearching ? (
            <div className="space-y-4">
              <div>
                <h2 className="text-[20px] font-bold tracking-[-0.025em] text-foreground">
                  搜索 “{searchQuery.trim()}”
                </h2>
                <p className="mt-1 text-[13px] text-muted-foreground">
                  找到 {matchedCategories.length} 个相关设置分区，点击即可直达
                </p>
              </div>
              <div className="hg-inset-group divide-y divide-border">
                {matchedCategories.length === 0 ? (
                  <div className="p-8 text-center text-[13px] text-muted-foreground">
                    未找到匹配的设置项，试试“115”、“Emby”、“风控”、“TMDB”或“通知”。
                  </div>
                ) : (
                  matchedCategories.map(cat => {
                    const Icon = cat.icon
                    return (
                      <button
                        key={cat.id}
                        type="button"
                        onClick={() => selectCategory(cat.id)}
                        className="flex w-full items-center justify-between gap-4 p-4 text-left transition-colors hover:bg-[var(--color-surface-hover)] cursor-pointer"
                      >
                        <div className="flex min-w-0 items-center gap-3.5">
                          <span
                            className="flex h-9 w-9 shrink-0 items-center justify-center rounded-xl text-white shadow-xs"
                            style={{ backgroundColor: cat.color }}
                          >
                            <Icon className="h-4.5 w-4.5" />
                          </span>
                          <div className="min-w-0">
                            <div className="text-[14px] font-semibold text-foreground">{cat.label}</div>
                            <div className="truncate text-xs text-muted-foreground">{cat.subtitle}</div>
                          </div>
                        </div>
                        <ChevronRight className="h-4 w-4 shrink-0 text-muted-foreground" />
                      </button>
                    )
                  })
                )}
              </div>
            </div>
          ) : (
            <>
              {/* Mobile Back Button to Settings Hub */}
              <button
                type="button"
                onClick={() => navigate("/settings")}
                className="inline-flex items-center gap-1 rounded-full border border-border bg-card px-3 py-1.5 text-[12.5px] font-medium text-muted-foreground transition-colors hover:text-foreground lg:hidden cursor-pointer"
              >
                <ChevronLeft className="h-3.5 w-3.5" />
                返回设置中心
              </button>

              <header className="flex items-center gap-3.5 pb-1">
                <span
                  className="flex h-10 w-10 shrink-0 items-center justify-center rounded-[12px] text-white shadow-sm"
                  style={{ backgroundColor: activeCategory.color }}
                >
                  <ActiveIcon className="h-5 w-5" />
                </span>
                <div className="min-w-0">
                  <h2 className="text-[19px] sm:text-[21px] font-bold tracking-[-0.025em] text-foreground">
                    {activeCategory.label}
                  </h2>
                  <p className="mt-0.5 text-[12.5px] sm:text-[13px] text-muted-foreground">{activeCategory.subtitle}</p>
                </div>
              </header>

              {activeId === "general" && <ConfigPage section="system" />}
              {activeId === "emby" && <EmbySettingsCombined />}
              {activeId === "storage" && <AccountPage embedded />}
              {activeId === "extensions" && <ExtensionsSettingsCombined />}
              {activeId === "pipeline" && <PipelineRulesPanel />}
              {activeId === "hexpool" && <HexPoolPage mode="settings" />}
              {activeId === "notify" && <ConfigPage section="notification" />}
              {activeId === "account" && <AccountAndAboutPanel />}
            </>
          )}
        </section>
      </div>
    </div>
  )
}
