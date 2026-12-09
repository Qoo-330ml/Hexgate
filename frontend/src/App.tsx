import { Suspense, lazy, useEffect } from "react"
import { BrowserRouter, Routes, Route, Navigate } from "react-router-dom"
import { getToken } from "@/lib/utils"
import Layout from "@/components/Layout"
import { ToastProvider } from "@/components/ui/toast"

const CHUNK_RELOAD_KEY = "hexgate:chunk-reload"

function isChunkLoadError(error: unknown) {
  const message = error instanceof Error ? error.message : String(error)
  return /chunk|dynamically imported module|module script/i.test(message)
}

function lazyWithReload<T extends React.ComponentType<unknown>>(loader: () => Promise<{ default: T }>) {
  return lazy(() =>
    loader()
      .then(mod => {
        sessionStorage.removeItem(CHUNK_RELOAD_KEY)
        return mod
      })
      .catch(error => {
        if (isChunkLoadError(error) && sessionStorage.getItem(CHUNK_RELOAD_KEY) !== "1") {
          sessionStorage.setItem(CHUNK_RELOAD_KEY, "1")
          window.location.reload()
          return new Promise<{ default: T }>(() => undefined)
        }
        throw error
      })
  )
}

const loadLoginPage = () => import("@/pages/Login")
const loadDashboardPage = () => import("@/pages/Dashboard")
const loadConfigPage = () => import("@/pages/Config")
const loadLogsPage = () => import("@/pages/Logs")
const loadUploadPage = () => import("@/pages/Upload")
const loadFileManagerPage = () => import("@/pages/FileManager")
const loadAboutPage = () => import("@/pages/About")
const loadAccountPage = () => import("@/pages/Account")
const loadStrmTaskPage = () => import("@/pages/StrmTask")
const loadOrganizerPage = () => import("@/pages/Organizer")
const loadSubscriptionsPage = () => import("@/pages/Subscriptions")
const loadHexPoolPage = () => import("@/pages/HexPool")
const loadUserListPage = () => import("@/pages/UserList")
const loadPlaybackMonitorPage = () => import("@/pages/PlaybackMonitor")

const LoginPage = lazyWithReload(loadLoginPage)
const DashboardPage = lazyWithReload(loadDashboardPage)
const ConfigPage = lazyWithReload(loadConfigPage)
const LogsPage = lazyWithReload(loadLogsPage)
const UploadPage = lazyWithReload(loadUploadPage)
const FileManagerPage = lazyWithReload(loadFileManagerPage)
const AboutPage = lazyWithReload(loadAboutPage)
const AccountPage = lazyWithReload(loadAccountPage)
const StrmTaskPage = lazyWithReload(loadStrmTaskPage)
const OrganizerPage = lazyWithReload(loadOrganizerPage)
const SubscriptionsPage = lazyWithReload(loadSubscriptionsPage)
const HexPoolPage = lazyWithReload(loadHexPoolPage)
const UserListPage = lazyWithReload(loadUserListPage)
const PlaybackMonitorPage = lazyWithReload(loadPlaybackMonitorPage)

const routePreloaders = [
  loadDashboardPage,
  loadAccountPage,
  loadFileManagerPage,
  loadUserListPage,
  loadLogsPage,
  loadConfigPage,
  loadStrmTaskPage,
  loadOrganizerPage,
  loadSubscriptionsPage,
  loadHexPoolPage,
  loadUploadPage,
  loadPlaybackMonitorPage,
  loadAboutPage,
]

function preloadRouteModules() {
  let index = 0
  let timer = 0
  const preloadNext = () => {
    if (!getToken()) {
      timer = window.setTimeout(preloadNext, 1500)
      return
    }
    const loader = routePreloaders[index++]
    if (!loader) return
    loader().catch(() => undefined).finally(() => {
      timer = window.setTimeout(preloadNext, 350)
    })
  }
  timer = window.setTimeout(preloadNext, 1500)
  return () => window.clearTimeout(timer)
}

function ProtectedRoute({ children }: { children: React.ReactNode }) {
  if (!getToken()) return <Navigate to="/login" replace />
  return <>{children}</>
}

function PageLoading() {
  return (
    <div className="animate-pulse space-y-4">
      <div className="h-7 w-44 rounded bg-muted" />
      <div className="h-4 w-72 rounded bg-muted" />
      <div className="h-[260px] rounded-md border border-border bg-card" />
    </div>
  )
}

export default function App() {
  useEffect(() => preloadRouteModules(), [])

  return (
    <ToastProvider>
      <BrowserRouter>
        <Suspense fallback={<PageLoading />}>
          <Routes>
            <Route path="/login" element={<LoginPage />} />
            <Route path="/" element={<ProtectedRoute><Layout /></ProtectedRoute>}>
              <Route index element={<DashboardPage />} />
              <Route path="account" element={<AccountPage />} />
              <Route path="playback/strm" element={<StrmTaskPage />} />
              <Route path="files/organizer" element={<OrganizerPage />} />
              <Route path="subscriptions" element={<SubscriptionsPage />} />
              <Route path="hexpool" element={<HexPoolPage />} />
              <Route path="users" element={<UserListPage />} />
              <Route path="monitor" element={<PlaybackMonitorPage />} />
              <Route path="config" element={<ConfigPage />} />
              <Route path="upload" element={<UploadPage />} />
              <Route path="files" element={<FileManagerPage />} />
              <Route path="logs" element={<LogsPage />} />
              <Route path="about" element={<AboutPage />} />
            </Route>
            <Route path="*" element={<Navigate to="/" replace />} />
          </Routes>
        </Suspense>
      </BrowserRouter>
    </ToastProvider>
  )
}
