import * as React from "react"
import { Slot } from "@radix-ui/react-slot"
import { cva, type VariantProps } from "class-variance-authority"
import { cn } from "@/lib/utils"

const buttonVariants = cva(
  "inline-flex items-center justify-center gap-1.5 whitespace-nowrap rounded-xl text-[13px] font-medium transition-all duration-150 active:scale-[0.98] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring disabled:pointer-events-none disabled:opacity-45 cursor-pointer [&_svg]:shrink-0",
  {
    variants: {
      variant: {
        default: "bg-[var(--mdy-btn-primary)] text-[var(--mdy-btn-on-primary)] border border-transparent shadow-[0_4px_14px_color-mix(in_srgb,var(--mdy-btn-primary)_28%,transparent)] hover:bg-[var(--mdy-btn-primary-hover)]",
        destructive: "bg-destructive/14 text-destructive border border-transparent hover:bg-destructive/22",
        outline: "border border-border bg-card text-foreground shadow-xs hover:bg-[hsl(var(--bg-card-hover))] hover:border-[var(--hg-hairline-strong)]",
        secondary: "border border-transparent bg-secondary text-secondary-foreground hover:bg-[hsl(var(--bg-card-hover))]",
        ghost: "text-muted-foreground hover:bg-[var(--color-surface-hover)] hover:text-foreground",
        link: "text-primary underline-offset-4 hover:underline",
      },
      size: {
        default: "h-9 px-3.5",
        xs: "h-7.5 rounded-lg px-2.5 text-xs",
        sm: "h-8.5 rounded-xl px-3 text-[12.5px]",
        lg: "h-10 rounded-xl px-5 text-sm",
        icon: "h-9 w-9 rounded-xl",
        "icon-sm": "h-7.5 w-7.5 rounded-lg",
      },
    },
    defaultVariants: { variant: "default", size: "default" },
  }
)

export interface ButtonProps
  extends React.ButtonHTMLAttributes<HTMLButtonElement>,
    VariantProps<typeof buttonVariants> {
  asChild?: boolean
}

const Button = React.forwardRef<HTMLButtonElement, ButtonProps>(
  ({ className, variant, size, asChild = false, ...props }, ref) => {
    const Comp = asChild ? Slot : "button"
    return (
      <Comp data-ui-slot="button" className={cn(buttonVariants({ variant, size, className }))} ref={ref} {...props} />
    )
  }
)
Button.displayName = "Button"
export { Button }
