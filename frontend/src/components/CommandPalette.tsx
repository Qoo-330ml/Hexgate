import { useEffect, useMemo, useRef, useState } from "react"
import { useNavigate } from "react-router-dom"
import {
  Activity,
  FolderOpen,
  FolderSync,
  HardDrive,
  Info,
  LayoutDashboard,
  Moon,
  Play,
  ScrollText,
  Search,
  Settings,
  Sun,
  Upload,
  UserRound,
  Users,
  type LucideIcon,
} from "lucide-react"
import { useTheme } from "@/lib/theme"
import { cn } from "@/lib/utils"
import type { AccountSettingsTab } from "@/components/AccountSettingsDialog"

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
  onOpenSettings: (tab: AccountSettingsTab) => void
}

export default function CommandPalette({ open, onOpenChange, onOpenSettings }: CommandPaletteProps) {
  const navigate = useNavigate()
  const { colorMode, setColorMode } = useTheme()
  const [query, setQuery] = useState("")
  const [selectedIndex, setSelectedIndex] = useState(0)
  const inputRef = useRef<HTMLInputElement>(null)

  const isDark = colorMode === "dark" || (colorMode === "system" && typeof window !== "undefined" && window.matchMedia("(prefers-color-scheme: dark)").matches)

  const commands = useMemo<CommandItem[]>(() => {
    const go = (path: string) => () => {
      onOpenChange(false)
      navigate(path)
    }
    return [
      { id: "nav-home", label: "控制台首页", group: "导航", icon: LayoutDashboard, keywords: "dashboard overview", run: go("/") },
      { id: "nav-monitor", label: "Emby 播放监控", group: "导航", icon: Activity, keywords: "monitor risk emby", run: go("/monitor") },
      { id: "nav-account", label: "存储池管理", group: "导航", icon: HardDrive, keywords: "storage webdav openlist alist 115 cookie open pool", run: go("/account") },
      { id: "nav-strm", label: "STRM 任务", group: "导航", icon: Play, keywords: "strm task", run: go("/playback/strm") },
      { id: "nav-organizer", label: "识别整理", group: "导航", icon: FolderSync, keywords: "organizer tmdb rename", run: go("/files/organizer") },
      { id: "nav-files", label: "文件管理", group: "导航", icon: FolderOpen, keywords: "files cloud local", run: go("/files") },
      { id: "nav-upload", label: "上传与文件监控", group: "导航", icon: Upload, keywords: "upload watch", run: go("/upload") },
      { id: "nav-users", label: "Emby 用户列表", group: "导航", icon: Users, keywords: "users emby", run: go("/users") },
      { id: "nav-logs", label: "系统日志", group: "导航", icon: ScrollText, keywords: "logs", run: go("/logs") },
      { id: "nav-config", label: "系统设置", group: "导航", icon: Settings, keywords: "config settings", run: go("/config") },
      { id: "nav-about", label: "关于 Hexgate", group: "导航", icon: Info, keywords: "about version", run: go("/about") },
      {
        id: "act-theme",
        label: isDark ? "切换为浅色模式 (Light)" : "切换为深色模式 (Dark)",
        group: "外观",
        icon: isDark ? Sun : Moon,
        keywords: "theme dark light",
        run: () => {
          setColorMode(isDark ? "light" : "dark")
          onOpenChange(false)
        },
      },
      {
        id: "act-profile",
        label: "管理员账号与偏好设置",
        group: "账号",
        icon: UserRound,
        keywords: "profile password admin",
        run: () => {
          onOpenChange(false)
          onOpenSettings("profile")
        },
      },
    ]
  }, [isDark, navigate, onOpenChange, onOpenSettings, setColorMode])

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase()
    if (!q) return commands
    return commands.filter(item =>
      item.label.toLowerCase().includes(q)
      || item.group.toLowerCase().includes(q)
      || (item.keywords && item.keywords.toLowerCase().includes(q))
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
      className="fixed inset-0 z-[1300] flex items-start justify-center bg-black/60 px-4 pt-[12vh]"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onOpenChange(false)
      }}
    >
      <div className="w-full max-w-[540px] overflow-hidden rounded-lg border border-[var(--hg-hairline-strong)] bg-popover text-popover-foreground shadow-2xl">
        <div className="flex h-11 items-center gap-2.5 border-b border-border px-3.5">
          <Search className="h-3.5 w-3.5 shrink-0 text-muted-foreground" />
          <input
            ref={inputRef}
            value={query}
            onChange={(e) => {
              setQuery(e.target.value)
              setSelectedIndex(0)
            }}
            placeholder="跳转页面、切换深浅主题或打开设置..."
            className="h-full flex-1 bg-transparent text-xs text-foreground outline-none placeholder:text-muted-foreground"
          />
          <kbd className="rounded border border-border bg-muted px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">ESC</kbd>
        </div>

        <div className="max-h-80 overflow-y-auto p-1.5">
          {filtered.length === 0 ? (
            <div className="py-8 text-center text-xs text-muted-foreground">无匹配命令</div>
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
                    "flex w-full items-center justify-between rounded px-2.5 py-2 text-left text-xs transition-colors",
                    active ? "bg-[var(--color-surface-active)] text-foreground" : "text-muted-foreground hover:text-foreground"
                  )}
                >
                  <span className="flex items-center gap-2.5">
                    <Icon className="h-3.5 w-3.5 shrink-0 opacity-75" />
                    <span>{item.label}</span>
                  </span>
                  <span className="font-mono text-[10px] text-muted-foreground">{item.group}</span>
                </button>
              )
            })
          )}
        </div>

        <div className="flex items-center justify-between border-t border-border px-3 py-1.5 text-[11px] text-muted-foreground">
          <span>↑↓ 选择 · Enter 执行</span>
          <span className="font-mono">Hexgate Command</span>
        </div>
      </div>
    </div>
  )
}
