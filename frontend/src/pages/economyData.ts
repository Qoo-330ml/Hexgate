import type { PointsCoupon, PointsShopItemType } from "@/lib/economy"

export const SHOP_ITEM_TYPE_META: Record<
  PointsShopItemType,
  { label: string; shortLabel: string; description: string }
> = {
  renew_days: {
    label: "积分续费天数",
    shortLabel: "会员续费",
    description: "延长账号有效期并清零到期宽限扣分天数",
  },
  ip_boost_temp: {
    label: "临时并发扩容",
    shortLabel: "临时并发",
    description: "临时提升同时在线 IP 上限，到期系统自动回退",
  },
  ip_boost_perm: {
    label: "永久并发扩容",
    shortLabel: "永久并发",
    description: "永久提升账号同时在线 IP 上限",
  },
  group_trial: {
    label: "用户分组体验",
    shortLabel: "分组体验",
    description: "临时加入指定高级分组，到期自动退出",
  },
  unban_pack: {
    label: "到期封禁解封包",
    shortLabel: "自助解封",
    description: "仅适用于到期宽限耗尽触发的自动封禁",
  },
  invite_code: {
    label: "个人邀请码",
    shortLabel: "邀请码",
    description: "生成专属注册链接，好友首单现金付费返 10% 等值积分",
  },
}

export const WALLET_TX_TYPE_LABELS: Record<string, string> = {
  checkin: "每日签到",
  cashback: "消费返积分",
  invite_rebate: "邀请首单返利",
  airdrop: "运营空投",
  coupon_claim: "领取口令红包",
  order_points_unhold: "订单退回预扣",
  order_points_refund: "退款退回积分",
  shop_redeem: "积分商城兑换",
  grace_deduct: "到期宽限扣分",
  self_unban: "积分解封账号",
  order_points_hold: "支付抵扣预扣",
  coupon_create: "发出口令红包",
  coupon_fee: "红包手续费",
  cashback_clawback: "退款扣回返积分",
  invite_rebate_clawback: "退款扣回邀请返利",
  admin_adjust: "系统调整",
}

export function getWalletTxTypeLabel(type: string): string {
  return WALLET_TX_TYPE_LABELS[type] || type || "其他变动"
}

export function formatGranulesDelta(delta: number): string {
  if (delta > 0) return `+${delta}`
  return `${delta}`
}

export function computeGraceProgress(deductedDays: number, maxDays: number, warnDay: number): {
  pct: number
  remainingDays: number
  isWarning: boolean
} {
  const safeMax = Math.max(1, maxDays)
  const clamped = Math.max(0, Math.min(deductedDays, safeMax))
  return {
    pct: Math.round((clamped / safeMax) * 100),
    remainingDays: Math.max(0, safeMax - clamped),
    isWarning: clamped >= Math.max(1, warnDay),
  }
}

export function computeUserRedPacketCost(totalGranules: number, feePct: number): {
  fee: number
  totalDeduct: number
} {
  const safeTotal = Math.max(0, Math.floor(totalGranules))
  const safeFeePct = Math.max(0, Math.min(30, feePct))
  const fee = safeFeePct > 0 ? Math.ceil((safeTotal * safeFeePct) / 100) : 0
  return { fee, totalDeduct: safeTotal + fee }
}

export function deriveCouponStatus(coupon: Pick<PointsCoupon, "enabled" | "expires_at" | "claimed_count" | "max_claims" | "remaining_granules">, nowMs = Date.now()): {
  code: "active" | "exhausted" | "expired" | "disabled"
  label: string
} {
  if (!coupon.enabled) return { code: "disabled", label: "已停用" }
  if (coupon.claimed_count >= coupon.max_claims || coupon.remaining_granules <= 0) {
    return { code: "exhausted", label: "已抢光" }
  }
  if (coupon.expires_at && new Date(coupon.expires_at).getTime() <= nowMs) {
    return { code: "expired", label: "已过期" }
  }
  return { code: "active", label: "可领取" }
}
