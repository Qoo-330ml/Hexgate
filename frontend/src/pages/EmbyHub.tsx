import { Suspense, lazy } from "react"
import { useNavigate, useSearchParams } from "react-router-dom"
import { SlidersHorizontal } from "lucide-react"
import { Button } from "@/components/ui/button"
import { SegmentedControl } from "@/components/ui/segmented-control"

const PlaybackMonitorPage = lazy(() => import("@/pages/PlaybackMonitor"))
const DirectCachePanel = lazy(() => import("@/pages/playback-monitor/DirectCachePanel"))
const MediaSegmentsPanel = lazy(() => import("@/pages/emby/MediaSegmentsPanel"))
const UserListPage = lazy(() => import("@/pages/UserList"))

function EmbyTabFallback() {
  return (
    <div className="animate-pulse space-y-4">
      <div className="h-24 rounded-[18px] border border-border bg-card" />
      <div className="h-56 rounded-[18px] border border-border bg-card" />
    </div>
  )
}

type EmbyTab = "realtime" | "users" | "cache" | "segments"

const EMBY_TAB_OPTIONS: { value: EmbyTab; label: string }[] = [
  { value: "realtime", label: "活跃与审计" },
  { value: "cache", label: "直链缓存" },
  { value: "segments", label: "片头片尾" },
  { value: "users", label: "用户管理" },
]

export default function EmbyHub() {
  const [searchParams, setSearchParams] = useSearchParams()
  const navigate = useNavigate()
  const rawTab = searchParams.get("tab")
  const tab: EmbyTab =
    rawTab === "users"
      ? "users"
      : rawTab === "cache"
        ? "cache"
        : rawTab === "segments"
          ? "segments"
          : "realtime"

  const setTab = (next: EmbyTab) => {
    setSearchParams({ tab: next }, { replace: true })
  }

  return (
    <div className="space-y-6">
      <header className="flex flex-col gap-3 md:flex-row md:items-center md:justify-between">
        <div className="flex items-center justify-between gap-3 md:min-w-0 md:justify-start">
          <h1 className="hg-page-title shrink-0">Emby</h1>
          <Button variant="secondary" size="sm" className="shrink-0 rounded-full md:hidden" onClick={() => navigate("/settings/emby")}>
            <SlidersHorizontal className="h-3.5 w-3.5 text-primary" />
            风控与接入
          </Button>
          <div className="hidden md:block min-w-0 overflow-x-auto no-scrollbar">
            <SegmentedControl<EmbyTab>
              value={tab}
              onChange={setTab}
              options={EMBY_TAB_OPTIONS}
            />
          </div>
        </div>
        <div className="min-w-0 max-w-full overflow-x-auto no-scrollbar md:hidden">
          <SegmentedControl<EmbyTab>
            value={tab}
            onChange={setTab}
            className="w-max min-w-full"
            options={EMBY_TAB_OPTIONS}
          />
        </div>
        <Button variant="secondary" size="sm" className="hidden shrink-0 rounded-full md:inline-flex" onClick={() => navigate("/settings/emby")}>
          <SlidersHorizontal className="h-3.5 w-3.5 text-primary" />
          风控与接入
        </Button>
      </header>

      <Suspense fallback={<EmbyTabFallback />}>
        {tab === "realtime" ? (
          <PlaybackMonitorPage mode="activity" />
        ) : tab === "cache" ? (
          <DirectCachePanel />
        ) : tab === "segments" ? (
          <MediaSegmentsPanel />
        ) : (
          <UserListPage embedded />
        )}
      </Suspense>
    </div>
  )
}
