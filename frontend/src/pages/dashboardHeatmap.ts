export interface PlaybackHeatmapPointLike {
  date: string
  count: number
}

export interface PlaybackHeatmapWeekLike {
  start_date: string
  end_date: string
}

export interface PlaybackHeatmapDay {
  date: string
  count: number
}

export function takeRecentPlaybackHeatmapWeeks<T>(weeks: ReadonlyArray<T>, maxWeeks = 12) {
  if (maxWeeks <= 0) return []
  return weeks.slice(-maxWeeks)
}

export function aggregatePlaybackCountsByDate(points: ReadonlyArray<PlaybackHeatmapPointLike>) {
  const counts = new Map<string, number>()
  for (const point of points) {
    if (!point.date) continue
    const count = Number.isFinite(point.count) ? point.count : 0
    counts.set(point.date, (counts.get(point.date) || 0) + count)
  }
  return counts
}

export function buildPlaybackHeatmapWeek(week: PlaybackHeatmapWeekLike, dailyCounts: ReadonlyMap<string, number>) {
  const start = new Date(`${week.start_date}T00:00:00`)
  return Array.from({ length: 7 }, (_, dayIndex): PlaybackHeatmapDay => {
    const date = new Date(start)
    date.setDate(date.getDate() + dayIndex)
    const dateKey = date.toLocaleDateString("sv-SE")
    return { date: dateKey, count: dailyCounts.get(dateKey) || 0 }
  })
}

export function formatPlaybackHeatmapMonth(dateKey: string) {
  const date = new Date(`${dateKey}T00:00:00`)
  return Number.isNaN(date.getTime()) ? "" : `${date.getMonth() + 1}月`
}

export function formatPlaybackHeatmapWeekLabel(dateKey: string) {
  const date = new Date(`${dateKey}T00:00:00`)
  return Number.isNaN(date.getTime()) ? "" : `${date.getMonth() + 1}/${date.getDate()}`
}
