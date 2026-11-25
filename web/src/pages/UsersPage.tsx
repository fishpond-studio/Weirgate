import { useState } from "react"
import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { PageHeader } from "@/components/layout/PageHeader"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/AlertDialog"
import { Badge } from "@/components/ui/Badge"
import { Button } from "@/components/ui/Button"
import { Card, CardContent } from "@/components/ui/Card"
import { Label } from "@/components/ui/Label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/Select"
import { Skeleton } from "@/components/ui/Skeleton"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/Table"
import { useAuth } from "@/hooks/useAuth"
import { ApiError } from "@/lib/api/client"
import { listUsers, setUserRole, setUserStatus } from "@/lib/api/users"
import type { User } from "@/lib/api/types"
import { errorMessage, formatDateTime } from "@/lib/utils"

const PAGE_SIZE = 20
const ALL = "all"

type PendingAction =
  | { kind: "role"; user: User; role: "admin" | "user" }
  | { kind: "status"; user: User; status: 1 | 2 }

function mutationError(err: unknown): string {
  if (err instanceof ApiError && err.code === "last_admin") {
    return "不能移除最后一个活跃管理员"
  }
  return errorMessage(err)
}

export function UsersPage() {
  const { me } = useAuth()
  const queryClient = useQueryClient()
  const [role, setRole] = useState(ALL)
  const [status, setStatus] = useState(ALL)
  const [page, setPage] = useState(1)
  const [pending, setPending] = useState<PendingAction | null>(null)

  const params = {
    role: role === ALL ? undefined : (role as "admin" | "user"),
    status: status === ALL ? undefined : Number(status),
    page,
    page_size: PAGE_SIZE,
  }
  const users = useQuery({
    queryKey: ["users", params],
    queryFn: () => listUsers(params),
    placeholderData: keepPreviousData,
  })

  const mutate = useMutation({
    mutationFn: (action: PendingAction) =>
      action.kind === "role"
        ? setUserRole(action.user.id, action.role)
        : setUserStatus(action.user.id, action.status),
    onSuccess: (_data, action) => {
      void queryClient.invalidateQueries({ queryKey: ["users"] })
      toast.success(
        action.kind === "role"
          ? `已将「${action.user.name}」设为${action.role === "admin" ? "管理员" : "普通用户"}`
          : `已${action.status === 1 ? "启用" : "停用"}「${action.user.name}」`,
      )
      setPending(null)
    },
    onError: (err) => toast.error(mutationError(err)),
  })

  const total = users.data?.total ?? 0
  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE))

  const confirmText = (a: PendingAction): string => {
    if (a.kind === "role") {
      return a.role === "admin"
        ? `确定将「${a.user.name}」提升为管理员？管理员可管理所有渠道、用户与系统配置。`
        : `确定将「${a.user.name}」降为普通用户？其将只能查看自己的数据。`
    }
    return a.status === 2
      ? `确定停用「${a.user.name}」？停用后该用户无法登录，其令牌也将失效。`
      : `确定启用「${a.user.name}」？`
  }

  return (
    <div>
      <PageHeader title="用户管理" description="角色与账号状态（管理员）" />

      <Card>
        <CardContent className="space-y-4">
          <div className="flex flex-wrap items-end gap-3">
            <div className="space-y-1">
              <Label className="text-xs">角色</Label>
              <Select
                value={role}
                onValueChange={(v) => {
                  setRole(v)
                  setPage(1)
                }}
              >
                <SelectTrigger className="w-32">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value={ALL}>全部</SelectItem>
                  <SelectItem value="admin">管理员</SelectItem>
                  <SelectItem value="user">普通用户</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1">
              <Label className="text-xs">状态</Label>
              <Select
                value={status}
                onValueChange={(v) => {
                  setStatus(v)
                  setPage(1)
                }}
              >
                <SelectTrigger className="w-28">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value={ALL}>全部</SelectItem>
                  <SelectItem value="1">启用</SelectItem>
                  <SelectItem value="2">停用</SelectItem>
                </SelectContent>
              </Select>
            </div>
          </div>

          {users.isLoading ? (
            <div className="space-y-2">
              {Array.from({ length: 5 }, (_, i) => (
                <Skeleton key={i} className="h-10 w-full" />
              ))}
            </div>
          ) : users.isError ? (
            <p className="py-6 text-center text-sm text-destructive">
              {errorMessage(users.error)}
            </p>
          ) : users.data?.items.length === 0 ? (
            <p className="py-10 text-center text-sm text-muted-foreground">暂无用户</p>
          ) : (
            <>
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>ID</TableHead>
                    <TableHead>名称</TableHead>
                    <TableHead>邮箱</TableHead>
                    <TableHead>角色</TableHead>
                    <TableHead>状态</TableHead>
                    <TableHead>最近登录</TableHead>
                    <TableHead className="w-44">操作</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {users.data?.items.map((u) => {
                    const isSelf = u.id === me?.id
                    return (
                      <TableRow key={u.id}>
                        <TableCell className="text-muted-foreground">{u.id}</TableCell>
                        <TableCell className="font-medium">
                          {u.name}
                          {isSelf && (
                            <span className="ml-2 text-xs text-muted-foreground">（当前账号）</span>
                          )}
                        </TableCell>
                        <TableCell className="text-xs text-muted-foreground">{u.email}</TableCell>
                        <TableCell>
                          <Badge variant={u.role === "admin" ? "default" : "outline"}>
                            {u.role === "admin" ? "管理员" : "普通用户"}
                          </Badge>
                        </TableCell>
                        <TableCell>
                          <Badge variant={u.status === 1 ? "secondary" : "outline"}>
                            {u.status === 1 ? "启用" : "停用"}
                          </Badge>
                        </TableCell>
                        <TableCell className="text-xs text-muted-foreground">
                          {formatDateTime(u.last_login_at)}
                        </TableCell>
                        <TableCell>
                          {!isSelf && (
                            <div className="flex gap-1">
                              <Button
                                variant="outline"
                                size="sm"
                                disabled={mutate.isPending}
                                onClick={() =>
                                  setPending({
                                    kind: "role",
                                    user: u,
                                    role: u.role === "admin" ? "user" : "admin",
                                  })
                                }
                              >
                                {u.role === "admin" ? "降为用户" : "设为管理员"}
                              </Button>
                              <Button
                                variant="outline"
                                size="sm"
                                disabled={mutate.isPending}
                                onClick={() =>
                                  setPending({
                                    kind: "status",
                                    user: u,
                                    status: u.status === 1 ? 2 : 1,
                                  })
                                }
                              >
                                {u.status === 1 ? "停用" : "启用"}
                              </Button>
                            </div>
                          )}
                        </TableCell>
                      </TableRow>
                    )
                  })}
                </TableBody>
              </Table>
              <div className="flex items-center justify-between text-sm text-muted-foreground">
                <span>
                  共 {total} 条 · 第 {page} / {totalPages} 页
                </span>
                <div className="flex gap-2">
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={page <= 1}
                    onClick={() => setPage((p) => p - 1)}
                  >
                    上一页
                  </Button>
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={page >= totalPages}
                    onClick={() => setPage((p) => p + 1)}
                  >
                    下一页
                  </Button>
                </div>
              </div>
            </>
          )}
        </CardContent>
      </Card>

      <AlertDialog
        open={pending !== null}
        onOpenChange={(o) => {
          if (!o) setPending(null)
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>确认操作</AlertDialogTitle>
            <AlertDialogDescription>
              {pending ? confirmText(pending) : ""}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction
              disabled={mutate.isPending}
              onClick={() => pending && mutate.mutate(pending)}
            >
              确认
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}
