export const uiStyles = {
  glassPanel:
    "rounded-md border border-border bg-card text-card-foreground",
  glassSubtle:
    "rounded-md border border-border bg-card",
  surfaceInset:
    "rounded-md border border-border bg-background",
  alert:
    "rounded-md border px-3.5 py-2.5 text-xs leading-relaxed",
  empty:
    "rounded-md border border-dashed border-border bg-card/40 px-6 py-10 text-center text-xs text-muted-foreground",
  tableWrap:
    "overflow-hidden rounded-md border border-border bg-background",
  tableHead:
    "border-b border-border bg-[var(--color-sidebar)] text-[11px] font-medium uppercase tracking-wider text-muted-foreground",
  tableRow:
    "border-b border-border transition-colors last:border-0 hover:bg-[var(--color-surface-hover)]",
  badge:
    "inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[11px] font-medium leading-4",
  filterShell:
    "flex min-w-0 items-center gap-1.5",
  segmentShell:
    "inline-flex items-center rounded-md border border-border bg-muted/60 p-0.5",
} as const
