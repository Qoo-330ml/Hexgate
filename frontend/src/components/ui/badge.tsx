import * as React from "react"
import { cva, type VariantProps } from "class-variance-authority"
import { cn } from "@/lib/utils"
import { uiStyles } from "@/lib/ui-style"

const badgeVariants = cva(uiStyles.badge, {
  variants: {
    variant: {
      default: "border border-border bg-muted text-muted-foreground",
      primary: "border border-border bg-primary text-primary-foreground",
      teal: "border border-border bg-muted text-foreground",
      blue: "bg-info/12 text-info",
      success: "bg-success/12 text-success",
      warning: "bg-warning/12 text-warning",
      destructive: "bg-destructive/12 text-destructive",
      outline: "border border-border bg-transparent text-muted-foreground",
    },
  },
  defaultVariants: { variant: "default" },
})

export interface BadgeProps
  extends React.HTMLAttributes<HTMLSpanElement>,
    VariantProps<typeof badgeVariants> {}

const Badge = React.forwardRef<HTMLSpanElement, BadgeProps>(
  ({ className, variant, ...props }, ref) => (
    <span ref={ref} data-ui-slot="badge" className={cn(badgeVariants({ variant }), className)} {...props} />
  )
)
Badge.displayName = "Badge"

// eslint-disable-next-line react-refresh/only-export-components -- consumers reuse the variant contract
export { Badge, badgeVariants }
