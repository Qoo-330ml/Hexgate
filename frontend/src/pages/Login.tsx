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
  const isDark = colorMode === "dark" || (colorMode === "system" && typeof window !== "undefined" && window.matchMedia("(prefers-color-scheme: dark)").matches)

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
    <div className="hg-architect-grid relative flex min-h-screen items-center justify-center px-4 py-10">
      <button
        type="button"
        onClick={() => setColorMode(isDark ? "light" : "dark")}
        className="fixed right-4 top-4 flex h-8 w-8 items-center justify-center rounded-md border border-border bg-background text-muted-foreground transition-colors hover:border-[var(--hg-hairline-strong)] hover:text-foreground"
        title={isDark ? "切换为浅色模式" : "切换为深色模式"}
        aria-label={isDark ? "切换为浅色模式" : "切换为深色模式"}
      >
        {isDark ? <Sun className="h-3.5 w-3.5" /> : <Moon className="h-3.5 w-3.5" />}
      </button>

      <div className="w-full max-w-[380px] overflow-hidden rounded-lg border border-[var(--hg-hairline-strong)] bg-background">
        <div className="border-b border-border px-6 py-5">
          <div className="flex items-center justify-between">
            <div className="flex items-center gap-2.5 text-foreground">
              <HexgateLogo className="h-5 w-5" />
              <span className="text-[15px] font-semibold tracking-tight">Hexgate</span>
            </div>
            <span className="rounded border border-border px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
              v{CURRENT_VERSION}
            </span>
          </div>
          <p className="mt-2 text-xs text-muted-foreground">
            115 网盘 · Emby 302 播放与媒体管理控制台
          </p>
        </div>

        <form onSubmit={handleSubmit} className="space-y-4 px-6 py-5">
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
              className="h-9"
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
              className="h-9"
              required
            />
          </div>

          {error && (
            <div className="rounded-md border border-destructive/30 bg-destructive/10 px-3 py-2 text-xs text-destructive">
              {error}
            </div>
          )}

          <Button type="submit" className="h-9 w-full" disabled={loading}>
            {loading ? "正在验证..." : "登录控制台"}
          </Button>
        </form>

        <div className="border-t border-border bg-[var(--color-sidebar)] px-6 py-2.5 text-[11px] text-muted-foreground">
          仅限系统管理员登录访问
        </div>
      </div>
    </div>
  )
}
