const WEEKDAYS_CN = ["周日", "周一", "周二", "周三", "周四", "周五", "周六"]

export type CalendarDayCell = {
  dateStr: string
  day: number
  inCurrentMonth: boolean
}

export function pad2(n: number): string {
  return String(n).padStart(2, "0")
}

export function getLocalTodayString(now: Date = new Date()): string {
  return `${now.getFullYear()}-${pad2(now.getMonth() + 1)}-${pad2(now.getDate())}`
}

export function parseISODateParts(dateStr: string): { year: number; month: number; day: number } | null {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(dateStr.trim())
  if (!m) return null
  const year = Number(m[1])
  const month = Number(m[2])
  const day = Number(m[3])
  if (month < 1 || month > 12 || day < 1 || day > 31) return null
  const probe = new Date(Date.UTC(year, month - 1, day))
  if (
    probe.getUTCFullYear() !== year ||
    probe.getUTCMonth() !== month - 1 ||
    probe.getUTCDate() !== day
  ) {
    return null
  }
  return { year, month, day }
}

export function addDaysToISODate(dateStr: string, deltaDays: number): string {
  const parts = parseISODateParts(dateStr)
  if (!parts) return ""
  const dt = new Date(Date.UTC(parts.year, parts.month - 1, parts.day + deltaDays))
  return `${dt.getUTCFullYear()}-${pad2(dt.getUTCMonth() + 1)}-${pad2(dt.getUTCDate())}`
}

export function getWeekdayCN(dateStr: string): string {
  const parts = parseISODateParts(dateStr)
  if (!parts) return ""
  const dt = new Date(Date.UTC(parts.year, parts.month - 1, parts.day))
  return WEEKDAYS_CN[dt.getUTCDay()] ?? ""
}

export function formatScheduleDayLabel(dateStr: string, todayStr: string): string {
  const parts = parseISODateParts(dateStr)
  if (!parts) return dateStr
  const weekday = getWeekdayCN(dateStr)
  const todayParts = parseISODateParts(todayStr)
  const sameYear = todayParts ? parts.year === todayParts.year : true
  const dateText = sameYear ? `${parts.month}月${parts.day}日` : `${parts.year}年${parts.month}月${parts.day}日`

  if (dateStr === todayStr) return `今天 · ${dateText} ${weekday}`
  if (todayStr && dateStr === addDaysToISODate(todayStr, 1)) return `明天 · ${dateText} ${weekday}`
  if (todayStr && dateStr === addDaysToISODate(todayStr, -1)) return `昨天 · ${dateText} ${weekday}`
  return `${dateText} ${weekday}`
}

export function formatShortAirDate(dateStr: string, todayStr: string): string {
  const parts = parseISODateParts(dateStr)
  if (!parts) return dateStr
  if (dateStr === todayStr) return "今天"
  if (todayStr && dateStr === addDaysToISODate(todayStr, 1)) return "明天"
  const todayParts = parseISODateParts(todayStr)
  if (todayParts && parts.year !== todayParts.year) {
    return `${parts.year}-${pad2(parts.month)}-${pad2(parts.day)}`
  }
  return `${pad2(parts.month)}-${pad2(parts.day)}`
}

export function formatEpisodeLabel(kind: string, season: number, episode: number): string {
  if (kind === "movie") return "正片"
  if (season > 0 && episode > 0) {
    return `S${pad2(season)}E${pad2(episode)}`
  }
  if (episode > 0) return `E${pad2(episode)}`
  return "正片"
}

export function buildMonthCalendarCells(year: number, month: number): CalendarDayCell[] {
  const firstDay = new Date(Date.UTC(year, month - 1, 1))
  // Convert Sunday=0..Saturday=6 into Monday=0..Sunday=6
  const startOffset = (firstDay.getUTCDay() + 6) % 7
  const daysInMonth = new Date(Date.UTC(year, month, 0)).getUTCDate()
  const totalCells = Math.ceil((startOffset + daysInMonth) / 7) * 7

  const firstMonthStr = `${year}-${pad2(month)}-01`
  const gridStartStr = addDaysToISODate(firstMonthStr, -startOffset)
  const cells: CalendarDayCell[] = []
  for (let i = 0; i < totalCells; i++) {
    const dateStr = addDaysToISODate(gridStartStr, i)
    const parts = parseISODateParts(dateStr)!
    cells.push({
      dateStr,
      day: parts.day,
      inCurrentMonth: parts.year === year && parts.month === month,
    })
  }
  return cells
}

export function groupScheduleEntriesByDate<T extends { air_date: string }>(
  items: T[],
): Array<{ date: string; items: T[] }> {
  const map = new Map<string, T[]>()
  for (const item of items) {
    const date = item.air_date.trim()
    if (!date) continue
    const list = map.get(date) || []
    list.push(item)
    map.set(date, list)
  }
  return Array.from(map.entries())
    .sort((a, b) => a[0].localeCompare(b[0]))
    .map(([date, list]) => ({ date, items: list }))
}
