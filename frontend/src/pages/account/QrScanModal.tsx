/**
 * 管理员页扫码弹窗外壳（共享 `QRCodeModal`）。
 *
 * 拆分自 `Account.tsx` 的 `AdminAccountPage`：接管 qrModalOpen / qrTarget 两个 state。
 * 原 `handleQrScan` 先 setQrTarget 再 setQrModalOpen(true)，这里由 handle.open(target) 一次完成，
 * 顺序与结果一致；扫码成功仍回调页面的 handleCookieReady（写 cookie/name、清缓存、拉账号信息、
 * 入自动保存队列的逻辑不变），只是 target 由弹窗持有后作为首个参数传出。
 *
 * 因此打开/关闭扫码不再带动整页（配置、各分区 Cookie 行）重渲染。
 */
import { useImperativeHandle, useState, type Ref } from "react"
import QRCodeModal from "@/components/QRCodeModal"
import type { CookieTarget } from "./types"

export type QrScanModalHandle = {
  /** 打开扫码弹窗并指定目标（原 `setQrTarget(target)` + `setQrModalOpen(true)`） */
  open: (target: CookieTarget) => void
}

type QrScanModalProps = {
  /** 原页面 handleCookieReady，target 为原 qrTarget */
  onCookieReady: (target: CookieTarget, cookie: string, appName: string, accountName?: string) => void
  ref?: Ref<QrScanModalHandle>
}

export default function QrScanModal({ onCookieReady, ref }: QrScanModalProps) {
  const [open, setOpen] = useState(false)
  const [target, setTarget] = useState<CookieTarget | null>(null)

  useImperativeHandle(ref, () => ({
    open: (next: CookieTarget) => {
      setTarget(next)
      setOpen(true)
    },
  }), [])

  return (
    <QRCodeModal
      open={open}
      onClose={() => setOpen(false)}
      onCookieReady={(cookie, appName, accountName) => {
        if (!target) return
        onCookieReady(target, cookie, appName, accountName)
      }}
    />
  )
}
