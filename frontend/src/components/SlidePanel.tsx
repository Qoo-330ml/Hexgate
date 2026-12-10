import { type ReactNode, useEffect, useRef } from "react"
import { createPortal } from "react-dom"
import { X } from "lucide-react"
import { Button } from "@/components/ui/button"

type SlidePanelProps = {
  open: boolean
  onClose: () => void
  title: string
  description?: string
  solid?: boolean
  header?: ReactNode
  width?: string
  children: ReactNode
}

export default function SlidePanel({ open, onClose, title, description, header, width, children }: SlidePanelProps) {
  const panelRef = useRef<HTMLDivElement>(null)

  useEffect(() => {
    if (open) {
      document.body.style.overflow = "hidden"
    } else {
      document.body.style.overflow = ""
    }
    return () => {
      document.body.style.overflow = ""
    }
  }, [open])

  useEffect(() => {
    if (!open) return
    const handleMouseDown = (e: MouseEvent) => {
      const target = e.target as HTMLElement | null
      if (target?.closest('[data-ui-slot="select-content"], [data-ui-slot="dialog"], [data-ui-slot="dialog-overlay"], [data-remote-folder-picker-dropdown]')) {
        return
      }
      if (panelRef.current && !panelRef.current.contains(e.target as Node)) {
        onClose()
      }
    }
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose()
    }
    document.addEventListener("mousedown", handleMouseDown)
    document.addEventListener("keydown", handleKeyDown)
    return () => {
      document.removeEventListener("mousedown", handleMouseDown)
      document.removeEventListener("keydown", handleKeyDown)
    }
  }, [open, onClose])

  return createPortal(
    <>
      <div
        className={`fixed inset-0 z-[998] bg-black/32 backdrop-blur-xs transition-opacity duration-200 ${
          open ? "opacity-100" : "pointer-events-none opacity-0"
        }`}
      />
      <div
        ref={panelRef}
        data-ui-slot="slide-panel"
        className={`fixed right-0 top-0 z-[999] flex h-dvh w-full max-w-full flex-col border-l border-[var(--hg-hairline-strong)] bg-background shadow-[var(--hg-shadow-elevated)] transition-transform duration-200 ease-out sm:max-w-[96vw] sm:rounded-l-2xl ${
          open ? "translate-x-0" : "translate-x-full"
        }`}
        style={{ width: width ? `min(100vw, ${width})` : "min(640px, 100vw)" }}
      >
        <div className="hg-glass flex min-h-14 shrink-0 items-center justify-between gap-2 border-b border-border px-4 py-2 sm:px-6">
          {header || (
            <div className="min-w-0">
              <h2 className="truncate text-[15px] font-semibold tracking-[-0.015em] text-foreground">{title}</h2>
              {description && <p className="mt-0.5 truncate text-xs text-muted-foreground">{description}</p>}
            </div>
          )}
          <Button variant="secondary" size="icon-sm" className="shrink-0 rounded-full" onClick={() => onClose()} aria-label="关闭侧栏">
            <X className="h-4 w-4" />
          </Button>
        </div>
        <div className="flex-1 overflow-y-auto p-4 pb-safe sm:p-6">
          {children}
        </div>
      </div>
    </>,
    document.body
  )
}
