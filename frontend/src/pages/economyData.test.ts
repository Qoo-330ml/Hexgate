import assert from "node:assert/strict"
import test from "node:test"

import {
  computeGraceProgress,
  computeUserRedPacketCost,
  deriveCouponStatus,
  formatGranulesDelta,
  getWalletTxTypeLabel,
} from "./economyData.ts"

test("computes grace progress and warning threshold accurately", () => {
  assert.deepEqual(computeGraceProgress(0, 30, 25), { pct: 0, remainingDays: 30, isWarning: false })
  assert.deepEqual(computeGraceProgress(25, 30, 25), { pct: 83, remainingDays: 5, isWarning: true })
  assert.deepEqual(computeGraceProgress(35, 30, 25), { pct: 100, remainingDays: 0, isWarning: true })
})

test("computes user red packet fee with ceiling rounding", () => {
  assert.deepEqual(computeUserRedPacketCost(100, 5), { fee: 5, totalDeduct: 105 })
  assert.deepEqual(computeUserRedPacketCost(101, 5), { fee: 6, totalDeduct: 107 })
  assert.deepEqual(computeUserRedPacketCost(100, 0), { fee: 0, totalDeduct: 100 })
})

test("derives coupon lifecycle status", () => {
  const now = new Date("2026-06-15T12:00:00Z").getTime()
  assert.equal(
    deriveCouponStatus({ enabled: false, claimed_count: 0, max_claims: 5, remaining_granules: 50 }, now).code,
    "disabled"
  )
  assert.equal(
    deriveCouponStatus({ enabled: true, claimed_count: 5, max_claims: 5, remaining_granules: 0 }, now).code,
    "exhausted"
  )
  assert.equal(
    deriveCouponStatus(
      { enabled: true, claimed_count: 1, max_claims: 5, remaining_granules: 40, expires_at: "2026-06-14T00:00:00Z" },
      now
    ).code,
    "expired"
  )
  assert.equal(
    deriveCouponStatus(
      { enabled: true, claimed_count: 1, max_claims: 5, remaining_granules: 40, expires_at: "2026-06-16T00:00:00Z" },
      now
    ).code,
    "active"
  )
})

test("formats deltas and transaction labels", () => {
  assert.equal(formatGranulesDelta(20), "+20")
  assert.equal(formatGranulesDelta(-15), "-15")
  assert.equal(getWalletTxTypeLabel("invite_rebate"), "邀请首单返利")
  assert.equal(getWalletTxTypeLabel("unknown_code"), "unknown_code")
})
