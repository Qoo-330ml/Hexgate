import { useCallback, useMemo, useState } from "react"
import { useNavigate, useParams } from "react-router-dom"
import {
  Bell,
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

type SettingsCategory = {
  id: SettingsSectionId
  label: string
  subtitle: string
  icon: LucideIcon
  color: string
  keywords: string
}

const CATEGORIES: SettingsCategory[] = [
  {
    id: "general",
    label: "通用与网络",
    subtitle: "本机地址、外网域名、出站代理与外部接口 API Key",
    icon: Globe,
    color: "#007aff",
    keywords: "ip host domain proxy webhook api key 网络 代理 外网 域名 通用",
  },
  {
    id: "emby",
    label: "Emby 与播放风控",
    subtitle: "主/附加 Emby 302 接入、预热与多 IP / 客户端风控规则",
    icon: Film,
    color: "#34c759",
    keywords: "emby 302 预热 删除联动 webhook 影子库 风控 ip 并发 客户端 白名单 monitor",
  },
  {
    id: "storage",
    label: "存储池与 115",
    subtitle: "115 主副号池扫码、流控同播策略与 WebDAV / OpenList 插件",
    icon: Cloud,
    color: "#30b0c7",
    keywords: "115 cookie 扫码 开放平台 openlist webdav qps 签到 秒传 同播 访客清理 存储池",
  },
  {
    id: "extensions",
    label: "资源源与下载器",
    subtitle: "网盘 / PT / 动漫 BT 资源源插件与 qBittorrent / Transmission 下载器",
    icon: Puzzle,
    color: "#5856d6",
    keywords: "source plugin downloader pansou tg pt anime mikan nyaa dmhy 动漫 qbittorrent transmission 插件 下载器 订阅源 硬链",
  },
  {
    id: "pipeline",
    label: "媒体管线规则",
    subtitle: "TMDB 刮削、STRM 全局参数、分享转存、上传任务与本地根目录",
    icon: Zap,
    color: "#ff9500",
    keywords: "tmdb fanart 刮削 strm 扩展名 延迟 整理 分享转存 上传 upload 根目录 local_roots",
  },
  {
    id: "hexpool",
    label: "HexPool 协作",
    subtitle: "HexPool 网关接入、协作配额与节点设置",
    icon: Network,
    color: "#af52de",
    keywords: "hexpool 协作 秒传 hub 网关 邀请码 共享 配额",
  },
  {
    id: "notify",
    label: "通知通道",
    subtitle: "事件订阅、SMTP 邮件、Bark、企业微信应用、Server 酱与 Webhook",
    icon: Bell,
    color: "#ff3b30",
    keywords: "notify notification smtp 邮件 bark serverchan 企微 webhook 推送 测试通知",
  },
  {
    id: "account",
    label: "管理员、外观与关于",
    subtitle: "浅色/深色外观、管理员账号密码、头像与 Hexgate 版本记录",
    icon: UserRound,
    color: "#636366",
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

  return (
    <div className="grid grid-cols-1 gap-4 sm:gap-5 lg:grid-cols-[240px_minmax(0,1fr)]">
      {/* Left macOS Sequoia Settings Rail */}
      <aside className="min-w-0 space-y-2.5 sm:space-y-3 lg:sticky lg:top-5 lg:self-start">
        <div className="relative">
          <Search className="pointer-events-none absolute left-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
          <input
            type="text"
            value={searchQuery}
            onChange={e => setSearchQuery(e.target.value)}
            placeholder="搜索设置（如 115 / 风控 / TMDB）"
            className="h-9.5 sm:h-9 w-full rounded-xl border border-border bg-card pl-8.5 pr-3 text-[13px] text-foreground shadow-xs outline-none transition-all placeholder:text-muted-foreground focus:border-primary focus:ring-2 focus:ring-ring"
          />
        </div>

        <nav className="hg-inset-group no-scrollbar flex gap-1 overflow-x-auto p-1.5 [-webkit-overflow-scrolling:touch] lg:flex-col">
          {CATEGORIES.map(cat => {
            const Icon = cat.icon
            const active = !searchQuery.trim() && cat.id === activeId
            return (
              <button
                key={cat.id}
                type="button"
                onClick={() => selectCategory(cat.id)}
                className={cn(
                  "flex shrink-0 items-center gap-2.5 rounded-xl px-2.5 py-2 text-left text-[13px] font-medium transition-all cursor-pointer lg:w-full",
                  active
                    ? "bg-primary text-primary-foreground shadow-xs"
                    : "text-foreground/85 hover:bg-[var(--color-surface-hover)] hover:text-foreground"
                )}
              >
                <span
                  className="flex h-6.5 w-6.5 shrink-0 items-center justify-center rounded-[7px] text-white shadow-xs"
                  style={{ backgroundColor: cat.color }}
                >
                  <Icon className="h-3.5 w-3.5" />
                </span>
                <span className="truncate">{cat.label}</span>
              </button>
            )
          })}
        </nav>
      </aside>

      {/* Right Settings Content Stage */}
      <section className="min-w-0 max-w-[1120px] space-y-5">
        {searchQuery.trim() ? (
          <div className="space-y-4">
            <div>
              <h1 className="text-[22px] font-bold tracking-[-0.025em] text-foreground">
                搜索 “{searchQuery.trim()}”
              </h1>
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
            <header className="flex items-center gap-3 sm:gap-3.5 pb-1">
              <span
                className="flex h-9 w-9 sm:h-10 sm:w-10 shrink-0 items-center justify-center rounded-xl text-white shadow-sm"
                style={{ backgroundColor: activeCategory.color }}
              >
                <ActiveIcon className="h-4.5 w-4.5 sm:h-5 sm:w-5" />
              </span>
              <div className="min-w-0">
                <h1 className="text-[19px] sm:text-[22px] font-bold tracking-[-0.025em] text-foreground">
                  {activeCategory.label}
                </h1>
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
  )
}
