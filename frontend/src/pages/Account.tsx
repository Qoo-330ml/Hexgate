import { useCallback, useEffect, useRef, useState } from "react"
import { Plus } from "lucide-react"
import { Button } from "@/components/ui/button"
import { TooltipProvider } from "@/components/ui/tooltip"
import { useToast } from "@/lib/toast"
import { apiFetch } from "@/lib/utils"
import {
  type ConfigData,
  type ConfigValue,
  type CookieEntry,
  type PluginInstance,
  getErrorMessage,
  isStoragePluginInstance,
  mergeDefaults,
  updateConfigByPath,
} from "@/lib/config"
import { SegmentedControl } from "@/components/ui/segmented-control"
import type { AccountInfoData } from "@/features/account/types"
import { useAutoSave } from "@/lib/autoSave"
import { AutoSaveStatus } from "@/components/AutoSaveStatus"
import {
  defaultConfigLocal,
  defaultCookieEntry,
  loadAccountInfoCache,
  sanitizeConfig,
  saveAccountInfoCache,
} from "@/features/account/accountUtils"
import type { CookieTarget, CookieType, EmbyUserAccount } from "./account/types"
import {
  formatScannedCookieName,
  getBoundEmbyUsers,
  getCookieInfoKey,
  getCookieLabel,
  normalizeCookieBindings,
  removeCookieIndexedState,
  resolveEmbyUserName,
} from "./account/cookieUtils"
import CookieEntryRow from "./account/CookieEntryRow"
import CookieSectionHeader from "./account/CookieSectionHeader"
import QrScanModal, { type QrScanModalHandle } from "./account/QrScanModal"
import CredentialsDialog, { type CredentialsDialogHandle } from "./account/CredentialsDialog"
import StoragePoolSection from "./account/StoragePoolSection"

export default function AccountPage({ embedded = false }: { embedded?: boolean } = {}) {
  const [config, setConfig] = useState<ConfigData>(defaultConfigLocal)
  const { toast } = useToast()
  const [loaded, setLoaded] = useState(false)
  const qrScanRef = useRef<QrScanModalHandle>(null)
  const [cookieAccountInfos, setCookieAccountInfos] = useState<Record<string, AccountInfoData>>(loadAccountInfoCache)
  const [loadingCookieInfo, setLoadingCookieInfo] = useState<Record<string, boolean>>({})
  const credentialsRef = useRef<CredentialsDialogHandle>(null)
  const [embyUsers, setEmbyUsers] = useState<EmbyUserAccount[]>([])
  const [activePoolTab, setActivePoolTab] = useState<"115" | "storages">("115")

  const showMsg = useCallback((type: "success" | "error", text: string) => {
    toast({ text, variant: type })
  }, [toast])

  const loadEmbyUsers = useCallback(() => {
    apiFetch("/api/users/emby").then(r => r.json()).then(data => {
      setEmbyUsers(data.data || [])
    }).catch(() => undefined)
  }, [])

  useEffect(() => {
    let active = true
    apiFetch("/api/config")
      .then(async r => {
        const data = await r.json().catch(() => ({}))
        if (!r.ok || !data?.data) throw new Error(data?.error || "加载存储池配置失败")
        return data
      })
      .then(data => {
        if (!active) return
        const merged = mergeDefaults(data.data)
        setConfig(merged)
        const cached = loadAccountInfoCache()
        const visible: Record<string, AccountInfoData> = {}
        ;(["main_cookies", "guest_cookies"] as CookieType[]).forEach(type => {
          merged.cookies[type].forEach((entry, index) => {
            const key = getCookieInfoKey(type, index)
            const info = cached[key]
            if (entry.cookie && info) {
              visible[key] = info
            }
          })
        })
        setCookieAccountInfos(visible)
        setLoaded(true)
      })
      .catch(err => {
        if (active) showMsg("error", getErrorMessage(err, "加载存储池配置失败"))
      })
    loadEmbyUsers()
    return () => { active = false }
  }, [loadEmbyUsers, showMsg])

  const persistConfig = async (nextConfig: ConfigData) => {
    const res = await apiFetch("/api/config", {
      method: "PUT",
      body: JSON.stringify({ data: sanitizeConfig(nextConfig) }),
    })
    const data = await res.json()
    if (!res.ok) throw new Error(data.error)
    if (data.reload_error) showMsg("error", `配置已保存，但热加载失败: ${data.reload_error}`)
  }

  const autoSaveStatus = useAutoSave(config, persistConfig, {
    enabled: loaded,
    onError: err => showMsg("error", getErrorMessage(err)),
  })

  const fetchCookieAccountInfo = useCallback(async (type: CookieType, index: number, force = false, overrideCookie?: string, overrideEntry?: CookieEntry): Promise<AccountInfoData | null> => {
    const entry = overrideEntry || config.cookies[type][index]
    const cookie = overrideCookie || entry?.cookie || ""
    const cacheKey = getCookieInfoKey(type, index)
    if (!entry || !entry.enabled || !cookie) return null
    if (!force && cookieAccountInfos[cacheKey]) return cookieAccountInfos[cacheKey]

    setLoadingCookieInfo(prev => ({ ...prev, [cacheKey]: true }))
    try {
      const res = await apiFetch("/api/115/cookie/account/info", {
        method: "POST",
        body: JSON.stringify({
          account_name: getCookieLabel(type, index, entry),
          cookie,
        }),
      })
      const data = await res.json()
      if (res.ok && !data.error) {
        setCookieAccountInfos(prev => {
          const next = { ...prev, [cacheKey]: data }
          saveAccountInfoCache(next)
          return next
        })
        return data
      } else {
        showMsg("error", `获取 ${getCookieLabel(type, index, entry)} 账号信息失败: ${data.error || "未知错误"}`)
      }
    } catch (err: unknown) {
      showMsg("error", `获取账号信息失败: ${getErrorMessage(err, "网络错误")}`)
    } finally {
      setLoadingCookieInfo(prev => ({ ...prev, [cacheKey]: false }))
    }
    return null
  }, [config.cookies, cookieAccountInfos, showMsg])

  const handleQrScan = useCallback((type: CookieType, index: number) => {
    qrScanRef.current?.open({ type, index })
  }, [])

  const openCredentials = useCallback((type: CookieType, index: number) => {
    credentialsRef.current?.open({ type, index })
    fetchCookieAccountInfo(type, index, false)
  }, [fetchCookieAccountInfo])

  const handleCookieReady = async (target: CookieTarget, cookie: string, appName: string, accountName?: string) => {
    const { type, index } = target
    const initialEntry = config.cookies[type][index]
    const provisionalEntry: CookieEntry = {
      ...(initialEntry || defaultCookieEntry),
      cookie,
      name: formatScannedCookieName(accountName, appName) || appName,
    }
    const cacheKey = getCookieInfoKey(type, index)
    setCookieAccountInfos(prev => {
      const next = { ...prev }
      delete next[cacheKey]
      saveAccountInfoCache(next)
      return next
    })
    const info = await fetchCookieAccountInfo(type, index, true, cookie, provisionalEntry)
    const scannedName = formatScannedCookieName(info?.user_name || accountName, appName) || provisionalEntry.name
    setConfig(prev => {
      if (index < 0 || index >= prev.cookies[type].length) return prev
      const next = structuredClone(prev)
      next.cookies[type][index].cookie = cookie
      next.cookies[type][index].name = scannedName
      return next
    })
    showMsg("success", "Cookie 扫码登录成功，已加入自动保存队列")
  }

  const updateConfig = useCallback((path: string[], value: ConfigValue) => {
    setConfig(prev => updateConfigByPath(prev, path, value))
  }, [])

  const addCookie = useCallback((type: CookieType) => {
    setConfig(prev => {
      const next = structuredClone(prev)
      next.cookies[type] = [...next.cookies[type], { ...defaultCookieEntry }]
      return next
    })
  }, [])

  const clearCookieInfo = useCallback((type: CookieType, index?: number) => {
    setCookieAccountInfos(prev => {
      const next = { ...prev }
      if (index === undefined) {
        Object.keys(next).forEach(key => {
          if (key.startsWith(`${type}:`)) delete next[key]
        })
      } else {
        delete next[getCookieInfoKey(type, index)]
      }
      saveAccountInfoCache(next)
      return next
    })
  }, [])

  const removeCookie = useCallback((type: CookieType, index: number) => {
    setConfig(prev => {
      const next = structuredClone(prev)
      next.cookies[type] = next.cookies[type].filter((_, i) => i !== index)
      return next
    })
    setCookieAccountInfos(prev => {
      const next = removeCookieIndexedState(prev, type, index)
      saveAccountInfoCache(next)
      return next
    })
    setLoadingCookieInfo(prev => removeCookieIndexedState(prev, type, index))
    credentialsRef.current?.onCookieRemoved(type, index)
  }, [])

  const updateCookie = useCallback(<K extends keyof CookieEntry,>(type: CookieType, index: number, field: K, value: CookieEntry[K]) => {
    setConfig(prev => {
      const next = structuredClone(prev)
      next.cookies[type][index][field] = value
      return next
    })
    if (field === "cookie") clearCookieInfo(type, index)
  }, [clearCookieInfo])

  const updateGuestCleanupLow = (index: number, value: number) => {
    const entry = config.cookies.guest_cookies[index]
    const high = entry?.guest_cleanup_high ?? 90
    updateCookie("guest_cookies", index, "guest_cleanup_low", Math.min(value, high - 5))
  }

  const updateGuestCleanupHigh = (index: number, value: number) => {
    const entry = config.cookies.guest_cookies[index]
    const low = entry?.guest_cleanup_low ?? 70
    updateCookie("guest_cookies", index, "guest_cleanup_high", Math.max(value, low + 5))
  }

  const addEmbyUserBinding = useCallback((cookieIndex: number, embyUserID: string) => {
    const user = embyUsers.find(item => item.emby_user_id === embyUserID)
    if (!user) return
    setConfig(prev => {
      const next = structuredClone(prev)
      next.cookies.guest_cookies.forEach((entry, index) => {
        entry.bound_emby_users = getBoundEmbyUsers(entry).filter(bound => bound.id !== embyUserID)
        normalizeCookieBindings(entry)
        if (index === cookieIndex) {
          entry.bound_emby_users = [
            ...getBoundEmbyUsers(entry),
            { id: user.emby_user_id, name: resolveEmbyUserName(embyUsers, user.emby_user_id, user.display_name, user.emby_user_name) },
          ]
          normalizeCookieBindings(entry)
        }
      })
      return next
    })
  }, [embyUsers])

  const removeEmbyUserBinding = useCallback((cookieIndex: number, embyUserID: string) => {
    setConfig(prev => {
      const next = structuredClone(prev)
      const entry = next.cookies.guest_cookies[cookieIndex]
      if (!entry) return next
      entry.bound_emby_users = getBoundEmbyUsers(entry).filter(user => user.id !== embyUserID)
      normalizeCookieBindings(entry)
      return next
    })
  }, [])

  const updatePluginInstances = useCallback((nextStorageInstances: PluginInstance[]) => {
    setConfig(prev => {
      const preservedOther = (prev.plugins?.instances ?? []).filter(inst => !isStoragePluginInstance(inst))
      const merged = [...preservedOther, ...nextStorageInstances]
      return {
        ...prev,
        plugins: {
          ...prev.plugins,
          instances: merged,
        },
      }
    })
  }, [])

  const renderCookieEntry = (type: CookieType, entry: CookieEntry, index: number) => {
    const cacheKey = getCookieInfoKey(type, index)
    return (
      <CookieEntryRow
        key={cacheKey}
        type={type}
        entry={entry}
        index={index}
        embyUsers={embyUsers}
        guestCookies={config.cookies.guest_cookies}
        info={cookieAccountInfos[cacheKey] || null}
        loading={loadingCookieInfo[cacheKey] || false}
        onUpdateCookie={updateCookie}
        onQrScan={handleQrScan}
        onOpenCredentials={openCredentials}
        onRemoveCookie={removeCookie}
        onAddBinding={addEmbyUserBinding}
        onRemoveBinding={removeEmbyUserBinding}
        onFetchInfo={fetchCookieAccountInfo}
      />
    )
  }

  if (!loaded) {
    return (
      <div className="animate-pulse space-y-4">
        <div className="h-7 w-44 rounded-lg bg-muted" />
        <div className="h-[360px] rounded-2xl border border-border bg-card" />
      </div>
    )
  }

  const mainCount = config.cookies.main_cookies.filter(c => c.enabled && c.cookie).length
  const guestCount = config.cookies.guest_cookies.filter(c => c.enabled && c.cookie).length
  const storagePluginInstances = (config.plugins?.instances ?? []).filter(isStoragePluginInstance)
  const pluginCount = storagePluginInstances.filter(inst => {
    if (!inst.enabled || !inst.name.trim()) return false
    if (inst.type === "webdav" || inst.type === "openlist") return Boolean(inst.base_url?.trim())
    return true
  }).length

  return (
    <TooltipProvider>
      <div className="space-y-5">
        {!embedded ? (
          <div className="flex flex-wrap items-end justify-between gap-4 border-b border-border pb-4">
            <div>
              <h1 className="text-xl font-semibold tracking-[-0.02em] text-foreground">存储池管理</h1>
              <p className="mt-1 text-[13px] text-muted-foreground">
                统一管理 115 主驱/号池（Cookie / Open OAuth）与通用云存储（WebDAV / OpenList）
              </p>
            </div>
            <div className="flex flex-wrap items-center gap-2 sm:gap-3">
              <AutoSaveStatus status={autoSaveStatus} />
              <span className="rounded-full bg-secondary px-3 py-1 font-mono text-[11.5px] text-muted-foreground tabular-nums">
                115 主号 {mainCount} · 小号 {guestCount} · 网盘插件 {pluginCount}
              </span>
            </div>
          </div>
        ) : (
          <div className="flex flex-wrap items-center justify-between gap-3">
            <span className="rounded-full bg-secondary px-3 py-1 font-mono text-[11.5px] text-muted-foreground tabular-nums">
              115 主号 {mainCount} · 小号 {guestCount} · 网盘插件 {pluginCount}
            </span>
            <AutoSaveStatus status={autoSaveStatus} />
          </div>
        )}

        <div className="flex flex-wrap items-center justify-between gap-3">
          <SegmentedControl
            value={activePoolTab}
            options={[
              { value: "115", label: `115 网盘号池 (${mainCount + guestCount})` },
              { value: "storages", label: `网盘插件中心 (${pluginCount})` },
            ]}
            onChange={v => setActivePoolTab(v as "115" | "storages")}
          />
        </div>

        {activePoolTab === "115" ? (
          <>
            <section className="space-y-3">
              <CookieSectionHeader
                type="main_cookies"
                title="管理员主账号"
                addLabel="添加"
                onAdd={addCookie}
              />
              {config.cookies.main_cookies[0] ? (
                renderCookieEntry("main_cookies", config.cookies.main_cookies[0], 0)
              ) : (
                <div className="space-y-2 rounded-2xl border border-dashed border-border bg-card/60 p-6 text-center">
                  <p className="text-xs text-muted-foreground">尚未配置管理员 115 Cookie</p>
                  <Button variant="outline" size="xs" onClick={() => addCookie("main_cookies")}>
                    <Plus className="h-3.5 w-3.5" />
                    添加 Cookie
                  </Button>
                </div>
              )}
            </section>

            <section className="space-y-3">
              <CookieSectionHeader
                type="guest_cookies"
                title="访客转存号池"
                addLabel="添加小号"
                onAdd={addCookie}
              />
              {config.cookies.guest_cookies.length === 0 ? (
                <div className="rounded-2xl border border-dashed border-border bg-card/60 px-4 py-6 text-center text-xs text-muted-foreground">
                  暂未配置访客小号
                </div>
              ) : (
                <div className="space-y-2">
                  {config.cookies.guest_cookies.map((entry, i) => renderCookieEntry("guest_cookies", entry, i))}
                </div>
              )}
            </section>
          </>
        ) : (
          <StoragePoolSection
            instances={storagePluginInstances}
            embyUsers={embyUsers}
            onChange={updatePluginInstances}
            onNotify={showMsg}
          />
        )}

        <QrScanModal ref={qrScanRef} onCookieReady={handleCookieReady} />
        <CredentialsDialog
          ref={credentialsRef}
          cookies={config.cookies}
          cookieAccountInfos={cookieAccountInfos}
          loadingCookieInfo={loadingCookieInfo}
          onFetchInfo={fetchCookieAccountInfo}
          onUpdateCookie={updateCookie}
          onUpdateConfig={updateConfig}
          onAddCookie={addCookie}
          onRemoveCookie={removeCookie}
          onScan={handleQrScan}
          onGuestCleanupLowChange={updateGuestCleanupLow}
          onGuestCleanupHighChange={updateGuestCleanupHigh}
        />
      </div>
    </TooltipProvider>
  )
}
