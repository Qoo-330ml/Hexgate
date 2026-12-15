import { useNavigate, useSearchParams } from "react-router-dom"
import { Settings } from "lucide-react"
import { Button } from "@/components/ui/button"
import { SegmentedControl } from "@/components/ui/segmented-control"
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
  const navigate = useNavigate()
  const tab = parseTab(searchParams.get("tab"))

  const setTab = (next: PipelineTab) => {
    setSearchParams({ tab: next }, { replace: true })
  }

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-end justify-between gap-3 sm:gap-4">
        <div className="min-w-0">
          <h1 className="text-[22px] sm:text-[26px] font-bold tracking-[-0.03em] text-foreground">媒体管线</h1>
          <p className="mt-0.5 sm:mt-1 text-[12.5px] sm:text-[13px] text-muted-foreground">
            集中执行与监控 STRM 生成、识别整理和本地上传任务
          </p>
        </div>
        <div className="flex w-full sm:w-auto flex-wrap items-center gap-2">
          <SegmentedControl<PipelineTab>
            value={tab}
            onChange={setTab}
            options={[
              { value: "strm", label: "STRM 生成" },
              { value: "organizer", label: "识别整理" },
              { value: "upload", label: "上传监控" },
            ]}
          />
          <Button variant="outline" size="sm" className="rounded-full" onClick={() => navigate("/settings/pipeline")}>
            <Settings className="h-3.5 w-3.5" />
            管线与刮削设置
          </Button>
        </div>
      </div>

      {tab === "strm" && <StrmTaskPage embedded />}
      {tab === "organizer" && <OrganizerPage embedded />}
      {tab === "upload" && <UploadPage embedded />}
    </div>
  )
}
