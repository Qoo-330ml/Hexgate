import { useNavigate, useSearchParams } from "react-router-dom"
import { Settings } from "lucide-react"
import { Button } from "@/components/ui/button"
import { SegmentedControl } from "@/components/ui/segmented-control"
import PlaybackMonitorPage from "@/pages/PlaybackMonitor"
import UserListPage from "@/pages/UserList"

type EmbyTab = "realtime" | "users"

export default function EmbyHub() {
  const [searchParams, setSearchParams] = useSearchParams()
  const navigate = useNavigate()
  const tab: EmbyTab = searchParams.get("tab") === "users" ? "users" : "realtime"

  const setTab = (next: EmbyTab) => {
    setSearchParams({ tab: next }, { replace: true })
  }

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-end justify-between gap-3 sm:gap-4">
        <div className="min-w-0">
          <h1 className="text-[22px] sm:text-[26px] font-bold tracking-[-0.03em] text-foreground">Emby 媒体</h1>
          <p className="mt-0.5 sm:mt-1 text-[12.5px] sm:text-[13px] text-muted-foreground">
            统一查看实时播放活跃、Emby 用户与用户组生命周期
          </p>
        </div>
        <div className="flex w-full sm:w-auto flex-wrap items-center gap-2">
          <SegmentedControl<EmbyTab>
            value={tab}
            onChange={setTab}
            options={[
              { value: "realtime", label: "实时活跃与审计" },
              { value: "users", label: "用户与用户组" },
            ]}
          />
          <Button variant="outline" size="sm" className="rounded-full" onClick={() => navigate("/settings/emby")}>
            <Settings className="h-3.5 w-3.5" />
            风控与服务器设置
          </Button>
        </div>
      </div>

      {tab === "realtime" ? <PlaybackMonitorPage mode="activity" /> : <UserListPage embedded />}
    </div>
  )
}
