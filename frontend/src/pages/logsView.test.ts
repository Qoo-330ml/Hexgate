import test from "node:test"
import assert from "node:assert/strict"
import {
  formatEntryForCopy,
  formatLogMetadata,
  formatLogTimestamp,
  getCategoryStyle,
  normalizeCategory,
  normalizeLogLevel,
  orderEntriesForDisplay,
  parseLogMessage,
  splitHighlightSegments,
  type LogEntry,
} from "./logsView.ts"

test("normalizeCategory maps historical aliases to canonical groups", () => {
  assert.equal(normalizeCategory("server"), "system")
  assert.equal(normalizeCategory("auth"), "system")
  assert.equal(normalizeCategory("config"), "system")
  assert.equal(normalizeCategory("profile"), "system")
  assert.equal(normalizeCategory("115open"), "115")
  assert.equal(normalizeCategory("emby-monitor"), "playback")
  assert.equal(normalizeCategory("organizer"), "organizer")
  assert.equal(getCategoryStyle("organizer").label, "整理")
  assert.equal(getCategoryStyle("subscription").label, "订阅")
  assert.equal(getCategoryStyle("wechatwork").label, "企微")
  assert.equal(getCategoryStyle("hexpool").label, "HexPool")
})

test("normalizeLogLevel normalizes warning alias", () => {
  assert.equal(normalizeLogLevel("warning"), "warn")
  assert.equal(normalizeLogLevel("WARN"), "warn")
  assert.equal(normalizeLogLevel("error"), "error")
  assert.equal(normalizeLogLevel("success"), "success")
  assert.equal(normalizeLogLevel(""), "info")
})

test("parseLogMessage parses pipe-separated fields and tolerates segments without equals", () => {
  const parsed = parseLogMessage(
    "删除 Hexgate 用户记录后清理访客绑定失败 | 用户=alice | 用户ID=123 | 某段没有等号的报错",
  )
  assert.equal(parsed.summary, "删除 Hexgate 用户记录后清理访客绑定失败")
  assert.equal(parsed.fields.length, 2)
  assert.equal(parsed.fields[0].label, "用户")
  assert.equal(parsed.fields[0].value, "alice")
  assert.equal(parsed.fields[1].label, "详情")
  assert.equal(parsed.fields[1].value, "某段没有等号的报错")
})

test("parseLogMessage prioritizes error/resource/user fields for inline preview", () => {
  const parsed = parseLogMessage(
    "播放 (开始) | 来源=/video/a.mkv | 位置=上海 | 资源=黑客帝国 | Emby用户=neo | 115账号=main | IP=1.2.3.4",
  )
  assert.equal(parsed.summary, "播放 (开始)")
  assert.equal(parsed.inlineFields.length, 3)
  assert.deepEqual(
    parsed.inlineFields.map(f => f.label),
    ["资源", "用户", "账号"],
  )
})

test("formatLogTimestamp shows HH:mm:ss for today and includes date for older entries", () => {
  const now = new Date(2026, 11, 9, 23, 30, 0)
  const today = new Date(2026, 11, 9, 8, 5, 9).toISOString()
  const yesterday = new Date(2026, 11, 8, 19, 4, 2).toISOString()
  const lastYear = new Date(2025, 0, 15, 7, 8, 9).toISOString()

  assert.equal(formatLogTimestamp(today, now), "08:05:09")
  assert.equal(formatLogTimestamp(yesterday, now), "12-08 19:04:02")
  assert.equal(formatLogTimestamp(lastYear, now), "2025-01-15 07:08:09")
})

test("splitHighlightSegments highlights case-insensitive matches", () => {
  const segs = splitHighlightSegments("Emby 影子库同步完成 (emby)", "EMBY")
  assert.deepEqual(segs, [
    { text: "Emby", match: true },
    { text: " 影子库同步完成 (", match: false },
    { text: "emby", match: true },
    { text: ")", match: false },
  ])
})

test("orderEntriesForDisplay defaults to newest-first and reverses for terminal stream", () => {
  const entries: LogEntry[] = [
    { id: 3, time: "2026-12-09T12:00:03Z", level: "info", category: "system", message: "newest" },
    { id: 2, time: "2026-12-09T12:00:02Z", level: "info", category: "system", message: "middle" },
    { id: 1, time: "2026-12-09T12:00:01Z", level: "info", category: "system", message: "oldest" },
  ]
  assert.deepEqual(orderEntriesForDisplay(entries, "newest").map(e => e.id), [3, 2, 1])
  assert.deepEqual(orderEntriesForDisplay(entries, "oldest").map(e => e.id), [1, 2, 3])
})

test("formatEntryForCopy and formatLogMetadata produce clean readable output", () => {
  const entry: LogEntry = {
    id: 10,
    time: new Date(2026, 11, 9, 23, 1, 2).toISOString(),
    level: "warning",
    category: "115",
    message: "签到失败",
    metadata: '{"code":403}',
  }
  assert.equal(formatLogMetadata(entry.metadata), '{\n  "code": 403\n}')
  const copied = formatEntryForCopy(entry)
  assert.ok(copied.startsWith("[2026-12-09 23:01:02] [WARN] [115] 签到失败"))
  assert.ok(copied.includes('"code": 403'))
})
