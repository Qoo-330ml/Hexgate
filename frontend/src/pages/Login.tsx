import { useState } from "react"
import { useNavigate } from "react-router-dom"
import { Moon, Sun } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { HexgateLogo } from "@/components/HexgateLogo"
import { getErrorMessage } from "@/lib/config"
import { setToken } from "@/lib/utils"
import { clearApiQueryCache } from "@/lib/query"
import { useTheme } from "@/lib/theme"
import { CURRENT_VERSION } from "@/lib/version"

export default function LoginPage() {
  const [username, setUsername] = useState("")
  const [password, setPassword] = useState("")
  const [error, setError] = useState("")
  const [loading, setLoading] = useState(false)
  const navigate = useNavigate()
  const { colorMode, setColorMode } = useTheme()
  const isDark =
    colorMode === "dark" ||
    (colorMode === "system" &&
      typeof window !== "undefined" &&
      window.matchMedia("(prefers-color-scheme: dark)").matches)

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    setError("")
    setLoading(true)
    try {
      const res = await fetch("/api/login", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ username, password }),
      })
      const data = await res.json()
      if (!res.ok) throw new Error(data.error || "登录失败")
      clearApiQueryCache()
      setToken(data.token)
      navigate("/", { replace: true })
    } catch (err: unknown) {
      setError(getErrorMessage(err, "登录失败"))
    } finally {
      setLoading(false)
    }
  }

  return (
    <div className="hg-apple-ambient relative flex min-h-screen items-center justify-center px-4 py-10">
      <button
        type="button"
        onClick={() => setColorMode(isDark ? "light" : "dark")}
        className="hg-glass fixed right-5 top-5 flex h-9 w-9 items-center justify-center rounded-full border border-border text-muted-foreground shadow-sm transition-colors hover:text-foreground cursor-pointer"
        title={isDark ? "切换为浅色模式" : "切换为深色模式"}
        aria-label={isDark ? "切换为浅色模式" : "切换为深色模式"}
      >
        {isDark ? <Sun className="h-4 w-4" /> : <Moon className="h-4 w-4" />}
      </button>

      <div className="hg-glass w-full max-w-[392px] overflow-hidden rounded-[24px] border border-[var(--hg-hairline-strong)] p-7 shadow-[var(--hg-shadow-elevated)]">
        <div className="text-center">
          <span className="mx-auto flex h-12 w-12 items-center justify-center rounded-2xl bg-gradient-to-br from-[#007aff] to-[#5856d6] text-white shadow-[0_6px_20px_rgba(0,122,255,0.34)]">
            <HexgateLogo className="h-6.5 w-6.5 text-white" />
          </span>
          <h1 className="mt-4 text-[22px] font-bold tracking-[-0.025em] text-foreground">
            登录 Hexgate
          </h1>
          <p className="mt-1 text-[13px] text-muted-foreground">
            多网盘直连与 Emby 媒体控制中心 · v{CURRENT_VERSION}
          </p>
        </div>

        <form onSubmit={handleSubmit} className="mt-6 space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="username" className="text-xs font-medium text-muted-foreground">
              管理员账号
            </Label>
            <Input
              id="username"
              autoComplete="username"
              value={username}
              onChange={(e) => setUsername(e.target.value)}
              placeholder="admin"
              className="h-10 rounded-xl"
              required
            />
          </div>

          <div className="space-y-1.5">
            <Label htmlFor="password" className="text-xs font-medium text-muted-foreground">
              密码
            </Label>
            <Input
              id="password"
              type="password"
              autoComplete="current-password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              placeholder="输入管理员密码"
              className="h-10 rounded-xl"
              required
            />
          </div>

          {error && (
            <div className="rounded-xl border border-destructive/25 bg-destructive/10 px-3.5 py-2.5 text-[12.5px] text-destructive">
              {error}
            </div>
          )}

          <Button type="submit" size="lg" className="mt-1 w-full rounded-xl" disabled={loading}>
            {loading ? "正在验证..." : "登录控制台"}
          </Button>
        </form>

        <div className="mt-5 text-center text-[11.5px] text-muted-foreground">
          仅限系统管理员访问
        </div>
      </div>
    </div>
  )
}
