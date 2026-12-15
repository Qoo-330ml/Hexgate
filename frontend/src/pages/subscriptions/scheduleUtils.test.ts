import assert from "node:assert/strict"
import test from "node:test"

import {
  addDaysToISODate,
  buildMonthCalendarCells,
  formatEpisodeLabel,
  formatScheduleDayLabel,
  formatShortAirDate,
  groupScheduleEntriesByDate,
} from "./scheduleUtils.ts"

test("adds days cleanly across month and year boundaries without timezone drift", () => {
  assert.equal(addDaysToISODate("2026-12-31", 1), "2027-01-01")
  assert.equal(addDaysToISODate("2026-12-14", -1), "2026-12-13")
  assert.equal(addDaysToISODate("invalid", 1), "")
})

test("formats relative day labels and short air dates", () => {
  assert.equal(formatScheduleDayLabel("2026-12-14", "2026-12-14"), "今天 · 12月14日 周一")
  assert.equal(formatScheduleDayLabel("2026-12-15", "2026-12-14"), "明天 · 12月15日 周二")
  assert.equal(formatScheduleDayLabel("2026-12-13", "2026-12-14"), "昨天 · 12月13日 周日")
  assert.equal(formatScheduleDayLabel("2027-01-02", "2026-12-14"), "2027年1月2日 周六")

  assert.equal(formatShortAirDate("2026-12-14", "2026-12-14"), "今天")
  assert.equal(formatShortAirDate("2026-12-15", "2026-12-14"), "明天")
  assert.equal(formatShortAirDate("2026-12-18", "2026-12-14"), "12-18")
  assert.equal(formatShortAirDate("2027-01-02", "2026-12-14"), "2027-01-02")
})

test("formats episode labels for movie and tv", () => {
  assert.equal(formatEpisodeLabel("movie", 0, 0), "正片")
  assert.equal(formatEpisodeLabel("tv", 1, 5), "S01E05")
  assert.equal(formatEpisodeLabel("tv", 12, 10), "S12E10")
})

test("builds Monday-first month calendar grid cells", () => {
  // 2026-12-01 is Tuesday -> grid starts on Monday 2026-11-30 and has 35 cells (5 rows).
  const cells = buildMonthCalendarCells(2026, 12)
  assert.equal(cells.length, 35)
  assert.deepEqual(cells[0], { dateStr: "2026-11-30", day: 30, inCurrentMonth: false })
  assert.deepEqual(cells[1], { dateStr: "2026-12-01", day: 1, inCurrentMonth: true })
  assert.deepEqual(cells[cells.length - 1], { dateStr: "2027-01-03", day: 3, inCurrentMonth: false })
})

test("groups schedule entries chronologically by air_date", () => {
  const groups = groupScheduleEntriesByDate([
    { id: 1, air_date: "2026-12-16" },
    { id: 2, air_date: "2026-12-14" },
    { id: 3, air_date: "2026-12-16" },
    { id: 4, air_date: "  " },
  ])
  assert.equal(groups.length, 2)
  assert.equal(groups[0].date, "2026-12-14")
  assert.deepEqual(groups[0].items.map(i => i.id), [2])
  assert.equal(groups[1].date, "2026-12-16")
  assert.deepEqual(groups[1].items.map(i => i.id), [1, 3])
})
