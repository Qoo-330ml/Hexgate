import { useMemo } from "react"
import { Plus } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Switch } from "@/components/ui/switch"
import { formatSize, type ConfigData, type ConfigValue } from "@/lib/config"
import type { AccountInfoData } from "@/features/account/types"
import type { CookieType, EmbyUserAccount, SignInResult } from "./types"
import {
  getBoundEmbyUsers,
  getCookieInfoKey,
  resolveAccountInfoForIndices,
  type GuestAccountGroup,
  type PoolCapacitySummary,
} from "./cookieUtils"
import { formatSignInText } from "./format"
import MainAccountCard from "./MainAccountCard"
import GuestAccountCard from "./GuestAccountCard"

export type GuestFilter = "all" | "pool" | "personal" | "issue"

type Account115WorkspaceProps = {
  cookies: ConfigData["cookies"]
  cookieAccountInfos: Record<string, AccountInfoData>
  loadingCookieInfo: Record<string, boolean>
  embyUsers: EmbyUserAccount[]
  guestGroups: GuestAccountGroup[]
  guestFilter: GuestFilter
  guestIssueCount: number
  isGuestGroupIssue: (group: GuestAccountGroup) => boolean
  poolSummary: PoolCapacitySummary
  mainInfo: AccountInfoData | null
  mainLoading: boolean
  signingInAll: boolean
  signInResult: SignInResult | null
  onGuestFilterChange: (filter: GuestFilter) => void
  onUpdateConfig: (path: string[], value: ConfigValue) => void
  onRenameMainPrimary: (name: string) => void
  onRefreshMainInfo: () => void
  onMainAddAndScan: () => void
  onAddMainCookie: () => void
  onAddGuestCookie: () => void
  onOpenCredentials: (type: CookieType, index: number, expandedIndex?: number) => void
  onRenameGuestGroup: (indices: number[], name: string) => void
  onToggleGuestPool: (indices: number[], enabled: boolean) => void
  onRefreshGuestInfo: (index: number) => void
  onGuestQrScanReplace: (index: number) => void
  onGuestQrScanAppend: (group: GuestAccountGroup) => void
  onRemoveGuestGroup: (indices: number[]) => void
  onAddEmbyUserBinding: (indices: number[], embyUserID: string) => void
  onRemoveEmbyUserBinding: (indices: number[], embyUserID: string) => void
  onSignInAll: () => void
}

export function Account115Workspace({
  cookies,
  cookieAccountInfos,
  loadingCookieInfo,
  embyUsers,
  guestGroups,
  guestFilter,
  guestIssueCount,
  isGuestGroupIssue,
  poolSummary,
  mainInfo,
  mainLoading,
  signingInAll,
  signInResult,
  onGuestFilterChange,
  onUpdateConfig,
  onRenameMainPrimary,
  onRefreshMainInfo,
  onMainAddAndScan,
  onAddMainCookie,
  onAddGuestCookie,
  onOpenCredentials,
  onRenameGuestGroup,
  onToggleGuestPool,
  onRefreshGuestInfo,
  onGuestQrScanReplace,
  onGuestQrScanAppend,
  onRemoveGuestGroup,
  onAddEmbyUserBinding,
  onRemoveEmbyUserBinding,
  onSignInAll,
}: Account115WorkspaceProps) {
  const filteredGuestGroups = useMemo(() => {
    return guestGroups
      .map((group, idx) => ({ group, displayOrder: idx + 1 }))
      .filter(({ group }) => {
        if (guestFilter === "pool") return group.slots.some(s => Boolean(s.entry.load_balance_enabled))
        if (guestFilter === "personal") return getBoundEmbyUsers(group.slots[0].entry).length > 0
        if (guestFilter === "issue") return isGuestGroupIssue(group)
        return true
      })
  }, [guestGroups, guestFilter, isGuestGroupIssue])

  const barTone = poolSummary.percent >= 88
    ? "bg-destructive"
    : poolSummary.percent >= 72
      ? "bg-warning"
      : "bg-gradient-to-r from-primary to-teal-500"

  return (
    <div className="grid grid-cols-1 items-start gap-4 xl:grid-cols-[minmax(0,1fr)_292px]">
      {/* Left Main Pool Column */}
      <div className="min-w-0 space-y-5">
        {/* Main Account Unified Card */}
        <section className="space-y-2">
          <div className="flex flex-wrap items-center gap-2">
            <h3 className="text-[13.5px] font-bold text-foreground">管理员主账号</h3>
            <span className="text-[11.5px] text-muted-foreground">
              单主号支持绑定多终端 Cookie 轮询，提升 QPS 并发并自动容灾
            </span>
          </div>
          {cookies.main_cookies.length > 0 ? (
            <MainAccountCard
              mainCookies={cookies.main_cookies}
              info={mainInfo}
              loading={mainLoading}
              onRenamePrimary={onRenameMainPrimary}
              onRefreshInfo={onRefreshMainInfo}
              onAddAndScan={onMainAddAndScan}
              onOpenCredentials={slotIdx => onOpenCredentials("main_cookies", 0, slotIdx ?? 0)}
            />
          ) : (
            <div className="space-y-2 rounded-2xl border border-dashed border-border bg-card/60 p-6 text-center">
              <p className="text-xs text-muted-foreground">尚未配置管理员 115 Cookie</p>
              <Button variant="outline" size="xs" onClick={onAddMainCookie}>
                <Plus className="h-3.5 w-3.5" />
                添加主账号 Cookie
              </Button>
            </div>
          )}
        </section>

        {/* Guest Pool 2-Column Grid */}
        <section className="space-y-2.5">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex flex-wrap items-center gap-2">
              <h3 className="text-[13.5px] font-bold text-foreground">访客转存号池</h3>
              <div className="flex flex-wrap items-center gap-1">
                <button
                  type="button"
                  onClick={() => onGuestFilterChange("all")}
                  className={`h-6 rounded-full border px-2.5 text-[11.5px] font-medium transition-colors ${
                    guestFilter === "all"
                      ? "border-primary/30 bg-primary/10 font-semibold text-primary"
                      : "border-transparent text-muted-foreground hover:bg-muted/60 hover:text-foreground"
                  }`}
                >
                  全部 ({guestGroups.length})
                </button>
                <button
                  type="button"
                  onClick={() => onGuestFilterChange("pool")}
                  className={`h-6 rounded-full border px-2.5 text-[11.5px] font-medium transition-colors ${
                    guestFilter === "pool"
                      ? "border-primary/30 bg-primary/10 font-semibold text-primary"
                      : "border-transparent text-muted-foreground hover:bg-muted/60 hover:text-foreground"
                  }`}
                >
                  公共池 ({guestGroups.filter(g => g.slots.some(s => Boolean(s.entry.load_balance_enabled))).length})
                </button>
                <button
                  type="button"
                  onClick={() => onGuestFilterChange("personal")}
                  className={`h-6 rounded-full border px-2.5 text-[11.5px] font-medium transition-colors ${
                    guestFilter === "personal"
                      ? "border-primary/30 bg-primary/10 font-semibold text-primary"
                      : "border-transparent text-muted-foreground hover:bg-muted/60 hover:text-foreground"
                  }`}
                >
                  个人专属 ({guestGroups.filter(g => getBoundEmbyUsers(g.slots[0].entry).length > 0).length})
                </button>
                {guestIssueCount > 0 && (
                  <button
                    type="button"
                    onClick={() => onGuestFilterChange("issue")}
                    className={`h-6 rounded-full border px-2.5 text-[11.5px] font-medium transition-colors ${
                      guestFilter === "issue"
                        ? "border-primary/30 bg-primary/10 font-semibold text-primary"
                        : "border-transparent text-muted-foreground hover:bg-muted/60 hover:text-foreground"
                    }`}
                  >
                    待处理 ({guestIssueCount})
                  </button>
                )}
              </div>
            </div>
          </div>

          {guestGroups.length === 0 ? (
            <div className="space-y-2 rounded-2xl border border-dashed border-border bg-card/60 px-4 py-8 text-center">
              <p className="text-xs text-muted-foreground">暂未配置访客转存小号</p>
              <Button variant="outline" size="xs" onClick={onAddGuestCookie}>
                <Plus className="h-3.5 w-3.5" />
                添加首个访客小号
              </Button>
            </div>
          ) : filteredGuestGroups.length === 0 ? (
            <div className="rounded-2xl border border-border/80 bg-card px-4 py-8 text-center text-xs text-muted-foreground">
              当前筛选下没有访客账号
            </div>
          ) : (
            <div className="grid grid-cols-1 gap-2.5 md:grid-cols-2">
              {filteredGuestGroups.map(({ group, displayOrder }) => {
                const info = resolveAccountInfoForIndices("guest_cookies", group.indices, cookieAccountInfos, cookies.guest_cookies)
                const loading = group.indices.some(idx => Boolean(loadingCookieInfo[getCookieInfoKey("guest_cookies", idx)]))
                return (
                  <GuestAccountCard
                    key={group.key}
                    group={group}
                    displayOrder={displayOrder}
                    guestCookies={cookies.guest_cookies}
                    embyUsers={embyUsers}
                    info={info}
                    loading={loading}
                    onRenameGroup={onRenameGuestGroup}
                    onTogglePool={onToggleGuestPool}
                    onRefreshInfo={onRefreshGuestInfo}
                    onQrScanReplace={onGuestQrScanReplace}
                    onQrScanAppend={onGuestQrScanAppend}
                    onOpenCredentials={(primaryIdx, expandedIdx) => onOpenCredentials("guest_cookies", primaryIdx, expandedIdx)}
                    onRemoveGroup={onRemoveGuestGroup}
                    onAddBinding={onAddEmbyUserBinding}
                    onRemoveBinding={onRemoveEmbyUserBinding}
                  />
                )
              })}
            </div>
          )}
        </section>
      </div>

      {/* Right Sticky Rail: Pool Capacity Overview + Global 115 Policy */}
      <aside className="grid grid-cols-1 gap-3 md:grid-cols-2 xl:sticky xl:top-4 xl:grid-cols-1">
        <div className="rounded-2xl border border-border/80 bg-card p-3.5 shadow-xs">
          <div className="mb-2.5 flex items-center justify-between gap-2">
            <span className="text-[12.5px] font-bold text-foreground">号池容量总览</span>
            <span className={`inline-flex h-[18px] items-center rounded-full px-2 text-[10.5px] font-semibold ${
              poolSummary.warningCount > 0
                ? "bg-warning/12 text-warning"
                : "bg-success/12 text-success"
            }`}>
              {poolSummary.warningCount > 0 ? `${poolSummary.warningCount} 个偏满` : "空间充裕"}
            </span>
          </div>

          {poolSummary.totalBytes > 0 ? (
            <div className="space-y-1.5">
              <div className="flex items-baseline justify-between gap-2 text-[11.5px] tabular-nums">
                <span className="font-semibold text-foreground">余 {formatSize(poolSummary.freeBytes)}</span>
                <span className="text-[11px] text-muted-foreground">
                  {formatSize(poolSummary.usedBytes)} / {formatSize(poolSummary.totalBytes)}
                </span>
              </div>
              <div className="h-1.5 w-full overflow-hidden rounded-full bg-muted">
                <div className={`h-full rounded-full transition-all duration-300 ${barTone}`} style={{ width: `${poolSummary.percent}%` }} />
              </div>
            </div>
          ) : (
            <div className="rounded-lg bg-muted/40 px-2.5 py-2 text-[11px] text-muted-foreground">
              点击上方「刷新容量」后汇总各账号可用空间
            </div>
          )}

          <p className="mt-1.5 text-[10.5px] text-muted-foreground">
            按独立 115 账号去重统计（同号多 Cookie 不重复计容）
          </p>

          <div className="mt-2.5 grid grid-cols-2 gap-1.5 tabular-nums">
            <div className="rounded-xl bg-muted/50 px-2.5 py-2">
              <div className="text-[10.5px] text-muted-foreground">在线 Cookie 槽位</div>
              <div className="mt-0.5 text-[15px] font-bold text-foreground">
                {poolSummary.onlineSlotCount}
                <span className="text-[11px] font-medium text-muted-foreground"> / {poolSummary.totalSlotCount}</span>
              </div>
            </div>
            <div className="rounded-xl bg-muted/50 px-2.5 py-2">
              <div className="text-[10.5px] text-muted-foreground">公共转存池</div>
              <div className="mt-0.5 text-[15px] font-bold text-foreground">
                {poolSummary.publicPoolCount} <span className="text-[11px] font-medium text-muted-foreground">账号</span>
              </div>
            </div>
          </div>
        </div>

        {/* Global 115 Pool Policies (Surfaced from deep modal) */}
        <div className="rounded-2xl border border-border/80 bg-card p-3.5 shadow-xs">
          <div className="mb-2 flex items-center justify-between gap-2">
            <span className="text-[12.5px] font-bold text-foreground">全局号池策略</span>
            <span className="text-[11px] text-muted-foreground">即时保存</span>
          </div>

          <div className="divide-y divide-border/70">
            <label className="flex cursor-pointer items-center justify-between gap-3 py-2">
              <div>
                <div className="text-[12.5px] font-semibold text-foreground">同播复制</div>
                <div className="text-[11px] text-muted-foreground">多用户同看时自动分流转存</div>
              </div>
              <Switch
                checked={Boolean(cookies.coplay_copy_enabled)}
                onCheckedChange={v => onUpdateConfig(["cookies", "coplay_copy_enabled"], v)}
              />
            </label>
            <label className="flex cursor-pointer items-center justify-between gap-3 py-2">
              <div>
                <div className="text-[12.5px] font-semibold text-foreground">自动每日签到</div>
                <div className="text-[11px] text-muted-foreground">按 UID 自动去重，同号只签一次</div>
              </div>
              <Switch
                checked={Boolean(cookies.sign_in_enabled)}
                onCheckedChange={v => onUpdateConfig(["cookies", "sign_in_enabled"], v)}
              />
            </label>
          </div>

          <div className="mt-2.5 space-y-1.5 border-t border-border/70 pt-2.5 text-[11px]">
            <div className="flex items-center justify-between text-muted-foreground">
              <span className="font-semibold">最近签到动态</span>
              <button
                type="button"
                disabled={signingInAll}
                onClick={onSignInAll}
                className="font-medium text-primary hover:underline disabled:opacity-50"
              >
                {signingInAll ? "签到中..." : "立即签到"}
              </button>
            </div>
            {signInResult ? (
              <div className="space-y-1">
                <div className={`rounded-lg bg-muted/45 px-2.5 py-1.5 font-medium ${signInResult.success ? "text-success" : "text-warning"}`}>
                  {formatSignInText(signInResult.msg, signInResult.points)}
                </div>
                {signInResult.results && signInResult.results.length > 0 && signInResult.results.map(item => (
                  <div key={item.name} className="flex items-center justify-between gap-2 rounded-lg bg-muted/40 px-2.5 py-1">
                    <span className="truncate text-foreground">{item.name}</span>
                    <span className={`shrink-0 font-semibold ${item.success ? "text-success" : "text-warning"}`}>
                      {formatSignInText(item.msg || item.error || "签到失败", item.points)}
                    </span>
                  </div>
                ))}
              </div>
            ) : (
              <div className="rounded-lg bg-muted/35 px-2.5 py-1.5 text-muted-foreground">
                点击「立即签到」可对全部独立 115 账号执行一次签到
              </div>
            )}
          </div>
        </div>
      </aside>
    </div>
  )
}
