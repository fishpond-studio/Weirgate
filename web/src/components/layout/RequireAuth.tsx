import { Navigate, Outlet, useLocation } from "react-router-dom"
import { ApiError } from "@/lib/api/client"
import { useAuth } from "@/hooks/useAuth"
import { Skeleton } from "@/components/ui/Skeleton"

export function RequireAuth() {
  const { me, isLoading, error } = useAuth()
  const location = useLocation()

  if (isLoading) {
    return (
      <div className="flex min-h-screen items-center justify-center">
        <div className="w-64 space-y-3">
          <Skeleton className="h-6 w-full" />
          <Skeleton className="h-4 w-3/4" />
        </div>
      </div>
    )
  }

  if (error) {
    if (error instanceof ApiError && error.status === 401) {
      const back = encodeURIComponent(location.pathname + location.search)
      return <Navigate to={`/login?redirect=${back}`} replace />
    }
    return (
      <div className="flex min-h-screen items-center justify-center text-sm text-muted-foreground">
        无法连接服务器：{error.message}
      </div>
    )
  }

  if (!me) {
    const back = encodeURIComponent(location.pathname + location.search)
    return <Navigate to={`/login?redirect=${back}`} replace />
  }

  return <Outlet />
}
