import { useEffect, useState } from "react"
import { NavLink, Outlet, useLocation } from "react-router-dom"
import { useQuery } from "@tanstack/react-query"
import {
  Activity,
  BarChart3,
  Boxes,
  ChevronDown,
  Flame,
  KeyRound,
  LayoutDashboard,
  LogOut,
  Menu,
  ScrollText,
  Settings,
  Trophy,
  Users,
  Waypoints,
  X,
} from "lucide-react"
import { fetchHealth } from "@/lib/api/health"
import { useAuth, useLogout } from "@/hooks/useAuth"
import { cn } from "@/lib/utils"
import { Badge } from "@/components/ui/Badge"
import { Button } from "@/components/ui/Button"
import { ThemeToggle } from "@/components/layout/ThemeToggle"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/DropdownMenu"

const navItems = [
  { to: "/", label: "仪表盘", icon: LayoutDashboard, end: true },
  { to: "/models", label: "可用模型", icon: Boxes },
  { to: "/ranking", label: "排行榜", icon: Trophy },
  { to: "/heatmap", label: "用量热力图", icon: Flame },
  { to: "/tokens", label: "令牌管理", icon: KeyRound },
  { to: "/usage", label: "用量明细", icon: Activity },
]

const adminNavItems = [
  { to: "/channels", label: "渠道管理", icon: Waypoints },
  { to: "/analytics", label: "数据看板", icon: BarChart3 },
  { to: "/users", label: "用户管理", icon: Users },
  { to: "/settings", label: "系统配置", icon: Settings },
  { to: "/audit", label: "审计日志", icon: ScrollText },
]

function NavItem({
  to,
  label,
  icon: Icon,
  end,
  onNavigate,
}: {
  to: string
  label: string
  icon: typeof LayoutDashboard
  end?: boolean
  onNavigate?: () => void
}) {
  return (
    <NavLink
      to={to}
      end={end}
      onClick={onNavigate}
      className={({ isActive }) =>
        cn(
          "flex items-center gap-2 rounded-md px-3 py-2 text-sm transition-colors",
          isActive
            ? "bg-sidebar-accent font-medium text-sidebar-accent-foreground"
            : "text-muted-foreground hover:bg-sidebar-accent/60 hover:text-foreground",
        )
      }
    >
      <Icon className="size-4" />
      {label}
    </NavLink>
  )
}

function HealthIndicator() {
  const { data } = useQuery({
    queryKey: ["health"],
    queryFn: fetchHealth,
    refetchInterval: 30_000,
    retry: false,
  })
  const ok = data?.status === "ok"
  return (
    <span className="flex items-center gap-1.5 text-xs text-muted-foreground">
      <span
        className={cn(
          "size-2 rounded-full",
          data === undefined ? "bg-muted-foreground/40" : ok ? "bg-emerald-500" : "bg-amber-500",
        )}
      />
      {data === undefined ? "状态未知" : ok ? "服务正常" : "服务降级"}
      {data?.version && (
        <span className="ml-1 font-mono text-[10px] text-muted-foreground/70">
          {data.version}
        </span>
      )}
    </span>
  )
}

export function AppLayout() {
  const { me, isAdmin } = useAuth()
  const doLogout = useLogout()
  const location = useLocation()
  const [navOpen, setNavOpen] = useState(false)
  const closeNav = () => setNavOpen(false)

  useEffect(() => {
    setNavOpen(false)
  }, [location.pathname])

  useEffect(() => {
    if (!navOpen) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") setNavOpen(false)
    }
    window.addEventListener("keydown", onKey)
    return () => window.removeEventListener("keydown", onKey)
  }, [navOpen])

  return (
    <div className="flex min-h-screen">
      {navOpen && (
        <div
          className="fixed inset-0 z-30 bg-black/50 lg:hidden"
          onClick={closeNav}
          aria-hidden="true"
        />
      )}
      <aside
        className={cn(
          "fixed inset-y-0 left-0 z-40 flex w-56 flex-col border-r bg-sidebar transition-transform duration-200 lg:translate-x-0",
          navOpen ? "translate-x-0" : "-translate-x-full",
        )}
      >
        <div className="flex h-14 items-center justify-between border-b px-4">
          <span className="text-base font-semibold tracking-tight">Weirgate</span>
          <Button
            variant="ghost"
            size="sm"
            className="lg:hidden"
            onClick={closeNav}
            aria-label="关闭导航"
          >
            <X />
          </Button>
        </div>
        <nav className="flex-1 space-y-1 overflow-y-auto p-3">
          {navItems.map((item) => (
            <NavItem key={item.to} {...item} onNavigate={closeNav} />
          ))}
          {isAdmin && (
            <>
              <p className="px-3 pt-4 pb-1 text-xs font-medium text-muted-foreground">管理员</p>
              {adminNavItems.map((item) => (
                <NavItem key={item.to} {...item} onNavigate={closeNav} />
              ))}
            </>
          )}
        </nav>
        <div className="border-t p-3">
          <HealthIndicator />
        </div>
      </aside>

      <div className="flex min-w-0 flex-1 flex-col lg:pl-56">
        <header className="sticky top-0 z-10 flex h-14 items-center gap-3 border-b bg-background px-4 sm:px-6">
          <Button
            variant="ghost"
            size="sm"
            className="lg:hidden"
            onClick={() => setNavOpen(true)}
            aria-label="打开导航"
          >
            <Menu />
          </Button>
          <div className="ml-auto flex items-center gap-3">
            <ThemeToggle />
            <Badge variant={isAdmin ? "default" : "secondary"}>
              {isAdmin ? "管理员" : "用户"}
            </Badge>
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button variant="ghost" size="sm" className="gap-1.5">
                  {me?.name ?? "…"}
                  <ChevronDown className="size-3.5" />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end" className="w-56">
                <DropdownMenuLabel className="font-normal">
                  <p className="text-sm font-medium">{me?.name}</p>
                  <p className="text-xs text-muted-foreground">{me?.email}</p>
                </DropdownMenuLabel>
                <DropdownMenuSeparator />
                <DropdownMenuItem onSelect={() => void doLogout()}>
                  <LogOut />
                  退出登录
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </div>
        </header>
        <main className="flex-1 p-4 sm:p-6">
          <Outlet />
        </main>
      </div>
    </div>
  )
}
