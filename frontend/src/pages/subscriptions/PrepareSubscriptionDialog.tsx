import { useEffect, useState } from "react"
import { ChevronDown, Zap } from "lucide-react"
import { cn } from "@/lib/utils"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import {
  DEFAULT_DELIVERY_ORDER,
  DEFAULT_SMART_POLICY,
  parseWaitHoursInput,
} from "./constants"
import { DeliveryOrderEditor, SeasonChipsPicker } from "./SharedControls"
import type { PrepareSubscriptionResult, RuleSetView, SmartPolicy, StorageOption } from "./types"

type Props = {
  open: boolean
  onOpenChange: (open: boolean) => void
  preparing: boolean
  prepareData: PrepareSubscriptionResult | null
  rules: RuleSetView[]
  storages: StorageOption[]
  submitting: boolean
  onSubmit: (payload: {
    selection_mode: "smart" | "rule"
    rule_set_id?: number
    smart_policy?: SmartPolicy
    seasons?: number[]
    follow_future: boolean
    target_storage_id: string
    delivery_order: string[]
    upgrade_enabled: boolean
    searchImmediately: boolean
  }) => Promise<void>
}

export default function PrepareSubscriptionDialog({
  open,
  onOpenChange,
  preparing,
  prepareData,
  rules,
  storages,
  submitting,
  onSubmit,
}: Props) {
  const [mode, setMode] = useState<"smart" | "rule">("smart")
  const [ruleId, setRuleId] = useState<number>(0)
  const [smartPolicy, setSmartPolicy] = useState<SmartPolicy>(DEFAULT_SMART_POLICY)
  const [seasons, setSeasons] = useState<number[]>([])
  const [followFuture, setFollowFuture] = useState(true)
  const [upgradeEnabled, setUpgradeEnabled] = useState(true)
  const [storageId, setStorageId] = useState("")
  const [deliveryOrder, setDeliveryOrder] = useState<string[]>(DEFAULT_DELIVERY_ORDER)
  const [showOrderEditor, setShowOrderEditor] = useState(false)

  useEffect(() => {
    if (!prepareData) return
    setMode("smart")
    setRuleId(prepareData.matched_rule_set_id || (rules[0]?.id ?? 0))
    setSmartPolicy({
      ...DEFAULT_SMART_POLICY,
      ...(prepareData.smart_policy || {}),
    })
    setSeasons(prepareData.seasons.map(s => s.season_number))
    setFollowFuture(prepareData.kind === "tv")
    setUpgradeEnabled(prepareData.smart_policy?.allow_upgrade ?? true)
    setStorageId(prepareData.default_storage_id || storages[0]?.id || "")
    setDeliveryOrder(
      prepareData.default_delivery_order && prepareData.default_delivery_order.length > 0
        ? [...prepareData.default_delivery_order]
        : [...DEFAULT_DELIVERY_ORDER]
    )
    setShowOrderEditor(false)
  }, [prepareData, rules, storages])

  const waitHours = prepareData?.kind === "movie" ? smartPolicy.movie_wait_hours : smartPolicy.episode_wait_hours
  const waitPresets = prepareData?.kind === "movie" ? [0, 6, 12] : [0, 4, 8]

  const triggerSubmit = (searchImmediately: boolean) => {
    if (!prepareData) return
    void onSubmit({
      selection_mode: mode,
      rule_set_id: mode === "rule" && ruleId > 0 ? ruleId : undefined,
      smart_policy: mode === "smart" ? { ...smartPolicy, allow_upgrade: upgradeEnabled } : undefined,
      seasons: prepareData.kind === "tv" ? seasons : undefined,
      follow_future: prepareData.kind === "tv" ? followFuture : false,
      target_storage_id: storageId,
      delivery_order: deliveryOrder,
      upgrade_enabled: upgradeEnabled,
      searchImmediately,
    })
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{prepareData ? `新建订阅预检：${prepareData.title}` : "正在预检 TMDB 与 Emby 影子库..."}</DialogTitle>
          <DialogDescription>
            建单时即可微调清晰度、等待预算与追踪季数，并支持创建后立即搜源
          </DialogDescription>
        </DialogHeader>

        {preparing || !prepareData ? (
          <div className="py-8 text-center text-xs text-muted-foreground">正在拉取季集与 Emby 对账信息...</div>
        ) : (
          <div className="space-y-4 text-xs">
            <div className="rounded-xl border border-emerald-500/30 bg-emerald-500/10 p-3">
              <div className="font-medium text-foreground">
                {prepareData.emby_owned_total > 0
                  ? `Emby 影子库已检测到 ${prepareData.emby_owned_total} 集，建单后自动标为已入库不重复抓取`
                  : "智能模式自动推导"}
              </div>
              <p className="mt-1 text-muted-foreground">{prepareData.smart_explanation}</p>
            </div>

            <div className="grid gap-3 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label className="text-xs">选片模式</Label>
                <select
                  className="h-9 w-full rounded-xl border border-input bg-background px-2.5 text-xs"
                  value={mode}
                  onChange={e => setMode(e.target.value as "smart" | "rule")}
                >
                  <option value="smart">智能选择（防生肉 + 同季跟组 + 等待预算）</option>
                  <option value="rule">适用范围规则组</option>
                </select>
              </div>
              {mode === "rule" ? (
                <div className="space-y-1.5">
                  <Label className="text-xs">规则组</Label>
                  <select
                    className="h-9 w-full rounded-xl border border-input bg-background px-2.5 text-xs"
                    value={ruleId}
                    onChange={e => setRuleId(Number(e.target.value))}
                  >
                    {rules.map(r => (
                      <option key={r.id} value={r.id}>
                        {r.name} {r.id === prepareData.matched_rule_set_id ? "（作用域命中）" : ""}
                      </option>
                    ))}
                  </select>
                </div>
              ) : (
                <div className="space-y-1.5">
                  <Label className="text-xs">目标云盘实例</Label>
                  <select
                    className="h-9 w-full rounded-xl border border-input bg-background px-2.5 text-xs"
                    value={storageId}
                    onChange={e => setStorageId(e.target.value)}
                  >
                    <option value="">默认云盘</option>
                    {storages.map(st => (
                      <option key={st.id} value={st.id}>
                        {st.name} ({st.type})
                      </option>
                    ))}
                  </select>
                </div>
              )}
            </div>

            {mode === "rule" && (
              <div className="space-y-1.5">
                <Label className="text-xs">目标云盘实例</Label>
                <select
                  className="h-9 w-full rounded-xl border border-input bg-background px-2.5 text-xs"
                  value={storageId}
                  onChange={e => setStorageId(e.target.value)}
                >
                  <option value="">默认云盘</option>
                  {storages.map(st => (
                    <option key={st.id} value={st.id}>
                      {st.name} ({st.type})
                    </option>
                  ))}
                </select>
              </div>
            )}

            {mode === "smart" && (
              <div className="space-y-3 rounded-xl border border-border/80 bg-muted/25 p-3">
                <div className="flex items-center justify-between">
                  <span className="font-semibold text-foreground">智能策略（创建即生效）</span>
                  <span className="text-[11px] text-muted-foreground">已继承智能记忆默认值</span>
                </div>
                <div className="grid gap-3 sm:grid-cols-2">
                  <div className="space-y-1.5">
                    <Label className="text-xs">目标分辨率</Label>
                    <div className="flex flex-wrap gap-1.5">
                      {[
                        { value: "2160p", label: "2160p (4K)" },
                        { value: "1080p", label: "1080p" },
                      ].map(opt => (
                        <button
                          key={opt.value}
                          type="button"
                          onClick={() => setSmartPolicy(prev => ({ ...prev, target_resolution: opt.value }))}
                          className={cn(
                            "rounded-full border px-2.5 py-1 text-[11px] font-medium transition-colors cursor-pointer",
                            smartPolicy.target_resolution === opt.value
                              ? "border-primary bg-primary/12 text-primary"
                              : "border-border bg-background text-muted-foreground hover:border-primary/40"
                          )}
                        >
                          {opt.label}
                        </button>
                      ))}
                    </div>
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">目标片源</Label>
                    <select
                      className="h-8.5 w-full rounded-xl border border-input bg-background px-2.5 text-xs"
                      value={smartPolicy.target_source}
                      onChange={e => setSmartPolicy(prev => ({ ...prev, target_source: e.target.value }))}
                    >
                      <option value="web-dl">WEB-DL</option>
                      <option value="blu-ray">Blu-Ray</option>
                      <option value="remux">REMUX</option>
                    </select>
                  </div>
                </div>
                <div className="grid gap-3 sm:grid-cols-2">
                  <div className="space-y-1.5">
                    <Label className="text-xs">
                      {prepareData.kind === "movie" ? "电影等待预算（小时）" : "新集等待预算（小时）"}
                    </Label>
                    <div className="flex flex-wrap items-center gap-1.5">
                      {waitPresets.map(h => (
                        <button
                          key={h}
                          type="button"
                          onClick={() =>
                            setSmartPolicy(prev =>
                              prepareData.kind === "movie"
                                ? { ...prev, movie_wait_hours: h }
                                : { ...prev, episode_wait_hours: h }
                            )
                          }
                          className={cn(
                            "rounded-full border px-2.5 py-1 text-[11px] font-medium transition-colors cursor-pointer",
                            waitHours === h
                              ? "border-primary bg-primary/12 text-primary"
                              : "border-border bg-background text-muted-foreground hover:border-primary/40"
                          )}
                        >
                          {h === 0 ? "0h 立即抓" : `${h}h`}
                        </button>
                      ))}
                      <Input
                        type="number"
                        min={0}
                        className="h-7 w-16 text-xs"
                        value={waitHours}
                        onChange={e => {
                          const v = parseWaitHoursInput(e.target.value)
                          setSmartPolicy(prev =>
                            prepareData.kind === "movie"
                              ? { ...prev, movie_wait_hours: v }
                              : { ...prev, episode_wait_hours: v }
                          )
                        }}
                      />
                    </div>
                  </div>
                  <div className="flex items-end pb-1">
                    <label className="flex items-center gap-2">
                      <Switch
                        checked={smartPolicy.exclude_dv_p5}
                        onCheckedChange={v => setSmartPolicy(prev => ({ ...prev, exclude_dv_p5: v }))}
                      />
                      <span>排除无 HDR10 回退层的 DV P5</span>
                    </label>
                  </div>
                </div>
              </div>
            )}

            {prepareData.kind === "tv" && prepareData.seasons.length > 0 && (
              <SeasonChipsPicker
                seasons={prepareData.seasons}
                selected={seasons}
                onChange={setSeasons}
                label="追踪季数（统一期望集合）"
              />
            )}

            <div className="flex flex-wrap items-center gap-6 pt-1">
              {prepareData.kind === "tv" && (
                <label className="flex items-center gap-2">
                  <Switch checked={followFuture} onCheckedChange={setFollowFuture} />
                  <span>持续追新季 / 未来播出集</span>
                </label>
              )}
              <label className="flex items-center gap-2">
                <Switch checked={upgradeEnabled} onCheckedChange={setUpgradeEnabled} />
                <span>允许无痛洗版（旧文件进延迟回收站）</span>
              </label>
            </div>

            <div className="rounded-xl border border-border/70 bg-background/70 p-2.5">
              <button
                type="button"
                onClick={() => setShowOrderEditor(v => !v)}
                className="flex w-full items-center justify-between text-xs font-medium text-foreground cursor-pointer"
              >
                <span>五级 Cloud-First 获取顺序（可展开调整）</span>
                <ChevronDown className={cn("h-3.5 w-3.5 text-muted-foreground transition-transform", showOrderEditor && "rotate-180")} />
              </button>
              {showOrderEditor && (
                <div className="mt-2.5">
                  <DeliveryOrderEditor order={deliveryOrder} onChange={setDeliveryOrder} label="" />
                </div>
              )}
            </div>
          </div>
        )}

        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)}>取消</Button>
          <Button
            variant="secondary"
            onClick={() => triggerSubmit(false)}
            disabled={preparing || !prepareData || submitting}
          >
            {submitting ? "创建中..." : "仅创建订阅"}
          </Button>
          <Button
            onClick={() => triggerSubmit(true)}
            disabled={preparing || !prepareData || submitting}
          >
            <Zap className="h-3.5 w-3.5" />
            {submitting ? "处理中..." : "创建并立即搜源"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
