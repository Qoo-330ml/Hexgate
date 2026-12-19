import { Navigate, useNavigate, useSearchParams } from "react-router-dom"
import { SlidersHorizontal } from "lucide-react"
import { Button } from "@/components/ui/button"
import SubscriptionsPage from "@/pages/Subscriptions"

export default function DiscoverHub() {
  const [searchParams] = useSearchParams()
  const navigate = useNavigate()

  if (searchParams.get("tab") === "hexpool") {
    return <Navigate to="/settings/hexpool" replace />
  }

  const settingsAction = (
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
  )

  return <SubscriptionsPage settingsAction={settingsAction} />
}
