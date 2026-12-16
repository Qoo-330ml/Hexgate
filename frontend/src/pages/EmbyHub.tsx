import { useNavigate, useSearchParams } from "react-router-dom"
import { SlidersHorizontal } from "lucide-react"
import { Button } from "@/components/ui/button"
import { SegmentedControl } from "@/components/ui/segmented-control"
import PlaybackMonitorPage from "@/pages/PlaybackMonitor"
import DirectCachePanel from "@/pages/playback-monitor/DirectCachePanel"
import MediaSegmentsPanel from "@/pages/emby/MediaSegmentsPanel"
import UserListPage from "@/pages/UserList"

type EmbyTab = "realtime" | "users" | "cache" | "segments"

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
    <div className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-3">
          <h1 className="text-[21px] sm:text-[24px] font-bold tracking-[-0.03em] text-foreground">Emby</h1>
          <SegmentedControl<EmbyTab>
            value={tab}
            onChange={setTab}
            options={[
              { value: "realtime", label: "活跃与审计" },
              { value: "cache", label: "直链缓存" },
              { value: "segments", label: "片头片尾" },
              { value: "users", label: "用户管理" },
            ]}
          />
        </div>
        <Button variant="outline" size="sm" className="rounded-full" onClick={() => navigate("/settings/emby")}>
          <SlidersHorizontal className="h-3.5 w-3.5" />
          风控与接入
        </Button>
      </div>

      {tab === "realtime" ? (
        <PlaybackMonitorPage mode="activity" />
      ) : tab === "cache" ? (
        <DirectCachePanel />
      ) : tab === "segments" ? (
        <MediaSegmentsPanel />
      ) : (
        <UserListPage embedded />
      )}
    </div>
  )
}
