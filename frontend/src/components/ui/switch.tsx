import * as React from "react"
import { cn } from "@/lib/utils"

interface SwitchProps extends Omit<React.InputHTMLAttributes<HTMLInputElement>, "type"> {
  onCheckedChange?: (checked: boolean) => void
}

const Switch = React.forwardRef<HTMLInputElement, SwitchProps>(
  ({ className, checked, onCheckedChange, ...props }, ref) => {
    return (
      <label data-ui-slot="switch" className={cn("relative inline-flex cursor-pointer items-center", className)}>
        <input
          type="checkbox"
          className="peer sr-only"
          checked={checked}
          ref={ref}
          onChange={(e) => onCheckedChange?.(e.target.checked)}
          {...props}
        />
        <div
          data-ui-slot="switch-track"
          className="h-[18px] w-8 rounded-full border border-input bg-muted transition-colors peer-checked:border-primary peer-checked:bg-primary peer-disabled:opacity-45 after:absolute after:start-[3px] after:top-[3px] after:h-3 after:w-3 after:rounded-full after:bg-muted-foreground after:transition-transform peer-checked:after:translate-x-[14px] peer-checked:after:bg-primary-foreground"
        />
      </label>
    )
  }
)
Switch.displayName = "Switch"
export { Switch }
