import { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Pencil, Plus, Trash2 } from "lucide-react"
import { toast } from "sonner"
import { PageHeader } from "@/components/layout/PageHeader"
import { TokenCreateDialog } from "@/components/tokens/TokenCreateDialog"
import { TokenLimitDialog } from "@/components/tokens/TokenLimitDialog"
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
import { Input } from "@/components/ui/Input"
import { Label } from "@/components/ui/Label"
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
import { deleteToken, listTokens } from "@/lib/api/tokens"
import type { Token } from "@/lib/api/types"
import { errorMessage, formatDateTime, formatNumber } from "@/lib/utils"

function tokenStatus(t: Token): { label: string; variant: "secondary" | "outline" | "destructive" } {
  if (t.status !== 1) return { label: "停用", variant: "outline" }
  if (t.expires_at && new Date(t.expires_at).getTime() <= Date.now()) {
    return { label: "已过期", variant: "destructive" }
  }
  return { label: "有效", variant: "secondary" }
}

export function TokensPage() {
  const { isAdmin } = useAuth()
  const queryClient = useQueryClient()
  const [userFilter, setUserFilter] = useState("")
  const [createOpen, setCreateOpen] = useState(false)
  const [limitTarget, setLimitTarget] = useState<Token | null>(null)
  const [deleteTarget, setDeleteTarget] = useState<Token | null>(null)

  const trimmed = userFilter.trim()
  const filterID = trimmed === "" ? undefined : Number(trimmed)
  const filterValid = filterID === undefined || (Number.isInteger(filterID) && filterID > 0)

  const tokens = useQuery({
    queryKey: ["tokens", isAdmin ? filterID : undefined],
    queryFn: () => listTokens(isAdmin ? filterID : undefined),
    enabled: filterValid,
  })

  const remove = useMutation({
    mutationFn: (id: number) => deleteToken(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["tokens"] })
      toast.success("令牌已吊销")
      setDeleteTarget(null)
    },
    onError: (err) => toast.error(errorMessage(err)),
  })

  return (
    <div>
      <PageHeader
        title="令牌管理"
        description="API 访问令牌的创建与吊销"
        actions={
          <Button onClick={() => setCreateOpen(true)}>
            <Plus /> 新建令牌
          </Button>
        }
      />

      <Card>
        <CardContent className="space-y-4">
          {isAdmin && (
            <div className="flex items-end gap-3">
              <div className="space-y-1">
                <Label className="text-xs">按用户 ID 过滤</Label>
                <Input
                  className="w-40"
                  placeholder="留空显示全部"
                  value={userFilter}
                  onChange={(e) => setUserFilter(e.target.value)}
                  inputMode="numeric"
                />
              </div>
              {!filterValid && (
                <p className="pb-2 text-sm text-destructive">用户 ID 须为正整数</p>
              )}
            </div>
          )}

          {tokens.isLoading ? (
            <div className="space-y-2">
              {Array.from({ length: 4 }, (_, i) => (
                <Skeleton key={i} className="h-10 w-full" />
              ))}
            </div>
          ) : tokens.isError ? (
            <p className="py-6 text-center text-sm text-destructive">
              {errorMessage(tokens.error)}
            </p>
          ) : tokens.data?.items.length === 0 ? (
            <p className="py-10 text-center text-sm text-muted-foreground">暂无令牌</p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>名称</TableHead>
                  {isAdmin && <TableHead>所属用户</TableHead>}
                  <TableHead>状态</TableHead>
                  <TableHead>每日上限</TableHead>
                  <TableHead>过期时间</TableHead>
                  <TableHead>创建时间</TableHead>
                  <TableHead className="w-24" />
                </TableRow>
              </TableHeader>
              <TableBody>
                {tokens.data?.items.map((t) => {
                  const st = tokenStatus(t)
                  return (
                    <TableRow key={t.id}>
                      <TableCell className="font-medium">{t.name || `令牌 #${t.id}`}</TableCell>
                      {isAdmin && <TableCell>{t.user_id}</TableCell>}
                      <TableCell>
                        <Badge variant={st.variant}>{st.label}</Badge>
                      </TableCell>
                      <TableCell className="text-xs whitespace-nowrap text-muted-foreground">
                        {t.daily_token_limit > 0
                          ? `${formatNumber(t.daily_token_limit)} tokens/日`
                          : "不限"}
                      </TableCell>
                      <TableCell className="text-xs text-muted-foreground">
                        {t.expires_at ? formatDateTime(t.expires_at) : "永不过期"}
                      </TableCell>
                      <TableCell className="text-xs text-muted-foreground">
                        {formatDateTime(t.created_at)}
                      </TableCell>
                      <TableCell>
                        <div className="flex items-center justify-end gap-1">
                          <Button
                            variant="ghost"
                            size="icon"
                            aria-label="修改每日上限"
                            onClick={() => setLimitTarget(t)}
                          >
                            <Pencil />
                          </Button>
                          <Button
                            variant="ghost"
                            size="icon"
                            aria-label="吊销令牌"
                            onClick={() => setDeleteTarget(t)}
                          >
                            <Trash2 className="text-destructive" />
                          </Button>
                        </div>
                      </TableCell>
                    </TableRow>
                  )
                })}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      <TokenCreateDialog
        open={createOpen}
        onOpenChange={setCreateOpen}
        isAdmin={isAdmin}
      />

      <TokenLimitDialog
        token={limitTarget}
        onOpenChange={(o) => {
          if (!o) setLimitTarget(null)
        }}
      />

      <AlertDialog
        open={deleteTarget !== null}
        onOpenChange={(o) => {
          if (!o) setDeleteTarget(null)
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>吊销令牌</AlertDialogTitle>
            <AlertDialogDescription>
              确定吊销令牌「{deleteTarget?.name || `#${deleteTarget?.id}`}
              」？使用该令牌的客户端将立即无法访问，且不可恢复。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction
              disabled={remove.isPending}
              onClick={() => deleteTarget && remove.mutate(deleteTarget.id)}
            >
              吊销
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}
