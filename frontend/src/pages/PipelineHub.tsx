import { useState } from "react"
import { useSearchParams } from "react-router-dom"
import { SlidersHorizontal } from "lucide-react"
import { Button } from "@/components/ui/button"
import { SegmentedControl } from "@/components/ui/segmented-control"
import PipelineDefaultsDrawer from "@/components/PipelineDefaultsDrawer"
import StrmTaskPage from "@/pages/StrmTask"
import OrganizerPage from "@/pages/Organizer"
import UploadPage from "@/pages/Upload"

type PipelineTab = "strm" | "organizer" | "upload"

function parseTab(raw: string | null): PipelineTab {
  if (raw === "organizer" || raw === "upload") return raw
  return "strm"
}

export default function PipelineHub() {
  const [searchParams, setSearchParams] = useSearchParams()
  const [defaultsOpen, setDefaultsOpen] = useState(false)
  const tab = parseTab(searchParams.get("tab"))

  const setTab = (next: PipelineTab) => {
    setSearchParams({ tab: next }, { replace: true })
  }

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-3">
          <h1 className="text-[21px] sm:text-[24px] font-bold tracking-[-0.03em] text-foreground">媒体管线</h1>
          <SegmentedControl<PipelineTab>
            value={tab}
            onChange={setTab}
            options={[
              { value: "strm", label: "STRM 生成" },
              { value: "organizer", label: "识别整理" },
              { value: "upload", label: "上传监控" },
            ]}
          />
        </div>
        <Button variant="outline" size="sm" className="rounded-full" onClick={() => setDefaultsOpen(true)}>
          <SlidersHorizontal className="h-3.5 w-3.5" />
          全局规则
        </Button>
      </div>

      {tab === "strm" && <StrmTaskPage embedded />}
      {tab === "organizer" && <OrganizerPage embedded />}
      {tab === "upload" && <UploadPage embedded />}

      <PipelineDefaultsDrawer open={defaultsOpen} onClose={() => setDefaultsOpen(false)} />
    </div>
  )
}
