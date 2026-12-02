import { useEffect, useRef, useState } from "react"
import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { MoreHorizontal, Plus, RefreshCw } from "lucide-react"
import { toast } from "sonner"
import { PageHeader } from "@/components/layout/PageHeader"
import { ChannelFormDialog } from "@/components/channels/ChannelFormDialog"
import { ChannelQuotaDialog } from "@/components/channels/ChannelQuotaDialog"
import { ChannelRulesDialog } from "@/components/channels/ChannelRulesDialog"
import { ChannelTestDialog } from "@/components/channels/ChannelTestDialog"
import { HealthBadge } from "@/components/channels/HealthBadge"
import { QuotaBadge } from "@/components/channels/QuotaBadge"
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
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSub,
  DropdownMenuSubContent,
  DropdownMenuSubTrigger,
  DropdownMenuTrigger,
} from "@/components/ui/DropdownMenu"
import { Input } from "@/components/ui/Input"
import { Label } from "@/components/ui/Label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/Select"
import { Skeleton } from "@/components/ui/Skeleton"
import { Switch } from "@/components/ui/Switch"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/Table"
import {
  deleteChannel,
  disableChannelKey,
  enableChannelKey,
  listChannels,
  refreshChannelQuotas,
} from "@/lib/api/channels"
import type { Channel, ChannelKey } from "@/lib/api/types"
import { errorMessage, formatDateTime } from "@/lib/utils"

const PAGE_SIZE = 20
const ALL = "all"
// Channels and keys share the same status encoding: 1 enabled, 2 disabled.
const STATUS_DISABLED = 2

// Keys are only visible to the channel owner and admins; the count of enabled
// keys is returned to everyone, so the pool summary degrades to that number.
function keyPoolText(channel: Channel): string {
  return channel.keys ? `${channel.keys_enabled}/${channel.keys.length}` : `启用 ${channel.keys_enabled}`
}

function disabledKeysOf(channel: Channel): ChannelKey[] {
  return (channel.keys ?? []).filter((key) => key.status === STATUS_DISABLED)
}

// A key is identified by its label plus the last 4 chars of the secret; the
// full secret is never returned by the API.
function keyLabel(key: ChannelKey, index: number): string {
  const label = key.label.trim() || `密钥 ${index + 1}`
  return key.hint ? `${label} ····${key.hint}` : label
}

interface KeyStatusVariables {
  id: number
  keyId: number
  enable: boolean
  /** Channel status before the change, to tell whether the pool ran dry. */
  channelStatus: number
}

export function ChannelsPage() {
  const queryClient = useQueryClient()
  const [type, setType] = useState(ALL)
  const [status, setStatus] = useState(ALL)
  const [model, setModel] = useState("")
  const [mine, setMine] = useState(false)
  const [page, setPage] = useState(1)

  const [formTarget, setFormTarget] = useState<{ channel?: Channel } | null>(null)
  const [rulesTarget, setRulesTarget] = useState<Channel | null>(null)
  const [testTarget, setTestTarget] = useState<Channel | null>(null)
  const [quotaTarget, setQuotaTarget] = useState<Channel | null>(null)
  const [deleteTarget, setDeleteTarget] = useState<Channel | null>(null)

  const params = {
    type: type === ALL ? undefined : type,
    status: status === ALL ? undefined : Number(status),
    model: model.trim() || undefined,
    mine,
    page,
    page_size: PAGE_SIZE,
  }
  const channels = useQuery({
    queryKey: ["channels", params],
    queryFn: () => listChannels(params),
    placeholderData: keepPreviousData,
  })

  const remove = useMutation({
    mutationFn: (id: number) => deleteChannel(id),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["channels"] })
      toast.success("渠道已删除")
      setDeleteTarget(null)
    },
    onError: (err) => toast.error(errorMessage(err)),
  })

  // Manual key recovery: an auto-disabled key is put back into rotation here,
  // never by saving the channel form. Taking the last usable key out disables
  // the whole channel, which the returned view tells us about.
  const keyStatus = useMutation({
    mutationFn: ({ id, keyId, enable }: KeyStatusVariables) =>
      enable ? enableChannelKey(id, keyId) : disableChannelKey(id, keyId),
    onSuccess: (updated, variables) => {
      void queryClient.invalidateQueries({ queryKey: ["channels"] })
      if (!variables.enable && variables.channelStatus === 1 && updated.status === STATUS_DISABLED) {
        toast.success("密钥已摘除；池内已无可用密钥，渠道一并停用")
        return
      }
      if (variables.enable && updated.status === STATUS_DISABLED) {
        // Re-enabling a key never re-enables a channel that ran out of keys.
        toast.success("密钥已启用；渠道仍处于停用状态，需单独重新启用")
        return
      }
      toast.success(variables.enable ? "密钥已启用" : "密钥已摘除")
    },
    onError: (err) => toast.error(errorMessage(err)),
  })

  const autoRefreshInFlight = useRef(false)
  const refreshQuotas = useMutation({
    mutationFn: ({ ids }: { ids: number[]; silent?: boolean }) => refreshChannelQuotas(ids),
    onSuccess: (result, variables) => {
      void queryClient.invalidateQueries({ queryKey: ["channels"] })
      if (variables.silent) return
      const failures = Object.values(result.items).filter((item) => item.state === "error").length
      if (failures > 0) toast.error(`${variables.ids.length} 个渠道已处理，${failures} 个查询失败`)
      else toast.success(`已刷新 ${variables.ids.length} 个渠道的额度`)
    },
    onError: (err, variables) => {
      if (variables.silent) return
      toast.error(errorMessage(err))
    },
    onSettled: (_data, _error, variables) => {
      if (variables.silent) autoRefreshInFlight.current = false
    },
  })

  const total = channels.data?.total ?? 0
  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE))

  useEffect(() => {
    const refreshDue = () => {
      if (document.hidden || autoRefreshInFlight.current) return
      const now = Date.now()
      const ids = (channels.data?.items ?? [])
        .filter((channel) => {
          const interval = channel.quota_config.refresh_interval_minutes
          if (!channel.quota_config.enabled || interval <= 0) return false
          const checkedAt = Date.parse(channel.quota.checked_at ?? "")
          return !Number.isFinite(checkedAt) || now - checkedAt >= interval * 60_000
        })
        .map((channel) => channel.id)
      if (ids.length > 0) {
        autoRefreshInFlight.current = true
        refreshQuotas.mutate({ ids, silent: true })
      }
    }
    refreshDue()
    const timer = window.setInterval(refreshDue, 30_000)
    return () => window.clearInterval(timer)
  }, [channels.data?.items, refreshQuotas.mutate])

  const resetPage = () => setPage(1)

  return (
    <div>
      <PageHeader
        title="渠道管理"
        description="上游渠道、额度、健康状态与调度规则"
        actions={
          <div className="flex flex-wrap gap-2">
            <Button
              variant="outline"
              disabled={refreshQuotas.isPending || !channels.data?.items.length}
              onClick={() =>
                refreshQuotas.mutate({ ids: channels.data?.items.map((channel) => channel.id) ?? [] })
              }
            >
              <RefreshCw className={refreshQuotas.isPending ? "animate-spin" : undefined} />
              {refreshQuotas.isPending ? "刷新中…" : "刷新本页额度"}
            </Button>
            <Button onClick={() => setFormTarget({})}>
              <Plus /> 新建渠道
            </Button>
          </div>
        }
      />

      <Card>
        <CardContent className="space-y-4">
          <div className="flex flex-wrap items-end gap-3">
            <div className="space-y-1">
              <Label className="text-xs">协议类型</Label>
              <Select
                value={type}
                onValueChange={(v) => {
                  setType(v)
                  resetPage()
                }}
              >
                <SelectTrigger className="w-32">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value={ALL}>全部</SelectItem>
                  <SelectItem value="openai">OpenAI</SelectItem>
                  <SelectItem value="claude">Claude</SelectItem>
                  <SelectItem value="gemini">Gemini</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1">
              <Label className="text-xs">状态</Label>
              <Select
                value={status}
                onValueChange={(v) => {
                  setStatus(v)
                  resetPage()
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
            <div className="space-y-1">
              <Label className="text-xs">模型</Label>
              <Input
                className="w-48"
                placeholder="按模型过滤"
                value={model}
                onChange={(e) => {
                  setModel(e.target.value)
                  resetPage()
                }}
              />
            </div>
            <div className="flex items-center gap-2 pb-2">
              <Switch
                checked={mine}
                onCheckedChange={(v) => {
                  setMine(v)
                  resetPage()
                }}
              />
              <Label>只看我的</Label>
            </div>
          </div>

          {channels.isLoading ? (
            <div className="space-y-2">
              {Array.from({ length: 5 }, (_, i) => (
                <Skeleton key={i} className="h-10 w-full" />
              ))}
            </div>
          ) : channels.isError ? (
            <p className="py-6 text-center text-sm text-destructive">
              {errorMessage(channels.error)}
            </p>
          ) : channels.data?.items.length === 0 ? (
            <p className="py-10 text-center text-sm text-muted-foreground">暂无渠道</p>
          ) : (
            <>
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>名称</TableHead>
                    <TableHead>类型</TableHead>
                    <TableHead>模型</TableHead>
                    <TableHead>优先级</TableHead>
                    <TableHead>权重</TableHead>
                    <TableHead>密钥</TableHead>
                    <TableHead>状态</TableHead>
                    <TableHead>健康</TableHead>
                    <TableHead>额度</TableHead>
                    <TableHead>所有者</TableHead>
                    <TableHead>更新时间</TableHead>
                    <TableHead className="w-12" />
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {channels.data?.items.map((ch) => (
                    <TableRow key={ch.id}>
                      <TableCell className="font-medium">{ch.name}</TableCell>
                      <TableCell>
                        <Badge variant="outline">{ch.type}</Badge>
                      </TableCell>
                      <TableCell className="max-w-52">
                        <span className="block truncate text-xs text-muted-foreground">
                          {ch.models.join(", ")}
                        </span>
                      </TableCell>
                      <TableCell>{ch.priority}</TableCell>
                      <TableCell>{ch.weight}</TableCell>
                      <TableCell>
                        <div className="flex flex-wrap items-center gap-1">
                          <span className="text-xs text-muted-foreground">{keyPoolText(ch)}</span>
                          {disabledKeysOf(ch).length > 0 && (
                            <Badge variant="outline" className="border-destructive/40 text-destructive">
                              {disabledKeysOf(ch).length} 个密钥已摘除
                            </Badge>
                          )}
                        </div>
                      </TableCell>
                      <TableCell>
                        <Badge variant={ch.status === 1 ? "secondary" : "outline"}>
                          {ch.status === 1 ? "启用" : "停用"}
                        </Badge>
                      </TableCell>
                      <TableCell>
                        <HealthBadge health={ch.health} />
                      </TableCell>
                      <TableCell>
                        <QuotaBadge quota={ch.quota} onClick={() => setQuotaTarget(ch)} />
                      </TableCell>
                      <TableCell>{ch.owner_name}</TableCell>
                      <TableCell className="text-xs text-muted-foreground">
                        {formatDateTime(ch.updated_at)}
                      </TableCell>
                      <TableCell>
                        {ch.can_edit && (
                          <DropdownMenu>
                            <DropdownMenuTrigger asChild>
                              <Button variant="ghost" size="icon">
                                <MoreHorizontal />
                              </Button>
                            </DropdownMenuTrigger>
                            <DropdownMenuContent align="end">
                              <DropdownMenuItem onClick={() => setFormTarget({ channel: ch })}>
                                编辑
                              </DropdownMenuItem>
                              {(ch.keys?.length ?? 0) > 0 && (
                                <DropdownMenuSub>
                                  <DropdownMenuSubTrigger>密钥启停</DropdownMenuSubTrigger>
                                  <DropdownMenuSubContent className="max-h-72 overflow-y-auto">
                                    {(ch.keys ?? []).map((key, index) => {
                                      const enable = key.status === STATUS_DISABLED
                                      return (
                                        <DropdownMenuItem
                                          key={key.id}
                                          disabled={keyStatus.isPending}
                                          onClick={() =>
                                            keyStatus.mutate({
                                              id: ch.id,
                                              keyId: key.id,
                                              enable,
                                              channelStatus: ch.status,
                                            })
                                          }
                                        >
                                          <span className="truncate">
                                            {enable ? "启用" : "摘除"} {keyLabel(key, index)}
                                          </span>
                                        </DropdownMenuItem>
                                      )
                                    })}
                                  </DropdownMenuSubContent>
                                </DropdownMenuSub>
                              )}
                              <DropdownMenuItem onClick={() => setRulesTarget(ch)}>
                                调度规则
                              </DropdownMenuItem>
                              <DropdownMenuItem onClick={() => setTestTarget(ch)}>
                                连通性测试
                              </DropdownMenuItem>
                              <DropdownMenuItem onClick={() => setQuotaTarget(ch)}>
                                额度详情
                              </DropdownMenuItem>
                              <DropdownMenuItem
                                variant="destructive"
                                onClick={() => setDeleteTarget(ch)}
                              >
                                删除
                              </DropdownMenuItem>
                            </DropdownMenuContent>
                          </DropdownMenu>
                        )}
                      </TableCell>
                    </TableRow>
                  ))}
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

      {formTarget && (
        <ChannelFormDialog
          channel={formTarget.channel}
          open
          onOpenChange={(o) => {
            if (!o) setFormTarget(null)
          }}
        />
      )}
      {rulesTarget && (
        <ChannelRulesDialog
          channel={rulesTarget}
          open
          onOpenChange={(o) => {
            if (!o) setRulesTarget(null)
          }}
        />
      )}
      {testTarget && (
        <ChannelTestDialog
          channel={testTarget}
          open
          onOpenChange={(o) => {
            if (!o) setTestTarget(null)
          }}
        />
      )}
      {quotaTarget && (
        <ChannelQuotaDialog
          channel={quotaTarget}
          open
          onOpenChange={(open) => {
            if (!open) setQuotaTarget(null)
          }}
        />
      )}
      <AlertDialog
        open={deleteTarget !== null}
        onOpenChange={(o) => {
          if (!o) setDeleteTarget(null)
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>删除渠道</AlertDialogTitle>
            <AlertDialogDescription>
              确定删除渠道「{deleteTarget?.name}」？删除后不再参与调度。
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>取消</AlertDialogCancel>
            <AlertDialogAction
              disabled={remove.isPending}
              onClick={() => deleteTarget && remove.mutate(deleteTarget.id)}
            >
              删除
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}
