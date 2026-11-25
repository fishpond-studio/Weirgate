import { Outlet } from "react-router-dom"
import { ShieldAlert } from "lucide-react"
import { useAuth } from "@/hooks/useAuth"

export function RequireAdmin() {
  const { isAdmin } = useAuth()

  if (!isAdmin) {
    return (
      <div className="flex flex-col items-center justify-center gap-3 py-24 text-muted-foreground">
        <ShieldAlert className="size-10" />
        <p className="text-sm">此页面仅管理员可见。</p>
      </div>
    )
  }

  return <Outlet />
}
