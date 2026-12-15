import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react"
import { NavLink, useLocation } from "react-router-dom"
import { Search, type LucideIcon } from "lucide-react"

export type DockNavItem = {
  to: string
  label: string
  shortLabel: string
  icon: LucideIcon
  end?: boolean
  mobilePrimary?: boolean
}

type DesktopBottomDockProps = {
  items: DockNavItem[]
  onOpenSearch: () => void
}

function isRouteActive(pathname: string, item: DockNavItem) {
  if (item.end) return pathname === item.to
  return pathname === item.to || pathname.startsWith(`${item.to}/`)
}

export default function DesktopBottomDock({ items, onOpenSearch }: DesktopBottomDockProps) {
  const location = useLocation()
  const pillRef = useRef<HTMLDivElement>(null)
  const itemRefs = useRef<Array<HTMLAnchorElement | null>>([])
  const [lens, setLens] = useState<{ left: number; width: number; visible: boolean }>({
    left: 6,
    width: 46,
    visible: false,
  })

  const activeIndex = items.findIndex(item => isRouteActive(location.pathname, item))

  const updateLens = useCallback(() => {
    const pill = pillRef.current
    const el = activeIndex >= 0 ? itemRefs.current[activeIndex] : null
    if (!pill || !el) {
      setLens(prev => (prev.visible ? { ...prev, visible: false } : prev))
      return
    }
    const left = el.offsetLeft
    const width = el.offsetWidth
    setLens({ left, width, visible: true })
  }, [activeIndex])

  useLayoutEffect(() => {
    updateLens()
  }, [updateLens])

  useEffect(() => {
    const pill = pillRef.current
    if (!pill || typeof ResizeObserver === "undefined") return
    const observer = new ResizeObserver(() => updateLens())
    observer.observe(pill)
    return () => observer.disconnect()
  }, [updateLens])

  return (
    <nav
      aria-label="主导航底栏"
      data-glass-dock="desktop"
      className="mdy-dock-host hidden md:flex"
    >
      <div ref={pillRef} className="mdy-dock-pill">
        <div
          aria-hidden="true"
          className="mdy-dock-lens"
          style={{
            transform: `translate3d(${lens.left}px, 0, 0)`,
            width: `${lens.width}px`,
            opacity: lens.visible ? 1 : 0,
          }}
        />
        {items.map((item, index) => {
          const Icon = item.icon
          const active = index === activeIndex
          return (
            <NavLink
              key={item.to}
              ref={el => {
                itemRefs.current[index] = el
              }}
              to={item.to}
              end={item.end}
              data-active={active ? "true" : "false"}
              className="mdy-dock-item"
              aria-label={item.label}
              aria-current={active ? "page" : undefined}
            >
              <Icon className="h-[19px] w-[19px]" strokeWidth={active ? 2.2 : 1.9} />
              <span className="mdy-dock-tooltip">{item.label}</span>
            </NavLink>
          )
        })}
      </div>

      <button
        type="button"
        onClick={onOpenSearch}
        className="mdy-dock-orb"
        aria-label="全局命令搜索 (⌘K)"
      >
        <Search className="h-[19px] w-[19px]" strokeWidth={2} />
        <span className="mdy-dock-tooltip">快速搜索 ⌘K</span>
      </button>
    </nav>
  )
}
