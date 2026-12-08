import { useSyncExternalStore } from "react"
import { applyTheme, getTheme, getUiTheme, applyUiTheme } from "@/lib/utils"
import type { ThemeMode, UiTheme } from "@/lib/config"

export const uiThemeOptions: Array<{ value: UiTheme; label: string; description: string }> = [
  { value: "default", label: "Hexgate 线性风", description: "极低饱和黑白灰与 1px 锐利结构网格。" },
]

export const colorModeOptions: Array<{ value: ThemeMode; label: string; description: string }> = [
  { value: "dark", label: "深色", description: "深黑曜石控制台（默认）" },
  { value: "light", label: "浅色", description: "高对比建筑白底控制台" },
  { value: "system", label: "跟随系统", description: "自动同步操作系统外观" },
]

const themeListeners = new Set<() => void>()

export function notifyUiThemeChanged() {
  themeListeners.forEach(listener => listener())
}

export function setUiTheme(theme: UiTheme) {
  void theme
  applyUiTheme("default")
  notifyUiThemeChanged()
}

export function setColorMode(mode: ThemeMode) {
  applyTheme(mode)
  notifyUiThemeChanged()
}

export function useTheme() {
  const uiTheme = useSyncExternalStore(
    listener => {
      themeListeners.add(listener)
      return () => themeListeners.delete(listener)
    },
    getUiTheme,
    () => "default"
  )

  const colorMode = useSyncExternalStore(
    listener => {
      themeListeners.add(listener)
      return () => themeListeners.delete(listener)
    },
    getTheme,
    () => "dark"
  )

  return {
    uiTheme,
    colorMode,
    setUiTheme,
    setColorMode,
    options: uiThemeOptions,
    colorModeOptions,
  }
}
