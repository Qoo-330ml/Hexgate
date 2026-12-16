import { useNavigate, useSearchParams } from "react-router-dom"
import { SlidersHorizontal } from "lucide-react"
import { Button } from "@/components/ui/button"
import { SegmentedControl } from "@/components/ui/segmented-control"
import { useUiModulePrefs } from "@/lib/uiModules"
import SubscriptionsPage from "@/pages/Subscriptions"
import HexPoolPage from "@/pages/HexPool"

type DiscoverTab = "subs" | "hexpool"

export default function DiscoverHub() {
  const [searchParams, setSearchParams] = useSearchParams()
  const navigate = useNavigate()
  const [modulePrefs] = useUiModulePrefs()

  const showBoth = modulePrefs.subscriptions && modulePrefs.hexpool
  const requestedHexPool = searchParams.get("tab") === "hexpool"
  const tab: DiscoverTab =
    !modulePrefs.subscriptions && modulePrefs.hexpool
      ? "hexpool"
      : requestedHexPool && modulePrefs.hexpool
        ? "hexpool"
        : "subs"

  const setTab = (next: DiscoverTab) => {
    setSearchParams({ tab: next }, { replace: true })
  }

  const hubNav = showBoth ? (
    <SegmentedControl<DiscoverTab>
      value={tab}
      onChange={setTab}
      options={[
        { value: "subs", label: "资源订阅" },
        { value: "hexpool", label: "HexPool" },
      ]}
    />
  ) : undefined

  const settingsAction = (
    <Button
      variant="outline"
      size="sm"
      className="h-8 rounded-full px-3 text-xs"
      onClick={() => navigate(tab === "hexpool" ? "/settings/hexpool" : "/settings/extensions")}
    >
      <SlidersHorizontal className="h-3.5 w-3.5" />
      {tab === "hexpool" ? "HexPool 设置" : "源与下载器"}
    </Button>
  )

  if (tab === "subs") {
    return <SubscriptionsPage embedded hubNav={hubNav} settingsAction={settingsAction} />
  }

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-3">
          <h1 className="text-[21px] sm:text-[24px] font-bold tracking-[-0.03em] text-foreground">
            {showBoth ? "订阅与协作" : "HexPool"}
          </h1>
          {hubNav}
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {settingsAction}
        </div>
      </div>

      <HexPoolPage mode="workspace" />
    </div>
  )
}
