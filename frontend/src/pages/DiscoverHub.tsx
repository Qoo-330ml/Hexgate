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

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-end justify-between gap-3 sm:gap-4">
        <div className="min-w-0">
          <h1 className="text-[22px] sm:text-[24px] font-bold tracking-[-0.03em] text-foreground">订阅与协作</h1>
          <p className="mt-0.5 sm:mt-1 text-[12.5px] sm:text-[13px] text-muted-foreground">
            影视自动追更与 HexPool 协作秒传工作台，源插件与下载器已统一收拢至设置中心
          </p>
        </div>
        <div className="flex w-full sm:w-auto flex-wrap items-center gap-2">
          <SegmentedControl<DiscoverTab>
            value={tab}
            onChange={setTab}
            options={[
              { value: "subs", label: "资源订阅" },
              { value: "hexpool", label: "HexPool 协作" },
            ]}
          />
          <Button
            variant="outline"
            size="sm"
            onClick={() => navigate(tab === "hexpool" ? "/settings/hexpool" : "/settings/extensions")}
          >
            <Settings className="h-3.5 w-3.5" />
            {tab === "hexpool" ? "HexPool 设置" : "源插件与下载器"}
          </Button>
        </div>
      </div>

      {tab === "subs" ? <SubscriptionsPage embedded /> : <HexPoolPage mode="workspace" />}
    </div>
  )
}
