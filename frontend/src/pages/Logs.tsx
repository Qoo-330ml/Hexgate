import { useEffect, useState, useRef, useCallback, useMemo, type ReactNode } from "react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { EmptyState } from "@/components/ui/empty-state"
import { Input } from "@/components/ui/input"
import { Pagination } from "@/components/ui/pagination"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { useToast } from "@/lib/toast"
import { apiFetch, cn, copyText } from "@/lib/utils"
import {
  AlertTriangle,
  ArrowDown,
  ArrowDownWideNarrow,
  ArrowUp,
  ArrowUpNarrowWide,
  Bug,
  Check,
  CheckCircle,
  ChevronDown,
  ChevronRight,
  Copy,
  Download,
  Filter,
  Info,
  Maximize2,
  Minimize2,
  Pause,
  Play,
  RotateCcw,
  Rows3,
  Rows4,
  ScrollText,
  Search,
  Trash2,
  X,
  XCircle,
} from "lucide-react"
import {
  DEFAULT_LOG_SEARCH_DAYS,
  LOG_PAGE_SIZE,
  LOG_SEARCH_WINDOWS,
  formatEntryForCopy,
  formatFullTimestamp,
  formatLogMetadata,
  formatLogTimestamp,
  formatRelativeTime,
  getCategoryStyle,
  logFilterKey,
  normalizeCategory,
  normalizeLogLevel,
  orderEntriesForDisplay,
  parseLogMessage,
  sameLogEntries,
  splitHighlightSegments,
  type LogDensity,
  type LogEntry,
  type LogResponse,
  type LogSortOrder,
} from "./logsView"

const SORT_STORAGE_KEY = "hexgate.logs.sortOrder"
const DENSITY_STORAGE_KEY = "hexgate.logs.density"

const levelMeta: Record<
  "info" | "success" | "warn" | "error",
  {
    icon: typeof Info
    label: string
    short: string
    text: string
    badge: string
    rowBg: string
    bar: string
    pillActive: string
  }
> = {
  error: {
    icon: XCircle,
    label: "错误",
    short: "ERR",
    text: "text-destructive",
    badge: "bg-destructive/15 text-destructive border-destructive/25",
    rowBg: "bg-destructive/[0.045] hover:bg-destructive/[0.08]",
    bar: "bg-destructive",
    pillActive: "bg-destructive/15 text-destructive border-destructive/35",
  },
  warn: {
    icon: AlertTriangle,
    label: "警告",
    short: "WRN",
    text: "text-warning",
    badge: "bg-warning/15 text-warning border-warning/25",
    rowBg: "bg-warning/[0.04] hover:bg-warning/[0.075]",
    bar: "bg-warning",
    pillActive: "bg-warning/15 text-warning border-warning/35",
  },
  success: {
    icon: CheckCircle,
    label: "成功",
    short: "OK",
    text: "text-success",
    badge: "bg-success/15 text-success border-success/25",
    rowBg: "hover:bg-[var(--color-surface-hover)]",
    bar: "bg-success/70",
    pillActive: "bg-success/15 text-success border-success/35",
  },
  info: {
    icon: Info,
    label: "信息",
    short: "INF",
    text: "text-info",
    badge: "bg-info/12 text-info border-info/20",
    rowBg: "hover:bg-[var(--color-surface-hover)]",
    bar: "bg-transparent",
    pillActive: "bg-info/15 text-info border-info/35",
  },
}

function readStoredSort(): LogSortOrder {
  try {
    return localStorage.getItem(SORT_STORAGE_KEY) === "oldest" ? "oldest" : "newest"
  } catch {
    return "newest"
  }
}

function readStoredDensity(): LogDensity {
  try {
    return localStorage.getItem(DENSITY_STORAGE_KEY) === "comfortable" ? "comfortable" : "compact"
  } catch {
    return "compact"
  }
}

function HighlightText({ text, query }: { text: string; query: string }): ReactNode {
  if (!query.trim()) return text
  const segments = splitHighlightSegments(text, query)
  return segments.map((seg, i) =>
    seg.match ? (
      <mark key={i} className="rounded-sm bg-warning/30 px-0.5 text-foreground">
        {seg.text}
      </mark>
    ) : (
      <span key={i}>{seg.text}</span>
    ),
  )
}

function entryRowKey(entry: LogEntry): string {
  return typeof entry.id === "number"
    ? `log-${entry.id}`
    : `${entry.time}-${entry.level}-${entry.category}-${entry.message}`
}

export default function LogsPage() {
  const { toast } = useToast()

  const [entries, setEntries] = useState<LogEntry[]>([])
  const [pendingEntries, setPendingEntries] = useState<LogEntry[]>([])
  const [paused, setPaused] = useState(false)
  const [levelFilter, setLevelFilter] = useState("")
  const [categoryFilter, setCategoryFilter] = useState("")
  const [search, setSearch] = useState("")
  const [searchInput, setSearchInput] = useState("")
  const [searchDays, setSearchDays] = useState(DEFAULT_LOG_SEARCH_DAYS)
  const [sortOrder, setSortOrder] = useState<LogSortOrder>(readStoredSort)
  const [density, setDensity] = useState<LogDensity>(readStoredDensity)
  const [fullscreen, setFullscreen] = useState(false)
  const [clearDialogOpen, setClearDialogOpen] = useState(false)
  const [clearing, setClearing] = useState(false)
  const [exporting, setExporting] = useState(false)

  const [expandedKey, setExpandedKey] = useState<string | null>(null)
  const [copiedKey, setCopiedKey] = useState<string | null>(null)
  const [categories, setCategories] = useState<string[]>([])
  const [levelCounts, setLevelCounts] = useState<Record<string, number>>({})
  const [debug115Enabled, setDebug115Enabled] = useState(false)
  const [page, setPage] = useState(1)
  const [totalPages, setTotalPages] = useState(1)
  const [total, setTotal] = useState(0)

  const containerRef = useRef<HTMLDivElement>(null)
  const searchTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const atLiveEdgeRef = useRef(true)
  const sortOrderRef = useRef<LogSortOrder>(sortOrder)
  const logsFetchInFlightRef = useRef(false)
  const pendingRefetchRef = useRef(false)
  const fetchLogsRef = useRef<() => Promise<void>>(() => Promise.resolve())
  const totalsSeqRef = useRef(0)
  const navSeqRef = useRef(0)
  const latestLogIdRef = useRef(0)
  const needsFullFetchRef = useRef(true)
  const requestSeqRef = useRef(0)
  const currentFilterKeyRef = useRef(logFilterKey("", "", "", 1, false, DEFAULT_LOG_SEARCH_DAYS))
  const entriesRef = useRef<LogEntry[]>([])
  const pendingRef = useRef<LogEntry[]>([])

  useEffect(() => {
    entriesRef.current = entries
  }, [entries])

  useEffect(() => {
    pendingRef.current = pendingEntries
  }, [pendingEntries])

  useEffect(() => {
    sortOrderRef.current = sortOrder
    try {
      localStorage.setItem(SORT_STORAGE_KEY, sortOrder)
    } catch {
      // ignore
    }
  }, [sortOrder])

  useEffect(() => {
    try {
      localStorage.setItem(DENSITY_STORAGE_KEY, density)
    } catch {
      // ignore
    }
  }, [density])

  useEffect(() => {
    if (!fullscreen) return
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") setFullscreen(false)
    }
    window.addEventListener("keydown", onKeyDown)
    return () => window.removeEventListener("keydown", onKeyDown)
  }, [fullscreen])

  const scrollToLiveEdge = useCallback((order: LogSortOrder = sortOrderRef.current) => {
    const el = containerRef.current
    if (!el) return
    if (order === "newest") {
      el.scrollTop = 0
    } else {
      el.scrollTop = el.scrollHeight
    }
    atLiveEdgeRef.current = true
  }, [])

  const fetchDebug115Status = useCallback(async () => {
    try {
      const res = await apiFetch("/api/debug/115")
      if (!res.ok) return
      const data = await res.json()
      setDebug115Enabled(Boolean(data.enabled))
    } catch {
      // ignore
    }
  }, [])

  const toggleDebug115 = useCallback(async () => {
    const next = !debug115Enabled
    try {
      const res = await apiFetch("/api/debug/115", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ enabled: next }),
      })
      if (!res.ok) {
        const data = await res.json().catch(() => ({}))
        throw new Error(data.error || `HTTP ${res.status}`)
      }
      setDebug115Enabled(next)
      toast({ text: next ? "已开启 115 Debug 详细日志" : "已关闭 115 Debug 日志", variant: "info" })
    } catch {
      toast({ text: "切换 115 Debug 状态失败", variant: "error" })
    }
  }, [debug115Enabled, toast])

  const fetchCategories = useCallback(async () => {
    try {
      const res = await apiFetch("/api/logs/categories")
      if (!res.ok) return
      const data = await res.json()
      setCategories(data.categories || [])
    } catch {
      // ignore
    }
  }, [])

  const buildLogParams = useCallback(
    (includeTotal: boolean) => {
      const params = new URLSearchParams()
      if (levelFilter) params.set("level", levelFilter)
      if (categoryFilter) params.set("category", categoryFilter)
      if (search) {
        params.set("search", search)
        params.set("days", searchDays)
      }
      params.set("limit", String(LOG_PAGE_SIZE))
      if (!includeTotal) params.set("include_total", "false")
      return params
    },
    [levelFilter, categoryFilter, search, searchDays],
  )

  const fetchLogTotals = useCallback(async () => {
    const seq = ++totalsSeqRef.current
    const params = buildLogParams(true)
    try {
      const res = await apiFetch(`/api/logs?${params}`)
      const data: LogResponse = await res.json()
      if (seq !== totalsSeqRef.current) return
      setTotal(data.total || 0)
      setTotalPages(data.total_pages || 1)
      if (data.level_counts) {
        setLevelCounts(data.level_counts)
      }
    } catch {
      // ignore
    }
  }, [buildLogParams])

  const loadLogs = useCallback(async (params: URLSearchParams): Promise<LogResponse> => {
    const res = await apiFetch(`/api/logs?${params}`)
    return (await res.json()) as LogResponse
  }, [])

  const isCurrentLogRequest = useCallback((requestKey: string, seq: number) => {
    return seq === requestSeqRef.current && requestKey === currentFilterKeyRef.current
  }, [])

  const applyFullEntries = useCallback((nextEntries: LogEntry[]) => {
    setPendingEntries([])
    setEntries(prev => (sameLogEntries(prev, nextEntries) ? prev : nextEntries))
  }, [])

  const applyIncrementalEntries = useCallback((nextEntries: LogEntry[]) => {
    const knownIds = new Set<number>()
    for (const e of entriesRef.current) {
      if (typeof e.id === "number") knownIds.add(e.id)
    }
    for (const e of pendingRef.current) {
      if (typeof e.id === "number") knownIds.add(e.id)
    }
    const fresh = nextEntries.filter(e => typeof e.id !== "number" || !knownIds.has(e.id))
    if (fresh.length === 0) return

    setTotal(prev => prev + fresh.length)
    setLevelCounts(prev => {
      const next = { ...prev }
      for (const item of fresh) {
        const lvl = normalizeLogLevel(item.level)
        next[lvl] = (next[lvl] || 0) + 1
      }
      return next
    })

    if (atLiveEdgeRef.current) {
      setEntries(prev => [...fresh, ...prev].slice(0, LOG_PAGE_SIZE))
      if (sortOrderRef.current === "oldest") {
        requestAnimationFrame(() => {
          if (containerRef.current && atLiveEdgeRef.current) {
            containerRef.current.scrollTop = containerRef.current.scrollHeight
          }
        })
      }
    } else {
      // 用户正在翻看旧内容，不抢滚动条，先把新日志暂存到提醒条
      setPendingEntries(prev => [...fresh, ...prev].slice(0, LOG_PAGE_SIZE))
    }
  }, [])

  const flushPendingEntries = useCallback(() => {
    if (pendingRef.current.length > 0) {
      const incoming = pendingRef.current
      setPendingEntries([])
      setEntries(prev => [...incoming, ...prev].slice(0, LOG_PAGE_SIZE))
    }
    requestAnimationFrame(() => scrollToLiveEdge(sortOrderRef.current))
  }, [scrollToLiveEdge])

  const fetchLogs = useCallback(async () => {
    if (paused) return
    if (page > 1) return
    if (typeof document !== "undefined" && document.hidden) return
    if (logsFetchInFlightRef.current) {
      pendingRefetchRef.current = true
      return
    }
    logsFetchInFlightRef.current = true
    pendingRefetchRef.current = false

    const requestKey = logFilterKey(levelFilter, categoryFilter, search, page, paused, searchDays)
    const seq = ++requestSeqRef.current

    try {
      const incremental = !needsFullFetchRef.current && latestLogIdRef.current > 0 && !search
      const params = buildLogParams(false)
      if (incremental) params.set("after_id", String(latestLogIdRef.current))

      let data = await loadLogs(params)
      if (!isCurrentLogRequest(requestKey, seq)) return

      if (incremental && data.truncated) {
        needsFullFetchRef.current = true
        latestLogIdRef.current = 0
        const fullParams = buildLogParams(false)
        data = await loadLogs(fullParams)
        if (!isCurrentLogRequest(requestKey, seq)) return
        if (typeof data.latest_id === "number" && data.latest_id > 0) {
          latestLogIdRef.current = data.latest_id
        }
        needsFullFetchRef.current = false
        applyFullEntries(data.entries || [])
        setPage(1)
        return
      }

      if (typeof data.latest_id === "number" && data.latest_id > 0) {
        latestLogIdRef.current = data.latest_id
      }
      needsFullFetchRef.current = false

      const nextEntries = data.entries || []
      if (incremental) {
        applyIncrementalEntries(nextEntries)
        return
      }

      applyFullEntries(nextEntries)
      setPage(1)
    } catch {
      // ignore transient polling errors
    } finally {
      logsFetchInFlightRef.current = false
      if (pendingRefetchRef.current) {
        pendingRefetchRef.current = false
        setTimeout(() => { void fetchLogsRef.current() }, 0)
      }
    }
  }, [
    buildLogParams,
    paused,
    page,
    levelFilter,
    categoryFilter,
    search,
    searchDays,
    loadLogs,
    isCurrentLogRequest,
    applyFullEntries,
    applyIncrementalEntries,
  ])

  useEffect(() => {
    fetchLogsRef.current = fetchLogs
  }, [fetchLogs])

  const navigateToPage = useCallback(
    async (newPage: number) => {
      if (newPage < 1) return
      const seq = ++navSeqRef.current
      setPage(newPage)
      setExpandedKey(null)
      setPendingEntries([])

      if (newPage === 1) {
        setPaused(false)
        requestAnimationFrame(() => scrollToLiveEdge(sortOrderRef.current))
        return
      }

      setPaused(true)
      const params = buildLogParams(true)
      params.set("page", String(newPage))

      try {
        const res = await apiFetch(`/api/logs?${params}`)
        const data: LogResponse = await res.json()
        if (seq !== navSeqRef.current) return
        const nextEntries = data.entries || []
        setEntries(prev => (sameLogEntries(prev, nextEntries) ? prev : nextEntries))
        setTotal(data.total || 0)
        setTotalPages(data.total_pages || 1)
        if (data.level_counts) {
          setLevelCounts(data.level_counts)
        }
        if (containerRef.current) {
          containerRef.current.scrollTop = 0
        }
      } catch {
        // ignore
      }
    },
    [buildLogParams, scrollToLiveEdge],
  )

  useEffect(() => {
    needsFullFetchRef.current = true
    latestLogIdRef.current = 0
    currentFilterKeyRef.current = logFilterKey(levelFilter, categoryFilter, search, page, paused, searchDays)
    requestSeqRef.current++
  }, [levelFilter, categoryFilter, search, page, paused, searchDays])

  useEffect(() => {
    const start = setTimeout(fetchLogs, 0)
    const t = setInterval(fetchLogs, 2000)
    return () => {
      clearTimeout(start)
      clearInterval(t)
    }
  }, [fetchLogs])

  useEffect(() => {
    const handleVisibilityChange = () => {
      if (document.hidden) return
      needsFullFetchRef.current = true
      latestLogIdRef.current = 0
      void fetchLogs()
    }
    document.addEventListener("visibilitychange", handleVisibilityChange)
    return () => document.removeEventListener("visibilitychange", handleVisibilityChange)
  }, [fetchLogs])

  useEffect(() => {
    const start = setTimeout(fetchLogTotals, 0)
    const t = setInterval(fetchLogTotals, 15000)
    return () => {
      clearTimeout(start)
      clearInterval(t)
    }
  }, [fetchLogTotals])

  useEffect(() => {
    navSeqRef.current += 1
    setPage(1)
    setPaused(false)
  }, [levelFilter, categoryFilter, search, searchDays])

  useEffect(() => {
    const start = setTimeout(fetchCategories, 0)
    const t = setInterval(fetchCategories, 15000)
    return () => {
      clearTimeout(start)
      clearInterval(t)
    }
  }, [fetchCategories])

  useEffect(() => {
    const start = setTimeout(fetchDebug115Status, 0)
    return () => clearTimeout(start)
  }, [fetchDebug115Status])

  const handleScroll = () => {
    const el = containerRef.current
    if (!el) return
    if (sortOrder === "newest") {
      const atTop = el.scrollTop < 24
      atLiveEdgeRef.current = atTop
      if (atTop && pendingRef.current.length > 0) {
        flushPendingEntries()
      }
    } else {
      const atBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 40
      atLiveEdgeRef.current = atBottom
      if (atBottom && pendingRef.current.length > 0) {
        flushPendingEntries()
      }
    }
  }

  const handleSearchInput = (value: string) => {
    setSearchInput(value)
    if (searchTimerRef.current) clearTimeout(searchTimerRef.current)
    searchTimerRef.current = setTimeout(() => setSearch(value.trim()), 250)
  }

  const applyInstantSearch = (value: string) => {
    if (searchTimerRef.current) clearTimeout(searchTimerRef.current)
    setSearchInput(value)
    setSearch(value.trim())
  }

  const handleCopy = async (key: string, text: string) => {
    try {
      await copyText(text)
      setCopiedKey(key)
      setTimeout(() => setCopiedKey(prev => (prev === key ? null : prev)), 1800)
      toast({ text: "已复制到剪贴板", variant: "success" })
    } catch {
      toast({ text: "复制失败", variant: "error" })
    }
  }

  const handleClearConfirm = async () => {
    setClearing(true)
    try {
      const res = await apiFetch("/api/logs/clear", { method: "POST" })
      if (!res.ok) {
        const data = await res.json().catch(() => ({}))
        throw new Error(data.error || `HTTP ${res.status}`)
      }
      setEntries([])
      setPendingEntries([])
      setTotal(0)
      setTotalPages(1)
      setPage(1)
      setLevelCounts({})
      setExpandedKey(null)
      setClearDialogOpen(false)
      needsFullFetchRef.current = true
      latestLogIdRef.current = 0
      toast({ text: "系统日志已清空", variant: "success" })
    } catch {
      toast({ text: "清空日志失败", variant: "error" })
    } finally {
      setClearing(false)
    }
  }

  const handleExport = async () => {
    setExporting(true)
    try {
      const params = new URLSearchParams()
      if (levelFilter) params.set("level", levelFilter)
      if (categoryFilter) params.set("category", categoryFilter)
      if (search) {
        params.set("search", search)
        params.set("days", searchDays)
      }
      params.set("format", "text")
      const res = await apiFetch(`/api/logs/export?${params}`)
      if (!res.ok) throw new Error("export failed")
      const blob = await res.blob()
      const url = URL.createObjectURL(blob)
      const a = document.createElement("a")
      const stamp = new Date().toISOString().replace(/[:.]/g, "-").slice(0, 19)
      a.href = url
      a.download = `hexgate-logs-${stamp}.log`
      document.body.appendChild(a)
      a.click()
      a.remove()
      URL.revokeObjectURL(url)
      toast({ text: "日志已导出", variant: "success" })
    } catch {
      toast({ text: "导出日志失败", variant: "error" })
    } finally {
      setExporting(false)
    }
  }

  const toggleSortOrder = () => {
    const next: LogSortOrder = sortOrder === "newest" ? "oldest" : "newest"
    setSortOrder(next)
    requestAnimationFrame(() => scrollToLiveEdge(next))
  }

  const problemsOnly = levelFilter === "warn,error"
  const hasActiveFilters = Boolean(levelFilter || categoryFilter || search)

  const resetAllFilters = () => {
    if (searchTimerRef.current) clearTimeout(searchTimerRef.current)
    setLevelFilter("")
    setCategoryFilter("")
    setSearchInput("")
    setSearch("")
    setSearchDays(DEFAULT_LOG_SEARCH_DAYS)
  }

  const allCategories = useMemo(
    () =>
      Array.from(
        new Set(
          (categories.length > 0 ? categories : entries.map(e => e.category))
            .filter(Boolean)
            .map(normalizeCategory),
        ),
      ),
    [categories, entries],
  )

  const renderedEntries = useMemo(
    () => orderEntriesForDisplay(entries, sortOrder),
    [entries, sortOrder],
  )

  const totalAllLevels = useMemo(
    () => Object.values(levelCounts).reduce((sum, n) => sum + (n || 0), 0),
    [levelCounts],
  )

  const problemCount = (levelCounts.error || 0) + (levelCounts.warn || 0)
  const rangeStart = total === 0 ? 0 : (page - 1) * LOG_PAGE_SIZE + 1
  const rangeEnd = total === 0 ? 0 : Math.min(page * LOG_PAGE_SIZE, total)

  const levelButtons: Array<{ value: string; label: string; count?: number; icon?: typeof Info; activeClass: string }> = [
    {
      value: "",
      label: "全部",
      count: totalAllLevels || undefined,
      activeClass: "bg-primary/12 text-foreground border-primary/30",
    },
    {
      value: "error",
      label: "错误",
      count: levelCounts.error,
      icon: XCircle,
      activeClass: levelMeta.error.pillActive,
    },
    {
      value: "warn",
      label: "警告",
      count: levelCounts.warn,
      icon: AlertTriangle,
      activeClass: levelMeta.warn.pillActive,
    },
    {
      value: "success",
      label: "成功",
      count: levelCounts.success,
      icon: CheckCircle,
      activeClass: levelMeta.success.pillActive,
    },
    {
      value: "info",
      label: "信息",
      count: levelCounts.info,
      icon: Info,
      activeClass: levelMeta.info.pillActive,
    },
  ]

  return (
    <div
      className={cn(
        "flex flex-col gap-3",
        fullscreen && "fixed inset-0 z-[1010] bg-background p-4 sm:p-5",
      )}
    >
      {/* 顶栏：实时状态与操作按钮 */}
      <div className="flex flex-wrap items-center justify-between gap-2.5 sm:gap-3">
        <div className="flex flex-wrap items-center gap-2 sm:gap-2.5 min-w-0">
          <h1 className="text-[22px] sm:text-[24px] font-bold tracking-[-0.03em] text-foreground">系统日志</h1>
          {page > 1 ? (
            <button
              type="button"
              onClick={() => void navigateToPage(1)}
              className="inline-flex items-center gap-1.5 rounded-full border border-border bg-muted/60 px-2 py-0.5 text-[11px] text-muted-foreground hover:text-foreground transition-colors"
              title="返回第 1 页并恢复实时追踪"
            >
              <span className="h-1.5 w-1.5 rounded-full bg-muted-foreground" />
              历史第 {page} 页 · 返回最新
            </button>
          ) : paused ? (
            <span className="inline-flex items-center gap-1.5 rounded-full border border-warning/30 bg-warning/10 px-2 py-0.5 text-[11px] text-warning">
              <span className="h-1.5 w-1.5 rounded-full bg-warning" />
              已暂停
            </span>
          ) : (
            <span className="inline-flex items-center gap-1.5 rounded-full border border-success/30 bg-success/10 px-2 py-0.5 text-[11px] text-success">
              <span className="h-1.5 w-1.5 rounded-full bg-success animate-pulse" />
              实时追踪
            </span>
          )}
          <span className="hidden sm:inline text-xs text-muted-foreground tabular-nums">
            共 {total.toLocaleString()} 条
          </span>
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          <Button
            variant={problemsOnly ? "secondary" : "outline"}
            size="xs"
            className={cn(
              problemsOnly && "border-destructive/35 bg-destructive/12 text-destructive hover:bg-destructive/18",
            )}
            onClick={() => setLevelFilter(problemsOnly ? "" : "warn,error")}
            title="一键筛选警告和错误日志"
          >
            <AlertTriangle className="mr-1.5 h-3.5 w-3.5" />
            仅看异常
            {problemCount > 0 && (
              <span className="ml-1 rounded bg-destructive/15 px-1 text-[10px] font-mono tabular-nums text-destructive">
                {problemCount > 999 ? "999+" : problemCount}
              </span>
            )}
          </Button>

          <Button
            variant={paused ? "secondary" : "outline"}
            size="xs"
            className={cn(paused && "bg-primary/12 text-primary hover:bg-primary/18")}
            onClick={() => {
              if (paused && page > 1) {
                void navigateToPage(1)
              } else {
                setPaused(!paused)
              }
            }}
          >
            {paused ? (
              <>
                <Play className="mr-1.5 h-3.5 w-3.5" />
                继续
              </>
            ) : (
              <>
                <Pause className="mr-1.5 h-3.5 w-3.5" />
                暂停
              </>
            )}
          </Button>

          <Button variant="outline" size="xs" onClick={handleExport} disabled={exporting}>
            <Download className="mr-1.5 h-3.5 w-3.5" />
            {exporting ? "导出中..." : "导出"}
          </Button>

          <Button
            variant={debug115Enabled ? "secondary" : "outline"}
            size="xs"
            className={cn(debug115Enabled && "border-destructive/30 bg-destructive/10 text-destructive hover:bg-destructive/15")}
            onClick={toggleDebug115}
            title="开启或关闭 115 接口调试日志"
          >
            <Bug className="mr-1.5 h-3.5 w-3.5" />
            115 Debug
          </Button>

          <Button
            variant="outline"
            size="xs"
            onClick={() => setFullscreen(prev => !prev)}
            title={fullscreen ? "退出全屏 (Esc)" : "全屏查看"}
          >
            {fullscreen ? <Minimize2 className="h-3.5 w-3.5" /> : <Maximize2 className="h-3.5 w-3.5" />}
          </Button>

          <Button
            variant="outline"
            size="xs"
            onClick={() => setClearDialogOpen(true)}
            className="text-muted-foreground hover:text-destructive hover:border-destructive/40"
            title="清空系统日志"
          >
            <Trash2 className="h-3.5 w-3.5" />
          </Button>
        </div>
      </div>

      {/* 紧凑筛选栏 */}
      <div className="flex flex-col gap-2 rounded-2xl border border-border bg-card p-2.5 sm:p-3 shadow-card">
        <div className="flex flex-wrap items-center gap-2">
          <div className="relative w-full sm:flex-1 sm:min-w-[200px] sm:max-w-md">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
            <Input
              placeholder="搜索日志内容、文件名、用户、IP..."
              value={searchInput}
              onChange={e => handleSearchInput(e.target.value)}
              className="h-8.5 sm:h-8 pl-8 pr-8 text-xs"
            />
            {searchInput && (
              <button
                type="button"
                onClick={() => applyInstantSearch("")}
                className="absolute right-2 top-1/2 -translate-y-1/2 rounded p-0.5 text-muted-foreground hover:text-foreground"
                aria-label="清除搜索"
              >
                <X className="h-3.5 w-3.5" />
              </button>
            )}
          </div>

          <Select value={searchDays} onValueChange={setSearchDays}>
            <SelectTrigger
              className={cn("h-8 w-[96px] shrink-0 text-xs", !search && "opacity-75")}
              title="搜索时间范围（输入搜索词时生效）"
              aria-label="搜索时间范围"
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {LOG_SEARCH_WINDOWS.map(opt => (
                <SelectItem key={opt.value} value={opt.value}>
                  {opt.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>

          <div className="ml-auto flex flex-wrap items-center gap-1.5">
            {hasActiveFilters && (
              <Button variant="ghost" size="xs" onClick={resetAllFilters} className="text-xs text-muted-foreground">
                <RotateCcw className="mr-1 h-3 w-3" />
                重置
              </Button>
            )}
            <Button
              variant="outline"
              size="xs"
              onClick={toggleSortOrder}
              title={sortOrder === "newest" ? "当前：最新在上（点击切换为终端流）" : "当前：终端流模式（点击切换为最新在上）"}
            >
              {sortOrder === "newest" ? (
                <>
                  <ArrowDownWideNarrow className="mr-1.5 h-3.5 w-3.5" />
                  最新在上
                </>
              ) : (
                <>
                  <ArrowUpNarrowWide className="mr-1.5 h-3.5 w-3.5" />
                  终端流
                </>
              )}
            </Button>
            <Button
              variant="outline"
              size="xs"
              onClick={() => setDensity(prev => (prev === "compact" ? "comfortable" : "compact"))}
              title={density === "compact" ? "当前：紧凑行高" : "当前：舒适行高"}
            >
              {density === "compact" ? (
                <Rows4 className="h-3.5 w-3.5" />
              ) : (
                <Rows3 className="h-3.5 w-3.5" />
              )}
            </Button>
          </div>
        </div>

        {/* 级别与分类过滤一行紧凑排列 */}
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5">
          <div className="no-scrollbar flex max-w-full items-center gap-1 overflow-x-auto">
            <Filter className="mr-0.5 h-3 w-3 shrink-0 text-muted-foreground" />
            {levelButtons.map(btn => {
              const active = levelFilter === btn.value
              const Icon = btn.icon
              return (
                <button
                  key={btn.value || "all"}
                  type="button"
                  onClick={() => setLevelFilter(active && btn.value !== "" ? "" : btn.value)}
                  className={cn(
                    "inline-flex h-6 shrink-0 items-center gap-1 rounded-md border px-2 text-[11px] font-medium transition-colors",
                    active
                      ? btn.activeClass
                      : "border-transparent bg-muted/40 text-muted-foreground hover:bg-muted/80 hover:text-foreground",
                  )}
                >
                  {Icon && <Icon className="h-3 w-3" />}
                  <span>{btn.label}</span>
                  {typeof btn.count === "number" && btn.count > 0 && (
                    <span className="font-mono text-[10px] tabular-nums opacity-75">
                      {btn.count > 9999 ? `${Math.floor(btn.count / 1000)}k` : btn.count}
                    </span>
                  )}
                </button>
              )
            })}
          </div>

          <div className="hidden sm:block h-4 w-px bg-border" />

          <div className="no-scrollbar flex min-w-0 max-w-full flex-1 items-center gap-1 overflow-x-auto">
            <ScrollText className="mr-0.5 h-3 w-3 shrink-0 text-muted-foreground" />
            <button
              type="button"
              onClick={() => setCategoryFilter("")}
              className={cn(
                "inline-flex h-6 shrink-0 items-center rounded-md border px-2 text-[11px] font-medium transition-colors",
                categoryFilter === ""
                  ? "border-primary/30 bg-primary/12 text-foreground"
                  : "border-transparent bg-muted/40 text-muted-foreground hover:bg-muted/80 hover:text-foreground",
              )}
            >
              全部分类
            </button>
            {allCategories.map(cat => {
              const style = getCategoryStyle(cat)
              const active = categoryFilter === cat
              return (
                <button
                  key={cat}
                  type="button"
                  onClick={() => setCategoryFilter(active ? "" : cat)}
                  className={cn(
                    "inline-flex h-6 shrink-0 items-center rounded-md border px-2 text-[11px] font-medium transition-colors",
                    active
                      ? style.color
                      : "border-transparent bg-muted/40 text-muted-foreground hover:bg-muted/80 hover:text-foreground",
                  )}
                >
                  {style.label}
                </button>
              )
            })}
          </div>
        </div>
      </div>

      {/* 主日志表格视口 */}
      <div className="relative flex flex-1 flex-col overflow-hidden rounded-2xl border border-border bg-card shadow-card">
        {/* 桌面端固定列头 */}
        <div className="hidden sm:grid sm:grid-cols-[18px_112px_58px_72px_1fr_32px] items-center gap-2 border-b border-border/70 bg-secondary/45 px-3 py-2 text-[11px] font-medium text-muted-foreground select-none">
          <span />
          <span>时间</span>
          <span>级别</span>
          <span>分类</span>
          <span>日志内容（点击任意行展开详情）</span>
          <span className="sr-only">操作</span>
        </div>

        {/* 未读新日志浮动提示（不抢滚动条） */}
        {pendingEntries.length > 0 && (
          <div className="pointer-events-none absolute inset-x-0 top-3 sm:top-9 z-20 flex justify-center">
            <button
              type="button"
              onClick={flushPendingEntries}
              className="pointer-events-auto inline-flex items-center gap-1.5 rounded-full border border-primary/30 bg-popover/95 px-3 py-1 text-xs font-medium text-primary shadow-md backdrop-blur hover:bg-popover transition-colors"
            >
              {sortOrder === "newest" ? (
                <ArrowUp className="h-3 w-3" />
              ) : (
                <ArrowDown className="h-3 w-3" />
              )}
              有 {pendingEntries.length} 条新日志 · 点击查看
            </button>
          </div>
        )}

        <div
          ref={containerRef}
          onScroll={handleScroll}
          className={cn(
            "overflow-y-auto [-webkit-overflow-scrolling:touch]",
            fullscreen
              ? "flex-1"
              : "h-[calc(100dvh-350px)] min-h-[320px] sm:h-[calc(100vh-268px)] sm:min-h-[360px]",
          )}
        >
          {entries.length === 0 ? (
            <EmptyState
              className="m-4 py-16"
              icon={<ScrollText />}
              title={hasActiveFilters ? "没有匹配的日志" : "暂无日志记录"}
              description={
                hasActiveFilters
                  ? "可尝试放宽搜索时间范围，或点击「重置」查看全部日志"
                  : "系统运行后将在此实时显示日志"
              }
            />
          ) : (
            <div className="divide-y divide-border/60">
              {renderedEntries.map(entry => {
                const rowKey = entryRowKey(entry)
                const levelKey = normalizeLogLevel(entry.level)
                const lm = levelMeta[levelKey]
                const cc = getCategoryStyle(entry.category)
                const parsed = parseLogMessage(entry.message)
                const prettyMeta = formatLogMetadata(entry.metadata)
                const isExpanded = expandedKey === rowKey
                const hiddenFieldCount = Math.max(0, parsed.fields.length - parsed.inlineFields.length)

                return (
                  <div
                    key={rowKey}
                    className={cn(
                      "group relative border-l-2 transition-colors",
                      levelKey === "error"
                        ? "border-l-destructive"
                        : levelKey === "warn"
                          ? "border-l-warning"
                          : levelKey === "success"
                            ? "border-l-success/60"
                            : "border-l-transparent",
                      isExpanded ? "bg-muted/35" : lm.rowBg,
                    )}
                  >
                    {/* 移动端双行摘要卡片 */}
                    <div
                      role="button"
                      tabIndex={0}
                      onClick={() => setExpandedKey(prev => (prev === rowKey ? null : rowKey))}
                      onKeyDown={e => {
                        if (e.key === "Enter" || e.key === " ") {
                          e.preventDefault()
                          setExpandedKey(prev => (prev === rowKey ? null : rowKey))
                        }
                      }}
                      className={cn(
                        "sm:hidden px-3 cursor-pointer select-text space-y-1.5",
                        density === "compact" ? "py-2" : "py-2.5",
                      )}
                    >
                      <div className="flex items-center gap-1.5">
                        <span className="flex shrink-0 items-center justify-center text-muted-foreground/70">
                          {isExpanded ? (
                            <ChevronDown className="h-3.5 w-3.5 text-foreground" />
                          ) : (
                            <ChevronRight className="h-3.5 w-3.5 opacity-70" />
                          )}
                        </span>
                        <span
                          className={cn(
                            "inline-flex shrink-0 items-center justify-center rounded border px-1.5 py-0 font-mono text-[10px] font-semibold leading-4",
                            lm.badge,
                          )}
                        >
                          {lm.label}
                        </span>
                        <span
                          className={cn(
                            "inline-flex max-w-[110px] truncate items-center rounded border px-1.5 py-0 text-[10px] font-medium leading-4",
                            cc.color,
                          )}
                          title={entry.category}
                        >
                          {cc.label}
                        </span>
                        <span
                          className="ml-auto shrink-0 font-mono text-[10.5px] tabular-nums text-muted-foreground"
                          title={`${formatFullTimestamp(entry.time)} (${formatRelativeTime(entry.time)})`}
                        >
                          {formatLogTimestamp(entry.time)}
                        </span>
                        <button
                          type="button"
                          onClick={e => {
                            e.stopPropagation()
                            void handleCopy(rowKey, formatEntryForCopy(entry))
                          }}
                          className="shrink-0 rounded p-1 text-muted-foreground hover:bg-accent hover:text-foreground"
                          title="复制完整日志行"
                          aria-label="复制完整日志行"
                        >
                          {copiedKey === rowKey ? (
                            <Check className="h-3.5 w-3.5 text-success" />
                          ) : (
                            <Copy className="h-3.5 w-3.5" />
                          )}
                        </button>
                      </div>
                      <div
                        className={cn(
                          "pl-5 text-[12.5px] leading-snug break-words line-clamp-2",
                          parsed.fields.length > 0 ? "font-medium text-foreground" : "text-foreground/90",
                          levelKey === "error" && "text-destructive",
                        )}
                      >
                        <HighlightText text={parsed.summary} query={search} />
                      </div>
                      {parsed.inlineFields.length > 0 && (
                        <div className="flex flex-wrap items-center gap-1 pl-5">
                          {parsed.inlineFields.slice(0, 2).map((field, fi) => (
                            <span
                              key={`${field.key}-${fi}`}
                              className="inline-flex max-w-full items-baseline gap-1 truncate rounded bg-muted/60 px-1.5 py-0 text-[10.5px] leading-4"
                            >
                              <span className="shrink-0 text-muted-foreground">{field.label}</span>
                              <span className="truncate font-mono text-foreground/85">
                                <HighlightText text={field.value} query={search} />
                              </span>
                            </span>
                          ))}
                          {parsed.fields.length > 2 && (
                            <span className="text-[10px] text-muted-foreground">+{parsed.fields.length - 2}</span>
                          )}
                        </div>
                      )}
                    </div>

                    {/* 桌面端主摘要行 */}
                    <div
                      role="button"
                      tabIndex={0}
                      onClick={() => setExpandedKey(prev => (prev === rowKey ? null : rowKey))}
                      onKeyDown={e => {
                        if (e.key === "Enter" || e.key === " ") {
                          e.preventDefault()
                          setExpandedKey(prev => (prev === rowKey ? null : rowKey))
                        }
                      }}
                      className={cn(
                        "hidden sm:grid sm:grid-cols-[18px_112px_58px_72px_1fr_32px] items-center gap-2 px-2.5 cursor-pointer select-text",
                        density === "compact" ? "py-1.5 text-xs" : "py-2.5 text-[13px]",
                      )}
                    >
                      <span className="flex items-center justify-center text-muted-foreground/70">
                        {isExpanded ? (
                          <ChevronDown className="h-3.5 w-3.5 text-foreground" />
                        ) : (
                          <ChevronRight className="h-3.5 w-3.5 opacity-60 group-hover:opacity-100" />
                        )}
                      </span>

                      <span
                        className="truncate font-mono text-[11px] tabular-nums text-muted-foreground"
                        title={`${formatFullTimestamp(entry.time)} (${formatRelativeTime(entry.time)})`}
                      >
                        {formatLogTimestamp(entry.time)}
                      </span>

                      <span
                        className={cn(
                          "inline-flex w-fit items-center justify-center rounded border px-1.5 py-0 font-mono text-[10px] font-semibold leading-4",
                          lm.badge,
                        )}
                      >
                        {lm.label}
                      </span>

                      <span
                        className={cn(
                          "inline-flex w-fit max-w-full truncate items-center rounded border px-1.5 py-0 text-[10px] font-medium leading-4",
                          cc.color,
                        )}
                        title={entry.category}
                      >
                        {cc.label}
                      </span>

                      {/* 正文摘要 + 精选行内关键字段 */}
                      <div className="flex min-w-0 items-baseline gap-2 overflow-hidden">
                        <span
                          className={cn(
                            "min-w-0 truncate leading-5",
                            parsed.fields.length > 0 ? "font-medium text-foreground" : "text-foreground/90",
                            levelKey === "error" && "text-destructive",
                          )}
                        >
                          <HighlightText text={parsed.summary} query={search} />
                        </span>

                        {parsed.inlineFields.length > 0 && (
                          <div className="hidden md:flex min-w-0 shrink items-center gap-1.5 overflow-hidden">
                            {parsed.inlineFields.map((field, fi) => (
                              <span
                                key={`${field.key}-${fi}`}
                                className="inline-flex max-w-[240px] items-baseline gap-1 truncate rounded bg-muted/60 px-1.5 py-0 text-[11px] leading-4"
                                title={`${field.label}: ${field.value}`}
                              >
                                <span className="shrink-0 text-muted-foreground">{field.label}</span>
                                <span className="truncate font-mono text-foreground/85">
                                  <HighlightText text={field.value} query={search} />
                                </span>
                              </span>
                            ))}
                            {hiddenFieldCount > 0 && (
                              <span className="shrink-0 text-[10px] text-muted-foreground">
                                +{hiddenFieldCount}
                              </span>
                            )}
                          </div>
                        )}

                        {prettyMeta && (
                          <Badge variant="outline" className="hidden lg:inline-flex shrink-0 px-1 py-0 text-[10px] font-mono">
                            JSON
                          </Badge>
                        )}
                      </div>

                      <div className="flex justify-end">
                        <button
                          type="button"
                          onClick={e => {
                            e.stopPropagation()
                            void handleCopy(rowKey, formatEntryForCopy(entry))
                          }}
                          className="rounded p-1 text-muted-foreground opacity-0 transition-opacity hover:bg-accent hover:text-foreground group-hover:opacity-100 focus:opacity-100"
                          title="复制完整日志行"
                          aria-label="复制完整日志行"
                        >
                          {copiedKey === rowKey ? (
                            <Check className="h-3.5 w-3.5 text-success" />
                          ) : (
                            <Copy className="h-3.5 w-3.5" />
                          )}
                        </button>
                      </div>
                    </div>

                    {/* 展开详情抽屉 */}
                    {isExpanded && (
                      <div className="border-t border-border/60 bg-muted/20 px-3 py-2.5 sm:px-4 sm:py-3 text-xs space-y-3">
                        <div className="flex flex-wrap items-center justify-between gap-2 text-[11px] text-muted-foreground">
                          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-mono tabular-nums">
                            <span>时间: {formatFullTimestamp(entry.time)} ({formatRelativeTime(entry.time)})</span>
                            <span>原始分类: {entry.category || "system"}</span>
                            {typeof entry.id === "number" && <span>ID: #{entry.id}</span>}
                          </div>
                          <Button
                            variant="outline"
                            size="xs"
                            onClick={() => void handleCopy(`${rowKey}-full`, formatEntryForCopy(entry))}
                          >
                            {copiedKey === `${rowKey}-full` ? (
                              <>
                                <Check className="mr-1 h-3 w-3 text-success" />
                                已复制
                              </>
                            ) : (
                              <>
                                <Copy className="mr-1 h-3 w-3" />
                                复制完整日志
                              </>
                            )}
                          </Button>
                        </div>

                        <div className="rounded border border-border/70 bg-background/80 p-2.5 font-mono text-xs leading-relaxed whitespace-pre-wrap break-all text-foreground">
                          <HighlightText text={entry.message} query={search} />
                        </div>

                        {parsed.fields.length > 0 && (
                          <div className="grid grid-cols-1 gap-1.5 sm:grid-cols-2">
                            {parsed.fields.map((field, fi) => {
                              const fKey = `${rowKey}-field-${fi}`
                              return (
                                <div
                                  key={fKey}
                                  className="flex items-start justify-between gap-2 rounded border border-border/60 bg-background/60 px-2.5 py-1.5"
                                >
                                  <div className="min-w-0 flex-1">
                                    <div className="text-[10px] font-medium text-muted-foreground">
                                      {field.label}
                                      {field.label !== field.key ? ` (${field.key})` : ""}
                                    </div>
                                    <div className="mt-0.5 break-all font-mono text-xs text-foreground">
                                      <HighlightText text={field.value} query={search} />
                                    </div>
                                  </div>
                                  <div className="flex shrink-0 items-center gap-0.5 pt-0.5">
                                    <button
                                      type="button"
                                      onClick={() => applyInstantSearch(field.value)}
                                      className="rounded p-1 text-muted-foreground hover:bg-accent hover:text-foreground"
                                      title={`按“${field.value}”筛选`}
                                    >
                                      <Search className="h-3 w-3" />
                                    </button>
                                    <button
                                      type="button"
                                      onClick={() => void handleCopy(fKey, field.value)}
                                      className="rounded p-1 text-muted-foreground hover:bg-accent hover:text-foreground"
                                      title="复制字段值"
                                    >
                                      {copiedKey === fKey ? (
                                        <Check className="h-3 w-3 text-success" />
                                      ) : (
                                        <Copy className="h-3 w-3" />
                                      )}
                                    </button>
                                  </div>
                                </div>
                              )
                            })}
                          </div>
                        )}

                        {prettyMeta && (
                          <div className="space-y-1">
                            <div className="text-[11px] font-medium text-muted-foreground">附加元数据 (Metadata)</div>
                            <pre className="max-h-56 overflow-auto rounded border border-border/70 bg-background/90 p-2.5 font-mono text-[11px] leading-relaxed text-foreground/90">
                              {prettyMeta}
                            </pre>
                          </div>
                        )}
                      </div>
                    )}
                  </div>
                )
              })}
            </div>
          )}
        </div>
      </div>

      {/* 底栏：条数范围与分页 */}
      <div className="flex flex-wrap items-center justify-between gap-3 text-xs text-muted-foreground">
        <div className="tabular-nums">
          {total > 0 ? (
            <>显示第 {rangeStart.toLocaleString()} - {rangeEnd.toLocaleString()} 条，共 {total.toLocaleString()} 条</>
          ) : (
            <>共 0 条记录</>
          )}
          {search && <span className="ml-2 opacity-75">· 搜索范围：近 {searchDays} 天</span>}
        </div>

        {totalPages > 1 && (
          <Pagination
            page={page}
            totalPages={totalPages}
            totalItems={total}
            onPageChange={navigateToPage}
            showFirst
          />
        )}
      </div>

      {/* 清空日志二次确认弹窗 */}
      <Dialog open={clearDialogOpen} onOpenChange={setClearDialogOpen}>
        <DialogContent className="max-w-sm">
          <DialogHeader>
            <DialogTitle>确认清空系统日志？</DialogTitle>
            <DialogDescription>
              将永久删除数据库中全部 {total.toLocaleString()} 条系统日志记录，此操作不可撤销。如需留存建议先点击「导出」。
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" size="xs" onClick={() => setClearDialogOpen(false)} disabled={clearing}>
              取消
            </Button>
            <Button
              variant="destructive"
              size="xs"
              onClick={handleClearConfirm}
              disabled={clearing}
            >
              {clearing ? "清空中..." : "确认清空"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
