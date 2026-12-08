/**
 * 账号页（`Account.tsx`）用到的类型定义。
 */

export type CookieType = "main_cookies" | "guest_cookies"

export type SignInResult = {
  success: boolean
  points: number
  msg: string
  results?: { name: string; success: boolean; points: number; msg?: string; error?: string }[]
}

export type EmbyUserAccount = {
  emby_user_id: string
  emby_user_name: string
  display_name?: string
  is_disabled?: boolean
  last_login_at?: string
}

/** 扫码 / 账号凭据弹窗定位的 cookie 位置 */
export type CookieTarget = { type: CookieType; index: number }
