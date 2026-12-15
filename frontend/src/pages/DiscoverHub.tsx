import { useNavigate, useSearchParams } from "react-router-dom"
import { Settings } from "lucide-react"
import { Button } from "@/components/ui/button"
import { SegmentedControl } from "@/components/ui/segmented-control"
import SubscriptionsPage from "@/pages/Subscriptions"
import HexPoolPage from "@/pages/HexPool"

type DiscoverTab = "subs" | "hexpool"

export default function DiscoverHub() {
  const [searchParams, setSearchParams] = useSearchParams()
  const navigate = useNavigate()
  const tab: DiscoverTab = searchParams.get("tab") === "hexpool" ? "hexpool" : "subs"

  const setTab = (next: DiscoverTab) => {
    setSearchParams({ tab: next }, { replace: true })
  }

  const hubNav = (
    <SegmentedControl<DiscoverTab>
      value={tab}
      onChange={setTab}
      options={[
        { value: "subs", label: "资源订阅" },
        { value: "hexpool", label: "HexPool 协作" },
      ]}
    />
  )

  const settingsAction = (
    <Button
      variant="outline"
      size="sm"
      className="h-8 rounded-full px-3 text-xs"
      onClick={() => navigate(tab === "hexpool" ? "/settings/hexpool" : "/settings/extensions")}
    >
      <Settings className="h-3.5 w-3.5" />
      {tab === "hexpool" ? "HexPool 设置" : "源插件与下载器"}
    </Button>
  )

  if (tab === "subs") {
    return <SubscriptionsPage embedded hubNav={hubNav} settingsAction={settingsAction} />
  }

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-start justify-between gap-3 sm:gap-4">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-3">
            <h1 className="text-[22px] sm:text-[26px] font-bold tracking-[-0.03em] text-foreground">订阅与协作</h1>
            {hubNav}
          </div>
          <p className="mt-1 text-[12.5px] text-muted-foreground">
            HexPool 协作秒传工作台，节点与同步策略已统一收拢至设置中心
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {settingsAction}
        </div>
      </div>

      <HexPoolPage mode="workspace" />
    </div>
  )
}
