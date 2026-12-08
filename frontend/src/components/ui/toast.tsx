import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react"
import { createPortal } from "react-dom"
import { X } from "lucide-react"
import { ToastContext, type ToastInput, type ToastVariant } from "@/lib/toast"
import { cn } from "@/lib/utils"

type ToastItem = {
  id: number
  text: string
  variant: ToastVariant
}

export function ToastProvider({ children }: { children: ReactNode }) {
  const [items, setItems] = useState<ToastItem[]>([])
  const [mounted, setMounted] = useState(false)
  const nextID = useRef(1)

  useEffect(() => {
    setMounted(true)
  }, [])

  const remove = useCallback((id: number) => {
    setItems(current => current.filter(item => item.id !== id))
  }, [])

  const toast = useCallback((input: ToastInput) => {
    const text = typeof input === "string" ? input : input.text
    if (!text) return

    const id = nextID.current
    nextID.current += 1
    const variant = typeof input === "string" ? "info" : input.variant || "info"
    setItems(current => [...current.slice(-3), { id, text, variant }])
    window.setTimeout(() => remove(id), 3400)
  }, [remove])

  const value = useMemo(() => ({ toast }), [toast])

  return (
    <ToastContext.Provider value={value}>
      {children}
      {mounted && createPortal(
        <div className="pointer-events-none fixed bottom-4 right-4 z-[2147483647] flex flex-col items-end gap-1.5">
          {items.map(item => (
            <div
              key={item.id}
              className="pointer-events-auto flex max-w-[min(420px,calc(100vw-2rem))] items-center gap-2.5 rounded-md border border-[var(--hg-hairline-strong)] bg-popover px-3.5 py-2.5 text-xs text-popover-foreground shadow-xl"
              role="status"
            >
              <span
                className={cn(
                  "h-1.5 w-1.5 shrink-0 rounded-full",
                  item.variant === "success" && "bg-success",
                  item.variant === "error" && "bg-destructive",
                  item.variant === "info" && "bg-info"
                )}
              />
              <span className="min-w-0 flex-1 leading-relaxed">{item.text}</span>
              <button
                type="button"
                className="rounded p-0.5 text-muted-foreground hover:bg-[var(--color-surface-hover)] hover:text-foreground"
                onClick={() => remove(item.id)}
                aria-label="关闭提示"
              >
                <X className="h-3.5 w-3.5" />
              </button>
            </div>
          ))}
        </div>,
        document.body
      )}
    </ToastContext.Provider>
  )
}
