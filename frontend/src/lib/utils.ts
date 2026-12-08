import { clsx, type ClassValue } from "clsx"
import { twMerge } from "tailwind-merge"
import { normalizeUiTheme, type ThemeMode, type UiTheme } from "@/lib/config"

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs))
}

const TOKEN_KEY = "hexgate_token"
const THEME_KEY = "hexgate_theme"
const UI_THEME_KEY = "hexgate_ui_theme"

export function getToken(): string | null {
  return localStorage.getItem(TOKEN_KEY)
}

export function setToken(token: string) {
  localStorage.setItem(TOKEN_KEY, token)
}

export function clearToken() {
  localStorage.removeItem(TOKEN_KEY)
}

export function getTheme(): ThemeMode {
  const value = localStorage.getItem(THEME_KEY)
  return value === "light" || value === "dark" || value === "system" ? value : "dark"
}

export function getUiTheme(): UiTheme {
  return normalizeUiTheme(localStorage.getItem(UI_THEME_KEY))
}

export function applyTheme(theme: ThemeMode) {
  localStorage.setItem(THEME_KEY, theme)
  const prefersDark = window.matchMedia("(prefers-color-scheme: dark)").matches
  document.documentElement.classList.toggle("dark", theme === "dark" || (theme === "system" && prefersDark))
}

export function applyUiTheme(uiTheme: UiTheme) {
  void uiTheme
  localStorage.setItem(UI_THEME_KEY, "default")
  document.documentElement.dataset.uiTheme = "default"
  document.documentElement.dataset.theme = "default"
  document.documentElement.classList.remove("theme-animal-island", "theme-8bit", "theme-retro")
  document.documentElement.classList.add("theme-default")
}

export function initializeTheme() {
  applyTheme(getTheme())
  applyUiTheme(getUiTheme())
  window.matchMedia("(prefers-color-scheme: dark)").addEventListener("change", () => {
    if (getTheme() === "system") applyTheme("system")
  })
}

export async function copyText(text: string) {
  if (navigator.clipboard?.writeText) {
    await navigator.clipboard.writeText(text)
    return
  }

  const textarea = document.createElement("textarea")
  textarea.value = text
  textarea.setAttribute("readonly", "")
  textarea.style.position = "fixed"
  textarea.style.left = "-9999px"
  textarea.style.top = "0"
  document.body.appendChild(textarea)
  textarea.select()

  try {
    const copied = document.execCommand("copy")
    if (!copied) throw new Error("复制失败")
  } finally {
    document.body.removeChild(textarea)
  }
}

export async function apiFetch(path: string, options?: RequestInit) {
  const token = getToken()
  const headers: Record<string, string> = {
    ...(options?.headers as Record<string, string> || {}),
    ...(token ? { Authorization: `Bearer ${token}` } : {}),
  }
  if (options?.body && typeof options.body === "string") {
    headers["Content-Type"] = "application/json"
  }
  const res = await fetch(path, { ...options, headers })
  if (res.status === 401) {
    clearToken()
    window.location.href = "/login"
    throw new Error("未授权")
  }
  return res
}
