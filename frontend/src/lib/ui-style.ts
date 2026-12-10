export const uiStyles = {
  glassPanel:
    "rounded-2xl border border-border bg-card text-card-foreground shadow-[var(--hg-shadow-card)]",
  glassSubtle:
    "rounded-2xl border border-border bg-card shadow-[var(--hg-shadow-card)]",
  surfaceInset:
    "rounded-xl border border-border bg-secondary/50",
  alert:
    "rounded-xl border px-4 py-3 text-[13px] leading-relaxed",
  empty:
    "rounded-2xl border border-dashed border-border bg-card/60 px-6 py-12 text-center text-[13px] text-muted-foreground",
  tableWrap:
    "w-full max-w-full overflow-x-auto rounded-2xl border border-border bg-card shadow-[var(--hg-shadow-card)] [-webkit-overflow-scrolling:touch]",
  tableHead:
    "border-b border-border bg-secondary/40 text-[11.5px] font-semibold tracking-wide text-muted-foreground",
  tableRow:
    "border-b border-border transition-colors last:border-0 hover:bg-[var(--color-surface-hover)]",
  badge:
    "inline-flex shrink-0 whitespace-nowrap items-center gap-1 rounded-full px-2.5 py-0.5 text-[11.5px] font-medium leading-4",
  filterShell:
    "flex min-w-0 items-center gap-2",
  segmentShell:
    "inline-flex max-w-full items-center overflow-x-auto no-scrollbar rounded-xl bg-muted/90 p-1 gap-0.5",
} as const
