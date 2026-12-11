import { useEffect, useMemo, useRef, useState } from "react"
import { useNavigate } from "react-router-dom"
import {
  Bell,
  Cloud,
  Film,
  FolderOpen,
  Globe,
  LayoutDashboard,
  Moon,
  Network,
  Puzzle,
  ScrollText,
  Search,
  Settings,
  Sparkles,
  Sun,
  Tv,
  UserRound,
  Workflow,
  Zap,
  type LucideIcon,
} from "lucide-react"
import { useTheme } from "@/lib/theme"
import { cn } from "@/lib/utils"

type CommandItem = {
  id: string
  label: string
  group: string
  icon: LucideIcon
  keywords?: string
  run: () => void
}

type CommandPaletteProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
}

export default function CommandPalette({ open, onOpenChange }: CommandPaletteProps) {
  const navigate = useNavigate()
  const { colorMode, setColorMode } = useTheme()
  const [query, setQuery] = useState("")
  const [selectedIndex, setSelectedIndex] = useState(0)
  const inputRef = useRef<HTMLInputElement>(null)

  const isDark =
    colorMode === "dark" ||
    (colorMode === "system" &&
      typeof window !== "undefined" &&
      window.matchMedia("(prefers-color-scheme: dark)").matches)

  const commands = useMemo<CommandItem[]>(() => {
    const go = (path: string) => () => {
      onOpenChange(false)
      navigate(path)
    }
    return [
      { id: "nav-home", label: "总览", group: "工作台", icon: LayoutDashboard, keywords: "dashboard overview 首页 控制台", run: go("/") },
      { id: "nav-emby", label: "Emby 媒体（实时播放 · 用户）", group: "工作台", icon: Tv, keywords: "emby monitor users 监控 用户 活跃", run: go("/emby") },
      { id: "nav-discover", label: "订阅与协作（资源订阅 · HexPool）", group: "媒体流", icon: Sparkles, keywords: "subscriptions hexpool 追更 订阅 秒传 协作", run: go("/discover") },
      { id: "nav-pipeline", label: "媒体管线（STRM · 识别整理 · 上传）", group: "媒体流", icon: Workflow, keywords: "strm organizer upload 整理 上传 管线", run: go("/pipeline") },
      { id: "nav-files", label: "文件管理（本地目录 · 云端存储）", group: "媒体流", icon: FolderOpen, keywords: "files 文件 管理 网盘 本地", run: go("/files") },
      { id: "nav-logs", label: "系统日志（实时追踪 · 异常排查）", group: "媒体流", icon: ScrollText, keywords: "logs 日志 调试 报错 追踪", run: go("/logs") },

      { id: "set-root", label: "打开设置中心", group: "设置中心", icon: Settings, keywords: "settings config 设置 配置", run: go("/settings") },
      { id: "set-general", label: "设置 · 通用与网络（IP / 域名 / 代理 / API Key）", group: "设置中心", icon: Globe, keywords: "ip host domain proxy webhook api key 网络 代理 域名", run: go("/settings/general") },
      { id: "set-emby", label: "设置 · Emby 与播放风控（302 / 预热 / 多 IP / 客户端）", group: "设置中心", icon: Film, keywords: "emby 302 预热 删除 风控 ip 并发 客户端 白名单 monitor", run: go("/settings/emby") },
      { id: "set-storage", label: "设置 · 存储池与 115（Cookie / 开放平台 / WebDAV / OpenList）", group: "设置中心", icon: Cloud, keywords: "115 cookie 扫码 openlist webdav storage 存储池 qps 签到 同播", run: go("/settings/storage") },
      { id: "set-extensions", label: "设置 · 资源源与下载器（PT / 网盘 / 动漫 BT / qB / TR）", group: "设置中心", icon: Puzzle, keywords: "source plugin downloader pansou tg pt anime mikan nyaa dmhy 动漫 qbittorrent transmission 插件 下载器 规则组", run: go("/settings/extensions") },
      { id: "set-pipeline", label: "设置 · 媒体管线规则（TMDB / STRM / 整理 / 上传 / 根目录）", group: "设置中心", icon: Zap, keywords: "tmdb fanart strm 扩展名 延迟 organizer 分享转存 upload local_roots 根目录", run: go("/settings/pipeline") },
      { id: "set-hexpool", label: "设置 · HexPool 协作节点", group: "设置中心", icon: Network, keywords: "hexpool hub 节点 共享 目录 配额", run: go("/settings/hexpool") },
      { id: "set-notify", label: "设置 · 通知通道（SMTP / Bark / 企微 / Webhook）", group: "设置中心", icon: Bell, keywords: "notify notification bark smtp email serverchan wechat webhook 通知 邮件 推送", run: go("/settings/notify") },
      { id: "set-account", label: "设置 · 管理员、外观与关于", group: "设置中心", icon: UserRound, keywords: "admin profile password avatar theme about version 管理员 密码 头像 主题 关于 版本", run: go("/settings/account") },

      {
        id: "act-theme",
        label: isDark ? "切换为浅色外观 (Light)" : "切换为深色外观 (Dark)",
        group: "快捷动作",
        icon: isDark ? Sun : Moon,
        keywords: "theme dark light 外观 深色 浅色",
        run: () => {
          setColorMode(isDark ? "light" : "dark")
          onOpenChange(false)
        },
      },
    ]
  }, [isDark, navigate, onOpenChange, setColorMode])

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase()
    if (!q) return commands
    return commands.filter(item =>
      item.label.toLowerCase().includes(q) ||
      item.group.toLowerCase().includes(q) ||
      (item.keywords && item.keywords.toLowerCase().includes(q))
    )
  }, [commands, query])

  useEffect(() => {
    const handleGlobalKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
        e.preventDefault()
        onOpenChange(!open)
      }
    }
    window.addEventListener("keydown", handleGlobalKey)
    return () => window.removeEventListener("keydown", handleGlobalKey)
  }, [open, onOpenChange])

  useEffect(() => {
    if (!open) return
    setQuery("")
    setSelectedIndex(0)
    const timer = window.setTimeout(() => inputRef.current?.focus(), 10)
    return () => window.clearTimeout(timer)
  }, [open])

  useEffect(() => {
    if (!open) return
    const handleKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        onOpenChange(false)
      } else if (e.key === "ArrowDown") {
        e.preventDefault()
        setSelectedIndex(i => (filtered.length ? (i + 1) % filtered.length : 0))
      } else if (e.key === "ArrowUp") {
        e.preventDefault()
        setSelectedIndex(i => (filtered.length ? (i - 1 + filtered.length) % filtered.length : 0))
      } else if (e.key === "Enter" && filtered[selectedIndex]) {
        e.preventDefault()
        filtered[selectedIndex].run()
      }
    }
    window.addEventListener("keydown", handleKey)
    return () => window.removeEventListener("keydown", handleKey)
  }, [filtered, open, onOpenChange, selectedIndex])

  if (!open) return null

  return (
    <div
      className="fixed inset-0 z-[1300] flex items-start justify-center bg-black/35 px-3 pt-[8vh] sm:px-4 sm:pt-[12vh] backdrop-blur-sm"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onOpenChange(false)
      }}
    >
      <div className="w-full max-w-[580px] overflow-hidden rounded-2xl border border-[var(--hg-hairline-strong)] bg-popover text-popover-foreground shadow-[var(--hg-shadow-elevated)] backdrop-blur-2xl">
        <div className="flex h-12 sm:h-13 items-center gap-2.5 sm:gap-3 border-b border-border px-3.5 sm:px-4">
          <Search className="h-4 w-4 shrink-0 text-muted-foreground" />
          <input
            ref={inputRef}
            value={query}
            onChange={(e) => {
              setQuery(e.target.value)
              setSelectedIndex(0)
            }}
            placeholder="搜索页面或直达任意设置..."
            className="h-full min-w-0 flex-1 bg-transparent text-[15px] sm:text-[14.5px] text-foreground outline-none placeholder:text-muted-foreground"
          />
          <button
            type="button"
            onClick={() => onOpenChange(false)}
            className="rounded-md border border-border bg-secondary px-2 py-0.5 text-[11px] text-muted-foreground sm:hidden"
          >
            取消
          </button>
          <kbd className="hidden rounded-md border border-border bg-secondary px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground sm:inline-block">
            ESC
          </kbd>
        </div>

        <div className="max-h-[65dvh] sm:max-h-96 overflow-y-auto p-2">
          {filtered.length === 0 ? (
            <div className="py-10 text-center text-[13px] text-muted-foreground">没有找到匹配的页面或设置项</div>
          ) : (
            filtered.map((item, idx) => {
              const Icon = item.icon
              const active = idx === selectedIndex
              return (
                <button
                  key={item.id}
                  type="button"
                  onMouseEnter={() => setSelectedIndex(idx)}
                  onClick={item.run}
                  className={cn(
                    "flex w-full items-center justify-between rounded-xl px-3 py-2.5 text-left text-[13.5px] transition-colors cursor-pointer",
                    active
                      ? "bg-[var(--color-surface-active)] font-medium text-primary"
                      : "text-foreground/85 hover:text-foreground"
                  )}
                >
                  <span className="flex min-w-0 items-center gap-2.5">
                    <Icon className="h-4 w-4 shrink-0 opacity-80" />
                    <span className="truncate">{item.label}</span>
                  </span>
                  <span className="ml-3 shrink-0 text-[11.5px] text-muted-foreground">{item.group}</span>
                </button>
              )
            })
          )}
        </div>

        <div className="hidden sm:flex items-center justify-between border-t border-border bg-secondary/40 px-4 py-2 text-[11.5px] text-muted-foreground">
          <span>↑↓ 选择 · Enter 直达</span>
          <span className="font-mono">Hexgate Spotlight</span>
        </div>
      </div>
    </div>
  )
}
