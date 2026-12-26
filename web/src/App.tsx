import { lazy, Suspense } from "react"
import { BrowserRouter, Navigate, Route, Routes } from "react-router-dom"
import { RouteErrorBoundary } from "@/components/ErrorBoundary"
import { AppLayout } from "@/components/layout/AppLayout"
import { RequireAdmin } from "@/components/layout/RequireAdmin"
import { RequireAuth } from "@/components/layout/RequireAuth"
import { Skeleton } from "@/components/ui/Skeleton"
import { LoginPage } from "@/pages/LoginPage"

const DashboardPage = lazy(() =>
  import("@/pages/DashboardPage").then((m) => ({ default: m.DashboardPage })),
)
const ChannelsPage = lazy(() =>
  import("@/pages/ChannelsPage").then((m) => ({ default: m.ChannelsPage })),
)
const ModelsPage = lazy(() =>
  import("@/pages/ModelsPage").then((m) => ({ default: m.ModelsPage })),
)
const RankingPage = lazy(() =>
  import("@/pages/RankingPage").then((m) => ({ default: m.RankingPage })),
)
const HeatmapPage = lazy(() =>
  import("@/pages/HeatmapPage").then((m) => ({ default: m.HeatmapPage })),
)
const AnalyticsPage = lazy(() =>
  import("@/pages/AnalyticsPage").then((m) => ({ default: m.AnalyticsPage })),
)
const TokensPage = lazy(() =>
  import("@/pages/TokensPage").then((m) => ({ default: m.TokensPage })),
)
const UsageLogsPage = lazy(() =>
  import("@/pages/UsageLogsPage").then((m) => ({ default: m.UsageLogsPage })),
)
const UsersPage = lazy(() =>
  import("@/pages/UsersPage").then((m) => ({ default: m.UsersPage })),
)
const SettingsPage = lazy(() =>
  import("@/pages/SettingsPage").then((m) => ({ default: m.SettingsPage })),
)
const AuditLogsPage = lazy(() =>
  import("@/pages/AuditLogsPage").then((m) => ({ default: m.AuditLogsPage })),
)

function PageFallback() {
  return (
    <div className="space-y-4 p-6">
      <Skeleton className="h-8 w-48" />
      <Skeleton className="h-64 w-full" />
    </div>
  )
}

export default function App() {
  return (
    <BrowserRouter>
      <Suspense fallback={<PageFallback />}>
        <Routes>
          {/* Route-level boundaries: a crash in one page keeps the shell and
              navigation usable; RouteErrorBoundary remounts on pathname change
              so navigating to a sibling route clears the previous error. */}
          <Route path="/login" element={<LoginPage />} />
          <Route element={<RequireAuth />}>
            <Route element={<AppLayout />}>
              <Route index element={<RouteErrorBoundary><DashboardPage /></RouteErrorBoundary>} />
              <Route path="/models" element={<RouteErrorBoundary><ModelsPage /></RouteErrorBoundary>} />
              <Route path="/ranking" element={<RouteErrorBoundary><RankingPage /></RouteErrorBoundary>} />
              <Route path="/heatmap" element={<RouteErrorBoundary><HeatmapPage /></RouteErrorBoundary>} />
              <Route path="/tokens" element={<RouteErrorBoundary><TokensPage /></RouteErrorBoundary>} />
              <Route path="/usage" element={<RouteErrorBoundary><UsageLogsPage /></RouteErrorBoundary>} />
              <Route element={<RequireAdmin />}>
                <Route path="/channels" element={<RouteErrorBoundary><ChannelsPage /></RouteErrorBoundary>} />
                <Route path="/analytics" element={<RouteErrorBoundary><AnalyticsPage /></RouteErrorBoundary>} />
                <Route path="/users" element={<RouteErrorBoundary><UsersPage /></RouteErrorBoundary>} />
                <Route path="/settings" element={<RouteErrorBoundary><SettingsPage /></RouteErrorBoundary>} />
                <Route path="/audit" element={<RouteErrorBoundary><AuditLogsPage /></RouteErrorBoundary>} />
              </Route>
            </Route>
          </Route>
          <Route path="*" element={<Navigate to="/" replace />} />
        </Routes>
      </Suspense>
    </BrowserRouter>
  )
}
