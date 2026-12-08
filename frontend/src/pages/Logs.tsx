import { useEffect, useState, useRef, useCallback, useMemo } from "react"
import { Badge } from "@/components/ui/badge"
import { Card, CardContent } from "@/components/ui/card"
import { Button } from "@/components/ui/button"
import { EmptyState } from "@/components/ui/empty-state"
import { FilterRow, type FilterOption } from "@/components/ui/filter-row"
import { Input } from "@/components/ui/input"
import { Pagination } from "@/components/ui/pagination"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Separator } from "@/components/ui/separator"
import { apiFetch, copyText } from "@/lib/utils"
import {
  ScrollText,
  Search,
  Trash2,
  Pause,
  Play,
  Info,
  CheckCircle,
  AlertTriangle,
  XCircle,
  Copy,
  Filter,
  Bug,
} from "lucide-react"

interface LogEntry {
  id?: number
  time: string
  level: string
  category: string
  message: string
}

interface LogResponse {
  entries: LogEntry[]
  total: number
  page: number
  total_pages: number
  latest_id?: number
  truncated?: boolean
}

const LOG_PAGE_SIZE = 50

// 搜索时间范围（天）：与后端 days 参数一致，默认 7 天，最大 30 天。
const LOG_SEARCH_WINDOWS = [
  { value: "1", label: "近 1 天" },
  { value: "7", label: "近 7 天" },
  { value: "30", label: "近 30 天" },
]
const DEFAULT_LOG_SEARCH_DAYS = "7"

// 用 0 分隔，避免搜索词里含有分隔符时产生相同的键
function logFilterKey(level: string, category: string, search: string, page: number, paused: boolean, searchDays: string): string {
  return [level, category, search, String(page), paused ? "1" : "0", searchDays].join("\u0000")
}

const levelConfig: Record<string, { icon: typeof Info; color: string; bg: string; label: string }> = {
  info: { icon: Info, color: "text-info", bg: "bg-brand-blue/10 border-info/25", label: "信息" },
  success: { icon: CheckCircle, color: "text-success", bg: "bg-success/10 border-success/30", label: "成功" },
  warn: { icon: AlertTriangle, color: "text-warning", bg: "bg-warning/10 border-warning/30", label: "警告" },
  error: { icon: XCircle, color: "text-destructive", bg: "bg-destructive/10 border-destructive/30", label: "错误" },
}

const categoryConfig: Record<string, { label: string; color: string }> = {
  strm: { label: "Strm", color: "bg-muted text-foreground" },
  system: { label: "系统", color: "bg-info/10 text-info" },
  caddy: { label: "Caddy", color: "bg-success/10 text-success" },
  "115": { label: "115", color: "bg-destructive/10 text-destructive" },
  "115open": { label: "115Open", color: "bg-sky-500/10 text-sky-500" },
  playback: { label: "播放", color: "bg-purple-500/10 text-purple-500" },
  ban: { label: "封禁", color: "bg-red-500/10 text-red-500" },
  upload: { label: "上传", color: "bg-cyan-500/10 text-cyan-500" },
  cron: { label: "定时", color: "bg-pink-500/10 text-pink-500" },
  download: { label: "下载", color: "bg-emerald-500/10 text-emerald-500" },
  file: { label: "文件", color: "bg-amber-500/10 text-amber-500" },
  proxy: { label: "代理", color: "bg-indigo-500/10 text-indigo-500" },
  other: { label: "其他", color: "bg-muted/60 text-muted-foreground" },
}

const categoryAliases: Record<string, string> = {
  auth: "system",
  config: "system",
  server: "system",
  "emby-monitor": "playback",
}

const categoriesWithAliases = new Set(Object.values(categoryAliases))

const categoryColors = [
  "bg-violet-500/10 text-violet-500",
  "bg-rose-500/10 text-rose-500",
  "bg-sky-500/10 text-sky-500",
  "bg-lime-500/10 text-lime-500",
  "bg-teal-500/10 text-teal-500",
  "bg-fuchsia-500/10 text-fuchsia-500",
]

function normalizeCategory(cat: string): string {
  return categoryAliases[cat] || cat
}

function getCategoryStyle(cat: string): { label: string; color: string } {
  const normalized = normalizeCategory(cat)
  if (categoryConfig[normalized]) return categoryConfig[normalized]
  let hash = 0
  for (let i = 0; i < normalized.length; i++) {
    hash = ((hash << 5) - hash + normalized.charCodeAt(i)) | 0
  }
  return { label: normalized, color: categoryColors[Math.abs(hash) % categoryColors.length] }
}

interface StructuredField {
  key: string
  label: string
  value: string
}

const fieldLabels: Record<string, string> = {
  "来源": "来源",
  "路径": "路径",
  "用户": "用户",
  "内容": "内容",
  "IP": "IP",
  "位置": "位置",
  "进度": "进度",
  "会话": "会话",
  "错误": "错误",
  "客户端": "客户端",
  "设备": "设备",
  "时长": "时长",
  "驱动": "驱动",
}

function parseStructuredMessage(message: string): { action: string; fields: StructuredField[] } | null {
  const parts = message.split(" | ")
  if (parts.length < 2) return null

  const fields: StructuredField[] = []
  for (let i = 1; i < parts.length; i++) {
    const eqIdx = parts[i].indexOf("=")
    if (eqIdx === -1) return null
    const key = parts[i].slice(0, eqIdx).trim()
    const value = parts[i].slice(eqIdx + 1).trim()
    if (!key || !value) return null
    if (key === "用户ID") continue
    fields.push({ key, label: fieldLabels[key] || key, value })
  }

  return { action: parts[0].trim(), fields }
}

function orderStructuredFields(fields: StructuredField[]): StructuredField[] {
  const trailing = new Set(["来源", "路径", "内容"])
  return [
    ...fields.filter(field => !trailing.has(field.key)),
    ...fields.filter(field => trailing.has(field.key)),
  ]
}

function relativeTime(timeStr: string): string {
  const t = new Date(timeStr)
  const now = new Date()
  const diff = Math.floor((now.getTime() - t.getTime()) / 1000)
  if (diff < 5) return "刚刚"
  if (diff < 60) return `${diff} 秒前`
  if (diff < 3600) return `${Math.floor(diff / 60)} 分钟前`
  if (diff < 86400) return `${Math.floor(diff / 3600)} 小时前`
  return t.toLocaleString("zh-CN", { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" })
}

function formatTime(timeStr: string): string {
  return new Date(timeStr).toLocaleTimeString("zh-CN", { hour: "2-digit", minute: "2-digit", second: "2-digit" })
}

function sameLogEntries(a: LogEntry[], b: LogEntry[]): boolean {
  if (a.length !== b.length) return false
  for (let i = 0; i < a.length; i++) {
    if (
      a[i].id !== b[i].id ||
      a[i].time !== b[i].time ||
      a[i].level !== b[i].level ||
      a[i].category !== b[i].category ||
      a[i].message !== b[i].message
    ) {
      return false
    }
  }
  return true
}

export default function LogsPage() {
  const [entries, setEntries] = useState<LogEntry[]>([])
  const [autoScroll, setAutoScroll] = useState(true)
  const [paused, setPaused] = useState(false)
  const [levelFilter, setLevelFilter] = useState("")
  const [categoryFilter, setCategoryFilter] = useState("")
  const [search, setSearch] = useState("")
  const [searchInput, setSearchInput] = useState("")
  // 搜索时间范围（天）：只对带搜索词的请求生效，默认近 7 天（与后端 days 默认值一致）。
  const [searchDays, setSearchDays] = useState(DEFAULT_LOG_SEARCH_DAYS)
  const [copiedIdx, setCopiedIdx] = useState<number | null>(null)
  const [categories, setCategories] = useState<string[]>([])
  const [debug115Enabled, setDebug115Enabled] = useState(false)
  const [page, setPage] = useState(1)
  const [totalPages, setTotalPages] = useState(1)
  const [total, setTotal] = useState(0)
  const containerRef = useRef<HTMLDivElement>(null)
  const searchTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const autoScrollRef = useRef(autoScroll)
  const logsFetchInFlightRef = useRef(false)
  // 增量拉取游标：>0 时轮询只取比它更新的记录；筛选/翻页/暂停变化时失效回退全量拉取。
  const latestLogIdRef = useRef(0)
  const needsFullFetchRef = useRef(true)
  // 请求失效控制：筛选键变化或产生新请求时，旧请求的响应整体丢弃
  const requestSeqRef = useRef(0)
  const currentFilterKeyRef = useRef(logFilterKey("", "", "", 1, false, DEFAULT_LOG_SEARCH_DAYS))
  // 已提交的列表快照，用于增量合并按 id 去重与计数
  const entriesRef = useRef<LogEntry[]>([])

  useEffect(() => {
    entriesRef.current = entries
  }, [entries])

  useEffect(() => {
    autoScrollRef.current = autoScroll
  }, [autoScroll])

  const fetchDebug115Status = useCallback(async () => {
    try {
      const res = await apiFetch("/api/debug/115")
      const data = await res.json()
      setDebug115Enabled(data.enabled)
    } catch {
      // ignore
    }
  }, [])

  const toggleDebug115 = useCallback(async () => {
    const newState = !debug115Enabled
    try {
      await apiFetch("/api/debug/115", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ enabled: newState }),
      })
      setDebug115Enabled(newState)
    } catch {
      // ignore
    }
  }, [debug115Enabled])

  const fetchCategories = useCallback(async () => {
    try {
      const res = await apiFetch("/api/logs/categories")
      const data = await res.json()
      setCategories(data.categories || [])
    } catch {
      // ignore
    }
  }, [])

  const buildLogParams = useCallback((includeTotal: boolean) => {
    const params = new URLSearchParams()
    if (levelFilter) params.set("level", levelFilter)
    const mergedCategoryFilter = categoryFilter === "115" || categoriesWithAliases.has(categoryFilter)
    if (categoryFilter && !mergedCategoryFilter) params.set("category", categoryFilter)
    if (search) {
      params.set("search", search)
      params.set("days", searchDays)
    }
    params.set("limit", String(LOG_PAGE_SIZE))
    if (!includeTotal) params.set("include_total", "false")
    return { params, mergedCategoryFilter }
  }, [levelFilter, categoryFilter, search, searchDays])

  const fetchLogTotals = useCallback(async () => {
    const { params } = buildLogParams(true)

    try {
      const res = await apiFetch(`/api/logs?${params}`)
      const data: LogResponse = await res.json()
      setTotal(data.total)
      setTotalPages(data.total_pages || 1)
    } catch {
      // ignore totals refresh errors
    }
  }, [buildLogParams])

  const loadLogs = useCallback(async (params: URLSearchParams): Promise<LogResponse> => {
    const res = await apiFetch(`/api/logs?${params}`)
    return (await res.json()) as LogResponse
  }, [])

  // 响应是否仍然对应当前筛选条件与最新请求；否则整体丢弃（不改 entries/游标/全量标记）
  const isCurrentLogRequest = useCallback((requestKey: string, seq: number) => {
    return seq === requestSeqRef.current && requestKey === currentFilterKeyRef.current
  }, [])

  const filterByMergedCategory = useCallback((nextEntries: LogEntry[], mergedCategoryFilter: boolean) => {
    return mergedCategoryFilter
      ? nextEntries.filter(e => normalizeCategory(e.category) === categoryFilter)
      : nextEntries
  }, [categoryFilter])

  // 全量替换：字段完全一致时不触发重渲染
  const applyFullEntries = useCallback((nextEntries: LogEntry[]) => {
    setEntries(prev => sameLogEntries(prev, nextEntries) ? prev : nextEntries)
  }, [])

  // 增量合并：按 id 去重（不依赖文案相等判断），并用 id 判定是否有变化
  const applyIncrementalEntries = useCallback((nextEntries: LogEntry[]) => {
    const knownIds = new Set(
      entriesRef.current
        .map(e => e.id)
        .filter((id): id is number => typeof id === "number")
    )
    const fresh = nextEntries.filter(e => typeof e.id !== "number" || !knownIds.has(e.id))
    if (fresh.length === 0) return
    setEntries(prev => [...fresh, ...prev].slice(0, LOG_PAGE_SIZE))
    setTotal(prev => prev + fresh.length)
  }, [])

  const fetchLogs = useCallback(async () => {
    if (paused) return
    // auto-refresh only applies to page 1 (latest logs)
    if (page > 1) return
    // 页面不可见时暂停轮询，恢复可见时由 visibilitychange 立即补拉一次
    if (typeof document !== "undefined" && document.hidden) return
    if (logsFetchInFlightRef.current) return
    logsFetchInFlightRef.current = true

    const requestKey = logFilterKey(levelFilter, categoryFilter, search, page, paused, searchDays)
    const seq = ++requestSeqRef.current

    try {
      // 第 1 页、无搜索、已有游标且未要求全量刷新时走增量拉取
      const incremental = !needsFullFetchRef.current && latestLogIdRef.current > 0 && !search
      const { params, mergedCategoryFilter } = buildLogParams(false)
      if (incremental) params.set("after_id", String(latestLogIdRef.current))

      let data = await loadLogs(params)
      if (!isCurrentLogRequest(requestKey, seq)) return

      if (incremental && data.truncated) {
        // 增量窗口被 limit 截断：中间记录可能缺失，放弃增量，立刻全量拉取第 1 页并重置游标
        needsFullFetchRef.current = true
        latestLogIdRef.current = 0
        const { params: fullParams } = buildLogParams(false)
        data = await loadLogs(fullParams)
        if (!isCurrentLogRequest(requestKey, seq)) return
        if (typeof data.latest_id === "number" && data.latest_id > 0) {
          latestLogIdRef.current = data.latest_id
        }
        needsFullFetchRef.current = false
        applyFullEntries(filterByMergedCategory(data.entries || [], mergedCategoryFilter))
        setPage(1)
        return
      }

      if (typeof data.latest_id === "number" && data.latest_id > 0) {
        latestLogIdRef.current = data.latest_id
      }
      needsFullFetchRef.current = false

      const nextEntries = filterByMergedCategory(data.entries || [], mergedCategoryFilter)
      if (incremental) {
        applyIncrementalEntries(nextEntries)
        return
      }

      applyFullEntries(nextEntries)
      setPage(1)
    } catch {
      // ignore fetch errors on page
    } finally {
      logsFetchInFlightRef.current = false
    }
  }, [buildLogParams, paused, page, levelFilter, categoryFilter, search, loadLogs, isCurrentLogRequest, filterByMergedCategory, applyFullEntries, applyIncrementalEntries])

  const navigateToPage = useCallback(async (newPage: number) => {
    if (newPage < 1) return
    setPage(newPage)

    if (newPage === 1) {
      setPaused(false)
      return // fetchLogs interval will pick it up
    }

    setPaused(true)

    const { params, mergedCategoryFilter } = buildLogParams(true)
    params.set("page", String(newPage))

    try {
      const res = await apiFetch(`/api/logs?${params}`)
      const data: LogResponse = await res.json()
      const nextEntries = data.entries || []
      const filteredEntries = mergedCategoryFilter
        ? nextEntries.filter(e => normalizeCategory(e.category) === categoryFilter)
        : nextEntries
      setEntries(prev => sameLogEntries(prev, filteredEntries) ? prev : filteredEntries)
      setTotal(data.total)
      setTotalPages(data.total_pages || 1)
    } catch {
      // ignore
    }
  }, [buildLogParams])

  // 筛选条件、翻页、暂停状态变化时增量游标失效，改回全量拉取；
  // 同时让在途请求的响应失效（筛选键 + seq 双重校验）。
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

  // 页面不可见时暂停轮询，恢复可见时立即补拉一次（全量，避免隐藏期间的中间记录漏掉）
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
    const t = setInterval(fetchLogTotals, 30000)
    return () => {
      clearTimeout(start)
      clearInterval(t)
    }
  }, [fetchLogTotals])

  // 当筛选条件变化时，回到第1页
  useEffect(() => {
    setPage(prev => {
      if (prev <= 1) return prev
      setPaused(false)
      return 1
    })
  }, [levelFilter, categoryFilter, search, searchDays])

  useEffect(() => {
    const start = setTimeout(fetchCategories, 0)
    const t = setInterval(fetchCategories, 10000)
    return () => {
      clearTimeout(start)
      clearInterval(t)
    }
  }, [fetchCategories])

  useEffect(() => {
    const start = setTimeout(fetchDebug115Status, 0)
    return () => clearTimeout(start)
  }, [fetchDebug115Status])

  useEffect(() => {
    if (!autoScroll || !containerRef.current) return
    containerRef.current.scrollTop = containerRef.current.scrollHeight
  }, [entries, autoScroll])

  const handleScroll = () => {
    if (!containerRef.current) return
    const { scrollTop, scrollHeight, clientHeight } = containerRef.current
    const nextAutoScroll = scrollHeight - scrollTop - clientHeight < 50
    if (autoScrollRef.current === nextAutoScroll) return
    autoScrollRef.current = nextAutoScroll
    setAutoScroll(nextAutoScroll)
  }

  const handleSearchInput = (value: string) => {
    setSearchInput(value)
    if (searchTimerRef.current) clearTimeout(searchTimerRef.current)
    searchTimerRef.current = setTimeout(() => setSearch(value), 300)
  }

  const handleCopy = async (idx: number, message: string) => {
    try {
      await copyText(message)
      setCopiedIdx(idx)
      setTimeout(() => setCopiedIdx(null), 2000)
    } catch {
      // ignore
    }
  }

  const handleClear = async () => {
    try {
      await apiFetch("/api/logs/clear", { method: "POST" })
      setEntries([])
    } catch {
      // ignore
    }
  }

  const levelCounts = useMemo(() => entries.reduce((acc, e) => {
    acc[e.level] = (acc[e.level] || 0) + 1
    return acc
  }, {} as Record<string, number>), [entries])

  const allCategories = useMemo(() => Array.from(new Set(
    (categories.length > 0 ? categories : entries.map(e => e.category))
      .filter(Boolean)
      .map(normalizeCategory)
  )), [categories, entries])
  const levelOptions: FilterOption[] = useMemo(() => ["", "info", "success", "warn", "error"].map(level => ({
    value: level,
    activeClass: level ? levelConfig[level].bg : "bg-primary/10",
    label: level === "" ? (
      "全部"
    ) : (
      <>
        {(() => {
          const Icon = levelConfig[level].icon
          return <Icon className="h-3 w-3" />
        })()}
        {levelConfig[level].label}
        {levelCounts[level] ? (
          <span className="ml-0.5 opacity-60">({levelCounts[level]})</span>
        ) : null}
      </>
    ),
  })), [levelCounts])
  const categoryOptions: FilterOption[] = useMemo(() => ["", ...allCategories].map(cat => {
    const cs = cat ? getCategoryStyle(cat) : null
    return {
      value: cat,
      activeClass: cat ? cs?.color : "bg-primary/10",
      label: cat === "" ? "全部" : cs?.label || cat,
    }
  }), [allCategories])
  const renderedEntries = useMemo(() => [...entries].reverse(), [entries])

  return (
    <div className="space-y-6">
        <div className="flex flex-col sm:flex-row sm:items-center justify-between gap-3">
          <div>
          <h2 className="text-lg font-semibold tracking-tight text-foreground">系统日志</h2>
        </div>
        <div className="flex gap-2 shrink-0">
          <Button
            variant={debug115Enabled ? "secondary" : "outline"}
            size="xs"
            className={debug115Enabled ? "bg-destructive/10 text-destructive hover:bg-destructive/15" : ""}
            onClick={toggleDebug115}
          >
            <Bug className="mr-2 h-3.5 w-3.5" />
            115 Debug
          </Button>
          <Button variant="outline" size="xs" onClick={handleClear}>
            <Trash2 className="mr-2 h-3.5 w-3.5 text-destructive" />
            清空日志
          </Button>
          <Button
            variant={paused ? "secondary" : "outline"}
            size="xs"
            className={paused ? "bg-primary/10 text-primary hover:bg-primary/15" : ""}
            onClick={() => setPaused(!paused)}
          >
            {paused ? (
              <><Play className="mr-2 h-3.5 w-3.5" />继续</>
            ) : (
              <><Pause className="mr-2 h-3.5 w-3.5" />暂停</>
            )}
          </Button>
        </div>
      </div>

      <Separator />

      <div className="flex flex-col gap-3">
        <div className="flex items-center gap-2">
          <div className="relative w-full sm:max-w-xs">
            <Search className="absolute left-2.5 top-2.5 h-3.5 w-3.5 text-muted-foreground" />
            <Input
              placeholder="搜索日志内容..."
              value={searchInput}
              onChange={e => handleSearchInput(e.target.value)}
              className="pl-9"
            />
          </div>
          <Select value={searchDays} onValueChange={setSearchDays}>
            <SelectTrigger
              className="h-8 w-[104px] shrink-0"
              title="搜索结果的时间范围（仅搜索时生效）"
              aria-label="搜索结果时间范围"
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {LOG_SEARCH_WINDOWS.map(option => (
                <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>

        <FilterRow
          icon={<Filter className="h-3.5 w-3.5 text-muted-foreground" />}
          options={levelOptions}
          value={levelFilter}
          onChange={setLevelFilter}
        />

        <FilterRow
          icon={<ScrollText className="h-3.5 w-3.5 text-muted-foreground" />}
          options={categoryOptions}
          value={categoryFilter}
          onChange={setCategoryFilter}
        />
      </div>

      <Card className="bg-card/42">
        <CardContent className="p-0">
          <div
            ref={containerRef}
            onScroll={handleScroll}
            className="max-h-[calc(100vh-360px)] sm:max-h-[calc(100vh-360px)] min-h-[300px] sm:min-h-[400px] overflow-y-auto scrollbar-hide"
          >
            {entries.length === 0 ? (
              <EmptyState className="m-4 py-16" icon={<ScrollText />} title="暂无日志记录" description="系统运行后将在此显示日志" />
            ) : (
              <div className="divide-y">
                {renderedEntries.map((entry, idx) => {
                  const lc = levelConfig[entry.level]
                  const cc = getCategoryStyle(entry.category)
                  const Icon = lc?.icon || Info
                  return (
                    <div
                      key={typeof entry.id === "number" ? `log-${entry.id}` : `${entry.time}-${entry.level}-${entry.category}-${entry.message}`}
                      className={`flex items-start gap-3 px-4 py-2.5 transition-colors hover:bg-muted/30 ${
                        entry.level === "error" ? "bg-destructive/5" : ""
                      }`}
                    >
                      <div className="mt-0.5 shrink-0">
                        <Icon className={`h-3.5 w-3.5 ${lc?.color || "text-muted-foreground"}`} />
                      </div>
                      <div className="flex-1 min-w-0">
                        {(() => {
                          const parsed = parseStructuredMessage(entry.message)
                          if (parsed) {
                            return (
                              <div className="space-y-2">
                                <div className="flex items-center gap-2 flex-wrap">
                                  <span className="text-sm font-medium leading-relaxed">
                                    {parsed.action}
                                  </span>
                                  {cc && (
                                    <Badge className={`shrink-0 text-[10px] ${cc.color}`}>
                                      {cc.label}
                                    </Badge>
                                  )}
	                                </div>
	                                <div className="flex flex-wrap items-center gap-2">
	                                  {orderStructuredFields(parsed.fields).map((f, fi) => (
                                    <span
                                      key={fi}
                                      className="inline-flex min-w-0 items-baseline gap-1 rounded-md bg-muted/30 px-2 py-0.5 text-xs leading-relaxed"
                                    >
                                      <span className="shrink-0 text-muted-foreground">{f.label}:</span>
                                      <span className="break-all text-foreground/85">{f.value}</span>
                                    </span>
                                  ))}
                                </div>
                              </div>
                            )
                          }
                          return (
                            <div className="flex items-center gap-2 flex-wrap">
                              <span className="text-sm leading-relaxed break-all">
                                {entry.message}
                              </span>
                              {cc && (
                                <Badge className={`shrink-0 text-[10px] ${cc.color}`}>
                                  {cc.label}
                                </Badge>
                              )}
                            </div>
                          )
                        })()}
                        <div className="flex items-center gap-2 mt-1">
                          <span className="text-[11px] text-muted-foreground" title={new Date(entry.time).toLocaleString("zh-CN")}>
                            {formatTime(entry.time)}
                          </span>
                          <span className="text-[11px] text-muted-foreground/60">
                            {relativeTime(entry.time)}
                          </span>
                        </div>
                      </div>
                      <Button
                        variant="ghost"
                        size="icon-sm"
                        onClick={() => handleCopy(idx, entry.message)}
                        className="shrink-0 mt-0.5"
                        title="复制日志"
                      >
                        {copiedIdx === idx ? (
                          <CheckCircle className="h-3.5 w-3.5 text-success" />
                        ) : (
                          <Copy className="h-3.5 w-3.5 text-muted-foreground" />
                        )}
                      </Button>
                    </div>
                  )
                })}
              </div>
            )}
          </div>
        </CardContent>
      </Card>

      <div className="flex items-center justify-between gap-4">
        {!autoScroll && entries.length > 10 && page === 1 ? (
          <Button
            variant="outline"
            size="xs"
            onClick={() => {
              setAutoScroll(true)
              if (containerRef.current) {
                containerRef.current.scrollTop = containerRef.current.scrollHeight
              }
            }}
          >
            滚动到最新
          </Button>
        ) : (
          <div />
        )}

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
    </div>
  )
}
