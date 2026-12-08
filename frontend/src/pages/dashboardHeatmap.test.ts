import assert from "node:assert/strict"
import test from "node:test"

import {
  aggregatePlaybackCountsByDate,
  buildPlaybackHeatmapWeek,
  formatPlaybackHeatmapMonth,
  formatPlaybackHeatmapWeekLabel,
  takeRecentPlaybackHeatmapWeeks,
} from "./dashboardHeatmap.ts"

test("keeps only the most recent twelve weeks for the dashboard", () => {
  const weeks = ["week-1", "week-2", "week-3", "week-4", "week-5", "week-6", "week-7", "week-8", "week-9", "week-10", "week-11", "week-12", "week-13"]

  assert.deepEqual(takeRecentPlaybackHeatmapWeeks(weeks), ["week-2", "week-3", "week-4", "week-5", "week-6", "week-7", "week-8", "week-9", "week-10", "week-11", "week-12", "week-13"])
})

test("aggregates hourly playback points into daily totals", () => {
  const counts = aggregatePlaybackCountsByDate([
    { date: "2026-07-13", count: 2 },
    { date: "2026-07-13", count: 3 },
    { date: "2026-07-14", count: 1 },
  ])

  assert.deepEqual([...counts.entries()], [
    ["2026-07-13", 5],
    ["2026-07-14", 1],
  ])
})

test("builds seven day cells from a Monday week start", () => {
  const days = buildPlaybackHeatmapWeek(
    { start_date: "2026-07-13", end_date: "2026-07-19" },
    new Map([["2026-07-15", 4]]),
  )

  assert.deepEqual(days, [
    { date: "2026-07-13", count: 0 },
    { date: "2026-07-14", count: 0 },
    { date: "2026-07-15", count: 4 },
    { date: "2026-07-16", count: 0 },
    { date: "2026-07-17", count: 0 },
    { date: "2026-07-18", count: 0 },
    { date: "2026-07-19", count: 0 },
  ])
})

test("formats month labels for the heatmap axis", () => {
  assert.equal(formatPlaybackHeatmapMonth("2026-07-13"), "7月")
  assert.equal(formatPlaybackHeatmapMonth("invalid"), "")
})

test("formats week start labels for the heatmap axis", () => {
  assert.equal(formatPlaybackHeatmapWeekLabel("2026-07-13"), "7/13")
  assert.equal(formatPlaybackHeatmapWeekLabel("invalid"), "")
})
