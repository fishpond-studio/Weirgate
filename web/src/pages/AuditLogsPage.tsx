import { useState } from "react"
import { keepPreviousData, useQuery } from "@tanstack/react-query"
import { Search } from "lucide-react"
import { PageHeader } from "@/components/layout/PageHeader"
import { Badge } from "@/components/ui/Badge"
import { Button } from "@/components/ui/Button"
import { Card, CardContent } from "@/components/ui/Card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/Dialog"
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
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/Table"
import { listAuditLogs } from "@/lib/api/audit"
import type { AuditLog } from "@/lib/api/types"
import { errorMessage, formatDateTime } from "@/lib/utils"

const PAGE_SIZE = 50
const ALL = "all"

const OBJECT_TYPES: { value: string; label: string }[] = [
  { value: "channel", label: "渠道" },
  { value: "channel_key", label: "渠道密钥" },
  { value: "rule", label: "规则" },
  { value: "token", label: "令牌" },
  { value: "user", label: "用户" },
  { value: "setting", label: "配置" },
]

interface Filters {
  actor: string
  objectType: string
  objectID: string
  start: string
  end: string
}

const EMPTY_FILTERS: Filters = {
  actor: "",
  objectType: ALL,
  objectID: "",
  start: "",
  end: "",
}

function validate(f: Filters): string {
  if (f.actor.trim() !== "") {
    const n = Number(f.actor.trim())
    if (!Number.isInteger(n) || n <= 0) return "操作者 ID 须为正整数"
  }
  if ((f.start === "") !== (f.end === "")) return "起止时间需同时填写或同时留空"
  if (f.start !== "" && f.end !== "") {
    const start = new Date(f.start)
    const end = new Date(f.end)
    if (Number.isNaN(start.getTime()) || Number.isNaN(end.getTime())) {
      return "时间格式不正确"
    }
    if (end.getTime() <= start.getTime()) return "结束时间必须晚于开始时间"
  }
  return ""
}

function JsonBlock({ label, value }: { label: string; value: unknown }) {
  return (
    <div className="space-y-1">
      <p className="text-xs font-medium text-muted-foreground">{label}</p>
      <pre className="max-h-64 overflow-auto rounded-md border bg-muted p-3 text-xs">
        {value == null ? "无" : JSON.stringify(value, null, 2)}
      </pre>
    </div>
  )
}

export function AuditLogsPage() {
  const [draft, setDraft] = useState<Filters>(EMPTY_FILTERS)
  const [applied, setApplied] = useState<Filters>(EMPTY_FILTERS)
  const [page, setPage] = useState(1)
  const [detail, setDetail] = useState<AuditLog | null>(null)

  const problem = validate(draft)
  const appliedProblem = validate(applied)
  const set = (patch: Partial<Filters>) => setDraft((f) => ({ ...f, ...patch }))

  const logs = useQuery({
    queryKey: ["audit", applied, page],
    queryFn: () =>
      listAuditLogs({
        actor_user_id:
          applied.actor.trim() === "" ? undefined : Number(applied.actor.trim()),
        object_type: applied.objectType === ALL ? undefined : applied.objectType,
        object_id: applied.objectID.trim() || undefined,
        start: applied.start === "" ? undefined : new Date(applied.start).toISOString(),
        end: applied.end === "" ? undefined : new Date(applied.end).toISOString(),
        page,
        page_size: PAGE_SIZE,
      }),
    enabled: appliedProblem === "",
    placeholderData: keepPreviousData,
  })

  const total = logs.data?.total ?? 0
  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE))

  const search = () => {
    if (problem !== "") return
    setApplied(draft)
    setPage(1)
  }

  return (
    <div>
      <PageHeader title="审计日志" description="管理操作记录（管理员）" />

      <Card>
        <CardContent className="space-y-4">
          <div className="flex flex-wrap items-end gap-3">
            <div className="space-y-1">
              <Label className="text-xs">操作者 ID</Label>
              <Input
                className="w-28"
                placeholder="可选"
                value={draft.actor}
                onChange={(e) => set({ actor: e.target.value })}
                inputMode="numeric"
              />
            </div>
            <div className="space-y-1">
              <Label className="text-xs">对象类型</Label>
              <Select
                value={draft.objectType}
                onValueChange={(v) => set({ objectType: v })}
              >
                <SelectTrigger className="w-28">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value={ALL}>全部</SelectItem>
                  {OBJECT_TYPES.map((t) => (
                    <SelectItem key={t.value} value={t.value}>
                      {t.label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1">
              <Label className="text-xs">对象 ID</Label>
              <Input
                className="w-40"
                placeholder="如渠道 ID 或配置键"
                value={draft.objectID}
                onChange={(e) => set({ objectID: e.target.value })}
              />
            </div>
            <div className="space-y-1">
              <Label className="text-xs">开始时间</Label>
              <Input
                type="datetime-local"
                className="w-52"
                value={draft.start}
                onChange={(e) => set({ start: e.target.value })}
              />
            </div>
            <div className="space-y-1">
              <Label className="text-xs">结束时间</Label>
              <Input
                type="datetime-local"
                className="w-52"
                value={draft.end}
                onChange={(e) => set({ end: e.target.value })}
              />
            </div>
            <Button disabled={problem !== ""} onClick={search}>
              <Search /> 查询
            </Button>
          </div>
          {problem !== "" && <p className="text-sm text-destructive">{problem}</p>}

          {logs.isLoading ? (
            <div className="space-y-2">
              {Array.from({ length: 6 }, (_, i) => (
                <Skeleton key={i} className="h-10 w-full" />
              ))}
            </div>
          ) : logs.isError ? (
            <p className="py-6 text-center text-sm text-destructive">
              {errorMessage(logs.error)}
            </p>
          ) : logs.data?.items.length === 0 ? (
            <p className="py-10 text-center text-sm text-muted-foreground">暂无审计记录</p>
          ) : (
            <>
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>时间</TableHead>
                    <TableHead>操作者</TableHead>
                    <TableHead>动作</TableHead>
                    <TableHead>对象类型</TableHead>
                    <TableHead>对象 ID</TableHead>
                    <TableHead>IP</TableHead>
                    <TableHead className="w-20" />
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {logs.data?.items.map((log) => (
                    <TableRow key={log.id}>
                      <TableCell className="text-xs whitespace-nowrap text-muted-foreground">
                        {formatDateTime(log.created_at)}
                      </TableCell>
                      <TableCell>{log.actor_user_id || "系统"}</TableCell>
                      <TableCell>
                        <Badge variant="outline" className="font-mono text-xs">
                          {log.action}
                        </Badge>
                      </TableCell>
                      <TableCell className="text-xs">
                        {OBJECT_TYPES.find((t) => t.value === log.object_type)?.label ??
                          log.object_type}
                      </TableCell>
                      <TableCell className="max-w-40">
                        <span className="block truncate font-mono text-xs" title={log.object_id}>
                          {log.object_id}
                        </span>
                      </TableCell>
                      <TableCell className="font-mono text-xs">{log.ip || "—"}</TableCell>
                      <TableCell>
                        <Button variant="ghost" size="sm" onClick={() => setDetail(log)}>
                          详情
                        </Button>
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

      <Dialog
        open={detail !== null}
        onOpenChange={(o) => {
          if (!o) setDetail(null)
        }}
      >
        <DialogContent className="sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle>审计详情</DialogTitle>
            <DialogDescription>
              {detail?.action} · {formatDateTime(detail?.created_at)}
            </DialogDescription>
          </DialogHeader>
          <div className="grid gap-4 sm:grid-cols-2">
            <JsonBlock label="变更前" value={detail?.before} />
            <JsonBlock label="变更后" value={detail?.after} />
          </div>
        </DialogContent>
      </Dialog>
    </div>
  )
}
