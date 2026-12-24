export const uiStyles = {
  glassPanel:
    "rounded-[14px] border border-border bg-card text-card-foreground transition-colors",
  glassSubtle:
    "rounded-[14px] border border-border bg-card transition-colors",
  surfaceInset:
    "rounded-xl border border-border bg-surface",
  alert:
    "rounded-xl border px-4 py-3 text-[13px] leading-relaxed",
  empty:
    "rounded-[14px] border border-dashed border-border bg-card/50 px-6 py-10 text-center text-[13px] text-muted-foreground",
  tableWrap:
    "w-full max-w-full overflow-x-auto rounded-[14px] border border-border bg-surface [-webkit-overflow-scrolling:touch]",
  tableHead:
    "border-b border-border bg-card/85 text-[11.5px] font-semibold tracking-[0.01em] text-muted-foreground",
  tableRow:
    "border-b border-border/80 transition-colors last:border-0 hover:bg-[var(--color-surface-hover)]",
  badge:
    "inline-flex shrink-0 whitespace-nowrap items-center gap-1.5 rounded-full px-2.5 py-0.5 text-[11.5px] font-medium leading-4",
  filterShell:
    "flex min-w-0 items-center gap-2",
  segmentShell:
    "inline-flex max-w-full items-center overflow-x-auto no-scrollbar rounded-[11px] bg-secondary/90 p-[3px] gap-0.5",
} as const
