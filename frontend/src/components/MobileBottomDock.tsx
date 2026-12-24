import { NavLink, useLocation } from "react-router-dom"
import type { LucideIcon } from "lucide-react"
import { cn } from "@/lib/utils"

export type DockNavItem = {
  to: string
  label: string
  shortLabel: string
  icon: LucideIcon
  end?: boolean
  mobilePrimary?: boolean
  matchPrefixes?: string[]
}

type MobileBottomDockProps = {
  items: DockNavItem[]
}

function isRouteActive(pathname: string, item: DockNavItem) {
  if (item.end && pathname === item.to) return true
  if (!item.end && (pathname === item.to || pathname.startsWith(`${item.to}/`))) return true
  if (item.matchPrefixes?.some(prefix => pathname === prefix || pathname.startsWith(`${prefix}/`))) {
    return true
  }
  return false
}

export default function MobileBottomDock({ items }: MobileBottomDockProps) {
  const location = useLocation()
  const primaryItems = items.filter(item => item.mobilePrimary).slice(0, 3)

  return (
    <nav
      aria-label="移动端主导航"
      data-glass-dock="mobile"
      className="pointer-events-none fixed inset-x-4 bottom-[calc(12px+env(safe-area-inset-bottom,0px))] z-50 lg:hidden"
    >
      <div
        className={cn(
          "mdy-mobile-dock-pill pointer-events-auto mx-auto",
          primaryItems.length <= 2 ? "max-w-[228px]" : "max-w-[308px]"
        )}
      >
        {primaryItems.map(item => {
          const Icon = item.icon
          const active = isRouteActive(location.pathname, item)
          return (
            <NavLink
              key={item.to}
              to={item.to}
              end={item.end}
              data-active={active ? "true" : "false"}
              className="mdy-mobile-dock-item"
              aria-label={item.label}
              aria-current={active ? "page" : undefined}
            >
              <Icon className="h-[18px] w-[18px]" strokeWidth={active ? 2.2 : 1.9} />
              <span>{item.shortLabel}</span>
            </NavLink>
          )
        })}
      </div>
    </nav>
  )
}
