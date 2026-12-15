import type { ReactNode } from "react"
import { cn } from "@/lib/utils"
import { uiStyles } from "@/lib/ui-style"

interface SegmentedControlOption<T extends string> {
  value: T
  label: ReactNode
}

interface SegmentedControlProps<T extends string> {
  value: T
  options: SegmentedControlOption<T>[]
  onChange: (value: T) => void
  className?: string
}

export function SegmentedControl<T extends string>({ value, options, onChange, className }: SegmentedControlProps<T>) {
  return (
    <div data-ui-slot="segmented-control" className={cn(uiStyles.segmentShell, className)}>
      {options.map(option => {
        const active = option.value === value
        return (
          <button
            key={option.value}
            type="button"
            onClick={() => onChange(option.value)}
            className={cn(
              "inline-flex h-7.5 shrink-0 items-center justify-center whitespace-nowrap rounded-[9px] px-2.5 sm:px-3 text-[12.5px] font-medium transition-all duration-150 cursor-pointer",
              active
                ? "bg-[hsl(var(--bg-card-elevated))] text-foreground shadow-[0_2px_8px_rgba(0,0,0,0.12),inset_0_1px_0_rgba(255,255,255,0.08)]"
                : "text-muted-foreground hover:text-foreground"
            )}
          >
            {option.label}
          </button>
        )
      })}
    </div>
  )
}
