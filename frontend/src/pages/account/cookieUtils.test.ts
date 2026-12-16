import { describe, it } from "node:test"
import assert from "node:assert/strict"
import {
  extract115UserID,
  groupGuestCookieEntries,
  inferCookieAppLabel,
  isEmbyUserBoundElsewhere,
  maskCookiePreview,
  summarize115PoolCapacity,
} from "./cookieUtils.ts"
import type { CookieEntry } from "../../lib/config.ts"
import type { AccountInfoData } from "../../features/account/types.ts"

function mkCookie(partial: Partial<CookieEntry>): CookieEntry {
  return {
    name: "",
    enabled: true,
    cookie: "",
    ...partial,
  }
}

describe("cookieUtils multi-cookie helpers", () => {
  it("extracts 115 UID from standard cookie strings", () => {
    assert.equal(extract115UserID("UID=89231102_A1_1760012; CID=9f812; SEID=e4120"), "89231102")
    assert.equal(extract115UserID("CID=abc; UID=4012988_T1; SEID=xyz"), "4012988")
    assert.equal(extract115UserID("CID=abc; SEID=xyz"), "")
    assert.equal(extract115UserID(""), "")
  })

  it("infers app terminal label from name or cookie UID marker", () => {
    assert.equal(inferCookieAppLabel("主号 QAndroid"), "QAndroid")
    assert.equal(inferCookieAppLabel("Transfer 115 iOS"), "115 iOS")
    assert.equal(inferCookieAppLabel("Momo 微信小程序"), "微信小程序")
    assert.equal(inferCookieAppLabel("客厅", "UID=12345_T1_999; CID=x"), "TV")
    assert.equal(inferCookieAppLabel("自定义", ""), "")
  })

  it("masks cookie string safely for compact previews", () => {
    assert.equal(maskCookiePreview(""), "未填写 Cookie")
    assert.equal(maskCookiePreview("CID=1; UID=89231102_A1_176; SEID=2"), "UID=89231102_A1_176 ···")
  })

  it("groups guest cookies sharing the same 115 UID while keeping empty entries separate", () => {
    const entries: CookieEntry[] = [
      mkCookie({ name: "A QAndroid", cookie: "UID=4012988_A1; CID=1" }),
      mkCookie({ name: "B QAndroid", cookie: "UID=4012991_A1; CID=2" }),
      mkCookie({ name: "A TV", cookie: "UID=4012988_T1; CID=3" }),
      mkCookie({ name: "空小号 1", cookie: "" }),
      mkCookie({ name: "空小号 2", cookie: "" }),
    ]

    const groups = groupGuestCookieEntries(entries)
    assert.equal(groups.length, 4)
    assert.equal(groups[0].uid, "4012988")
    assert.deepEqual(groups[0].indices, [0, 2])
    assert.equal(groups[1].uid, "4012991")
    assert.deepEqual(groups[1].indices, [1])
    assert.equal(groups[2].key, "idx:3")
    assert.equal(groups[3].key, "idx:4")
  })

  it("deduplicates pool capacity across multiple cookies of the same account", () => {
    const TB = 1024 ** 4
    const mainCookies = [
      mkCookie({ name: "主号 QAndroid", enabled: true, cookie: "UID=89231102_A1; CID=1" }),
      mkCookie({ name: "主号 TV", enabled: true, cookie: "UID=89231102_T1; CID=2" }),
      mkCookie({ name: "主号 网页版", enabled: false, cookie: "UID=89231102_A1; CID=3" }),
    ]
    const guestCookies = [
      mkCookie({ name: "小号A QAndroid", enabled: true, load_balance_enabled: true, cookie: "UID=4012988_A1; CID=1" }),
      mkCookie({ name: "小号A TV", enabled: true, load_balance_enabled: true, cookie: "UID=4012988_T1; CID=2" }),
    ]
    const infos: Record<string, AccountInfoData> = {
      "main_cookies:0": { user_name: "Main", face: "", level_name: "SVIP", expire: 0, total_size: 100 * TB, used_size: 40 * TB },
      "main_cookies:1": { user_name: "Main", face: "", level_name: "SVIP", expire: 0, total_size: 100 * TB, used_size: 40 * TB },
      "guest_cookies:0": { user_name: "GuestA", face: "", level_name: "VIP", expire: 0, total_size: 15 * TB, used_size: 13.5 * TB },
      "guest_cookies:1": { user_name: "GuestA", face: "", level_name: "VIP", expire: 0, total_size: 15 * TB, used_size: 13.5 * TB },
    }

    const groups = groupGuestCookieEntries(guestCookies)
    const summary = summarize115PoolCapacity(mainCookies, groups, infos)

    assert.equal(summary.totalBytes, 115 * TB)
    assert.equal(summary.usedBytes, 53.5 * TB)
    assert.equal(summary.warningCount, 1)
    assert.equal(summary.activeAccountCount, 2)
    assert.equal(summary.onlineSlotCount, 4)
    assert.equal(summary.totalSlotCount, 5)
    assert.equal(summary.publicPoolCount, 1)
  })

  it("ignores sibling cookies of the same guest group when checking Emby binding conflicts", () => {
    const guests = [
      mkCookie({ bound_emby_users: [{ id: "u1", name: "Qoo" }] }),
      mkCookie({ bound_emby_users: [{ id: "u1", name: "Qoo" }] }),
      mkCookie({ bound_emby_users: [{ id: "u2", name: "Alex" }] }),
    ]

    assert.equal(isEmbyUserBoundElsewhere(guests, "u1", [0, 1]), false)
    assert.equal(isEmbyUserBoundElsewhere(guests, "u2", [0, 1]), true)
  })
})
