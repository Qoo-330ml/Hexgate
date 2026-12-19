import { useCallback, useState } from "react"
import { apiFetch } from "@/lib/utils"
import { getErrorMessage } from "@/lib/config"
import type {
  SubscriptionActivity,
  SubscriptionAttempt,
  SubscriptionDetail,
} from "./types"

type NotifyFn = (variant: "success" | "error", text: string) => void

export function useSubscriptionDetail(
  notify: NotifyFn,
  refreshBase: () => Promise<void>,
) {
  const [open, setOpen] = useState(false)
  const [loading, setLoading] = useState(false)
  const [detail, setDetail] = useState<SubscriptionDetail | null>(null)
  const [activities, setActivities] = useState<SubscriptionActivity[]>([])
  const [attempts, setAttempts] = useState<SubscriptionAttempt[]>([])
  const [searchingSub, setSearchingSub] = useState(false)
  const [grabbingWantedId, setGrabbingWantedId] = useState<number>(0)
  const [reselectingWantedId, setReselectingWantedId] = useState<number>(0)
  const [restoringDeletionId, setRestoringDeletionId] = useState<number>(0)
  const [savingPolicy, setSavingPolicy] = useState(false)

  const openDetail = useCallback(async (id: number) => {
    setOpen(true)
    setLoading(true)
    try {
      const [detRes, actRes, attRes] = await Promise.all([
        apiFetch(`/api/subscriptions/${id}`),
        apiFetch(`/api/subscriptions/${id}/activities?limit=30`),
        apiFetch(`/api/subscriptions/${id}/attempts`),
      ])
      if (!detRes.ok) {
        const errData = await detRes.json().catch(() => ({}))
        setOpen(false)
        throw new Error(errData.error || `加载订阅详情失败 (HTTP ${detRes.status})`)
      }
      const d = await detRes.json()
      setDetail(d.subscription || null)
      if (actRes.ok) {
        const a = await actRes.json()
        setActivities(Array.isArray(a.activities) ? a.activities : [])
      }
      if (attRes.ok) {
        const t = await attRes.json()
        setAttempts(Array.isArray(t.attempts) ? t.attempts : [])
      } else {
        setAttempts([])
      }
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setLoading(false)
    }
  }, [notify])

  const closeDetail = useCallback(() => {
    setOpen(false)
  }, [])

  const clearIfMatches = useCallback((id: number) => {
    setDetail(prev => {
      if (prev?.id === id) {
        setOpen(false)
        return null
      }
      return prev
    })
  }, [])

  const reloadIfOpen = useCallback((id: number) => {
    if (detail?.id === id) {
      void openDetail(id)
    }
  }, [detail?.id, openDetail])

  const handleSearchNow = useCallback(async (subId: number) => {
    setSearchingSub(true)
    try {
      const res = await apiFetch(`/api/subscriptions/${subId}/search-now`, { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "立即搜源失败")
      notify(
        "success",
        `已检索 ${data.queried_sources || 0} 个源（${data.fetched_items || 0} 条结果，命中 ${data.matched_items || 0} 条），投递 ${data.dispatched_units || 0} 单元`,
      )
      await Promise.all([openDetail(subId), refreshBase()])
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setSearchingSub(false)
    }
  }, [notify, openDetail, refreshBase])

  const handleEpisodeFloor = useCallback(async (
    subId: number,
    seasonNumber: number,
    floor: number,
    dismiss: boolean,
  ) => {
    try {
      const res = await apiFetch(`/api/subscriptions/${subId}/episode-floor`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ season_number: seasonNumber, floor, dismiss }),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "操作失败")
      notify("success", dismiss ? "已忽略提示" : `已将第 ${seasonNumber} 季扩展至至少 ${floor} 集`)
      setDetail(data.subscription)
      await refreshBase()
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    }
  }, [notify, refreshBase])

  const handleGrabWanted = useCallback(async (subId: number, wantedId: number) => {
    setGrabbingWantedId(wantedId)
    try {
      const res = await apiFetch(`/api/subscriptions/${subId}/wanted/${wantedId}/grab-now`, { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "单集抓取失败")
      notify("success", `单集抓取完成：命中 ${data.matched_items || 0} 条，投递 ${data.dispatched_units || 0} 单元`)
      await Promise.all([openDetail(subId), refreshBase()])
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setGrabbingWantedId(0)
    }
  }, [notify, openDetail, refreshBase])

  const handleReselectWanted = useCallback(async (subId: number, wantedId: number) => {
    setReselectingWantedId(wantedId)
    try {
      const res = await apiFetch(`/api/subscriptions/${subId}/wanted/${wantedId}/reselect`, { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "重选失败")
      notify("success", "已拉黑旧候选并重置工单为待选状态")
      if (data.subscription) setDetail(data.subscription)
      await refreshBase()
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setReselectingWantedId(0)
    }
  }, [notify, refreshBase])

  const handleRestoreDeletion = useCallback(async (deletionId: number) => {
    setRestoringDeletionId(deletionId)
    try {
      const res = await apiFetch(`/api/deletions/pending/${deletionId}/restore`, { method: "POST" })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "恢复失败")
      notify("success", `已从延迟回收站恢复旧云端文件 (#${deletionId})，取消自动清理`)
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setRestoringDeletionId(0)
    }
  }, [notify])

  const handleSavePolicy = useCallback(async (subId: number, payload: Record<string, unknown>) => {
    setSavingPolicy(true)
    try {
      const res = await apiFetch(`/api/subscriptions/${subId}`, {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "更新订阅失败")
      notify("success", "订阅策略已更新并重新对账")
      if (data.subscription) setDetail(data.subscription)
      await Promise.all([openDetail(subId), refreshBase()])
    } catch (err: unknown) {
      notify("error", getErrorMessage(err))
    } finally {
      setSavingPolicy(false)
    }
  }, [notify, openDetail, refreshBase])

  return {
    open,
    loading,
    detail,
    activities,
    attempts,
    searchingSub,
    grabbingWantedId,
    reselectingWantedId,
    restoringDeletionId,
    savingPolicy,
    openDetail,
    closeDetail,
    clearIfMatches,
    reloadIfOpen,
    handleSearchNow,
    handleEpisodeFloor,
    handleGrabWanted,
    handleReselectWanted,
    handleRestoreDeletion,
    handleSavePolicy,
  }
}
