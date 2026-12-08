/**
 * 管理员页「账号凭据」弹窗（账号信息块、同播复制/自动签到、访客空间达量清理、Cookie 列表编辑）。
 *
 * 拆分自 `Account.tsx` 的 `AdminAccountPage.renderCredentialsDialog`：接管 credentialsTarget
 * 一个 state。弹窗内所有写入仍走页面回调（updateCookie / updateConfig / addCookie / removeCookie /
 * fetchCookieAccountInfo），因此自动保存、缓存写入（saveAccountInfoCache）与请求时机保持不变。
 *
 * 与页面的交互（同原实现）：
 * - 行内「账号凭据」→ handle.open(target) 并触发 fetchCookieAccountInfo（原 openCredentials）；
 * - 删除某条 cookie 时原 removeCookie 会调整 credentialsTarget，改为调用 handle.onCookieRemoved，
 *   判定条件与原 setCredentialsTarget(prev => ...) 完全一致；
 * - 「扫码获取」先关闭弹窗再打开扫码（原 handleCredentialsQrScan 的两步顺序不变）。
 */
import { useImperativeHandle, useState, type Ref } from "react"
import { Button } from "@/components/ui/button"
import { Switch } from "@/components/ui/switch"
import { Textarea } from "@/components/ui/textarea"
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Plus, QrCode, RefreshCw, Trash2 } from "lucide-react"
import AccountInfoBlock from "@/features/account/AccountInfoBlock"
import type { AccountInfoData } from "@/features/account/types"
import { type ConfigData, type ConfigValue, type CookieEntry } from "@/lib/config"
import GuestCleanupRange from "./GuestCleanupRange"
import { getCookieInfoKey, getCookieLabel } from "./cookieUtils"
import type { CookieTarget, CookieType } from "./types"

export type CredentialsDialogHandle = {
  /** 打开弹窗（原 `setCredentialsTarget({ type, index })`） */
  open: (target: CookieTarget) => void
  /** 删除某条 cookie 后同步弹窗指向（原 removeCookie 内对 credentialsTarget 的调整） */
  onCookieRemoved: (type: CookieType, index: number) => void
}

type CredentialsDialogProps = {
  /** 原 `config.cookies` */
  cookies: ConfigData["cookies"]
  cookieAccountInfos: Record<string, AccountInfoData>
  loadingCookieInfo: Record<string, boolean>
  /** 原 `fetchCookieAccountInfo` */
  onFetchInfo: (type: CookieType, index: number, force?: boolean) => void
  /** 原 `updateCookie` */
  onUpdateCookie: <K extends keyof CookieEntry>(type: CookieType, index: number, field: K, value: CookieEntry[K]) => void
  /** 原 `updateConfig` */
  onUpdateConfig: (path: string[], value: ConfigValue) => void
  /** 原 `addCookie` */
  onAddCookie: (type: CookieType) => void
  /** 原 `removeCookie` */
  onRemoveCookie: (type: CookieType, index: number) => void
  /** 原 `handleQrScan`（弹窗内先关闭自身再调用） */
  onScan: (type: CookieType, index: number) => void
  /** 原 `updateGuestCleanupLow` */
  onGuestCleanupLowChange: (index: number, value: number) => void
  /** 原 `updateGuestCleanupHigh` */
  onGuestCleanupHighChange: (index: number, value: number) => void
  ref?: Ref<CredentialsDialogHandle>
}

export default function CredentialsDialog({ cookies, cookieAccountInfos, loadingCookieInfo, onFetchInfo, onUpdateCookie, onUpdateConfig, onAddCookie, onRemoveCookie, onScan, onGuestCleanupLowChange, onGuestCleanupHighChange, ref }: CredentialsDialogProps) {
  const [target, setTarget] = useState<CookieTarget | null>(null)

  useImperativeHandle(ref, () => ({
    open: (next: CookieTarget) => setTarget(next),
    onCookieRemoved: (type: CookieType, index: number) => setTarget(prev => {
      if (!prev || prev.type !== type) return prev
      if (prev.index === index) return null
      if (prev.index > index) return { ...prev, index: prev.index - 1 }
      return prev
    }),
  }), [])

  const entry = target ? cookies[target.type][target.index] : null
  const infoKey = target ? getCookieInfoKey(target.type, target.index) : ""

  const handleCredentialsQrScan = (type: CookieType, index: number) => {
    setTarget(null)
    onScan(type, index)
  }

  return (
    <Dialog open={Boolean(target)} onOpenChange={open => {
      if (!open) setTarget(null)
    }}>
      <DialogContent className="max-w-3xl bg-card">
        <DialogHeader>
          <DialogTitle>账号凭据</DialogTitle>
        </DialogHeader>

        {target && entry && (
          <div className="space-y-5">
            <div>
              {cookieAccountInfos[infoKey] || loadingCookieInfo[infoKey] ? (
                <AccountInfoBlock
                  info={cookieAccountInfos[infoKey] || null}
                  loading={loadingCookieInfo[infoKey] || false}
                  onRefresh={() => onFetchInfo(target.type, target.index, true)}
                />
              ) : (
                <div className="flex min-h-[70px] flex-col items-center justify-center gap-2 rounded-md bg-muted/20 p-2.5 text-center">
                  <p className="text-xs text-muted-foreground">尚未获取账号信息</p>
                  <Button variant="outline" size="xs" onClick={() => onFetchInfo(target.type, target.index, true)} className="bg-card hover:bg-[var(--color-surface-hover)]">
                    <RefreshCw className="h-3.5 w-3.5" />获取账号信息
                  </Button>
                </div>
              )}
            </div>

            <div className="space-y-3 border-t border-border/50 pt-4">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div>
                  <h4 className="text-sm font-medium">账号设置</h4>
                  <p className="text-xs text-muted-foreground">这些设置保存时会随账号配置一起提交。</p>
                </div>
              </div>
              <div className="grid gap-2 sm:grid-cols-2">
                <label className="flex items-center justify-between gap-3 px-1 py-1.5">
                  <span className="text-sm">同播复制</span>
                  <Switch
                    checked={cookies.coplay_copy_enabled}
                    onCheckedChange={v => onUpdateConfig(["cookies", "coplay_copy_enabled"], v)}
                  />
                </label>
                <label className="flex items-center justify-between gap-3 px-1 py-1.5">
                  <span className="text-sm">自动签到</span>
                  <Switch
                    checked={cookies.sign_in_enabled}
                    onCheckedChange={v => onUpdateConfig(["cookies", "sign_in_enabled"], v)}
                  />
                </label>
              </div>
            </div>

            {target.type === "guest_cookies" && (
              <div className="space-y-3 border-t border-border/50 pt-4">
                <div className="flex items-center justify-between gap-3">
                  <div>
                    <h4 className="text-sm font-medium">空间达量清理</h4>
                    <p className="text-xs text-muted-foreground">
                      仅作用于当前访客账号；达到 {entry.guest_cleanup_high ?? 90}% 后删除该账号 Hexgate 目录中最早添加的文件，清理到 {entry.guest_cleanup_low ?? 70}%。
                    </p>
                  </div>
                  <Switch
                    checked={Boolean(entry.guest_cleanup_enabled)}
                    onCheckedChange={v => onUpdateCookie("guest_cookies", target.index, "guest_cleanup_enabled", v)}
                  />
                </div>
                <GuestCleanupRange
                  entry={entry}
                  onLowChange={value => onGuestCleanupLowChange(target.index, value)}
                  onHighChange={value => onGuestCleanupHighChange(target.index, value)}
                />
              </div>
            )}

            <div className="space-y-3 border-t border-border/50 pt-4">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <h4 className="text-sm font-medium">Cookie</h4>
                <Button variant="outline" size="xs" onClick={() => onAddCookie(target.type)} className="bg-card hover:bg-[var(--color-surface-hover)]">
                  <Plus className="h-3.5 w-3.5" />添加
                </Button>
              </div>
              {cookies[target.type].length > 0 ? (
                <div className="space-y-4">
                  {cookies[target.type].map((cookieEntry, cookieIndex) => (
                    <div key={getCookieInfoKey(target.type, cookieIndex)} className="space-y-2">
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <div className="flex flex-wrap items-center gap-2">
                          <div>
                            <h5 className="text-sm font-medium">{getCookieLabel(target.type, cookieIndex, cookieEntry)}</h5>
                            <p className="text-xs text-muted-foreground">Cookie #{cookieIndex + 1}</p>
                          </div>
                          <label className="flex items-center gap-1.5 cursor-pointer">
                            <Switch checked={cookieEntry.enabled} onCheckedChange={v => onUpdateCookie(target.type, cookieIndex, "enabled", v)} />
                            <span className="text-xs text-muted-foreground whitespace-nowrap">{cookieEntry.enabled ? "启用" : "禁用"}</span>
                          </label>
                        </div>
                        <div className="flex items-center gap-1">
                          <Button variant="outline" size="xs" onClick={() => handleCredentialsQrScan(target.type, cookieIndex)} className="bg-card hover:bg-[var(--color-surface-hover)]">
                            <QrCode className="h-3.5 w-3.5" />扫码获取
                          </Button>
                          <Button variant="ghost" size="xs" onClick={() => onRemoveCookie(target.type, cookieIndex)} className="text-destructive hover:text-destructive">
                            <Trash2 className="h-3.5 w-3.5" />删除
                          </Button>
                        </div>
                      </div>
                      <Textarea
                        value={cookieEntry.cookie}
                        onChange={e => onUpdateCookie(target.type, cookieIndex, "cookie", e.target.value)}
                        placeholder="从浏览器开发者工具复制 115 网盘 Cookie，或点击「扫码获取」"
                        className="min-h-[46px] py-1.5"
                      />
                    </div>
                  ))}
                </div>
              ) : (
                <div className="bg-muted/20 p-3 text-center space-y-2">
                  <p className="text-xs text-muted-foreground">尚未配置 Cookie</p>
                  <Button variant="outline" size="xs" onClick={() => onAddCookie(target.type)} className="bg-card hover:bg-[var(--color-surface-hover)]">
                    <Plus className="h-3.5 w-3.5" />添加 Cookie
                  </Button>
                </div>
              )}
            </div>
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}
