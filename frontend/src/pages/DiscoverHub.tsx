import { Navigate, useNavigate, useSearchParams } from "react-router-dom"
import { Link2, SlidersHorizontal } from "lucide-react"
import { Button } from "@/components/ui/button"
import SubscriptionsPage from "@/pages/Subscriptions"

export default function DiscoverHub() {
  const [searchParams] = useSearchParams()
  const navigate = useNavigate()

  if (searchParams.get("tab") === "hexpool") {
    return <Navigate to="/settings/hexpool" replace />
  }

  const settingsAction = (
    <>
      <Button
        variant="outline"
        size="sm"
        className="h-8 w-8 rounded-full p-0 text-xs sm:w-auto sm:px-3"
        onClick={() => window.dispatchEvent(new CustomEvent("hexgate:open-link-submit"))}
        title="链接提交（磁力 / ED2K / 种子 / 115 分享）"
        aria-label="链接提交（磁力 / ED2K / 种子 / 115 分享）"
      >
        <Link2 className="h-3.5 w-3.5" />
        <span className="hidden sm:inline">链接提交</span>
      </Button>
      <Button
        variant="outline"
        size="sm"
        className="h-8 w-8 rounded-full p-0 text-xs sm:w-auto sm:px-3"
        onClick={() => navigate("/settings/extensions")}
        title="源与下载器设置"
        aria-label="源与下载器设置"
      >
        <SlidersHorizontal className="h-3.5 w-3.5" />
        <span className="hidden sm:inline">源与下载器</span>
      </Button>
    </>
  )

  return <SubscriptionsPage settingsAction={settingsAction} />
}
