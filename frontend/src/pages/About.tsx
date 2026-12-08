import { Badge } from "@/components/ui/badge"
import { HexgateLogo } from "@/components/HexgateLogo"
import { CURRENT_VERSION, visibleVersionHistory } from "@/lib/version"

export default function AboutPage() {
  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-end justify-between gap-4 border-b border-border pb-4">
        <div className="flex items-center gap-3">
          <div className="flex h-9 w-9 items-center justify-center rounded-md border border-border bg-card text-foreground">
            <HexgateLogo className="h-5 w-5" />
          </div>
          <div>
            <h1 className="text-lg font-semibold tracking-tight text-foreground">关于 Hexgate</h1>
            <p className="mt-0.5 text-xs text-muted-foreground">115 网盘 → Emby 302 播放与媒体管理平台</p>
          </div>
        </div>
        <Badge variant="outline" className="px-2.5 py-1 font-mono text-xs">
          v{CURRENT_VERSION}
        </Badge>
      </div>

      <section className="overflow-hidden rounded-md border border-border bg-background">
        <div className="flex h-10 items-center justify-between border-b border-border bg-[var(--color-sidebar)] px-4">
          <span className="text-xs font-semibold text-foreground">版本演进记录</span>
          <span className="font-mono text-[11px] text-muted-foreground">{visibleVersionHistory.length} 个版本</span>
        </div>
        <div className="divide-y divide-border">
          {visibleVersionHistory.map((item, index) => (
            <div key={item.version} className="grid gap-2 px-4 py-3.5 sm:grid-cols-[140px_minmax(0,1fr)]">
              <div className="flex items-center gap-2 sm:flex-col sm:items-start sm:gap-1">
                <div className="flex items-center gap-2">
                  <span className="font-mono text-xs font-semibold text-foreground">v{item.version}</span>
                  {index === 0 && <Badge variant="primary">当前</Badge>}
                </div>
                <span className="font-mono text-[11px] text-muted-foreground">{item.date}</span>
              </div>
              <p className="text-xs leading-relaxed text-muted-foreground">{item.log}</p>
            </div>
          ))}
        </div>
      </section>
    </div>
  )
}
