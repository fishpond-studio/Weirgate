import { useEffect, useRef, useState } from "react"
import { keepPreviousData, useQuery } from "@tanstack/react-query"
import { Download, Search } from "lucide-react"
import { PageHeader } from "@/components/layout/PageHeader"
import { Badge } from "@/components/ui/Badge"
import { Button } from "@/components/ui/Button"
import { Card, CardContent } from "@/components/ui/Card"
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
import { downloadCSV, usageLogsToCSV } from "@/lib/csv"
import { toast } from "sonner"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/Table"
import { useAuth } from "@/hooks/useAuth"
import type { UsageLog } from "@/lib/api/types"
import { usageLogs } from "@/lib/api/usage"
import { errorMessage, formatDateTime, formatNumber } from "@/lib/utils"

const MAX_SPAN = 31 * 24 * 3_600_000

function toLocalInput(d: Date): string {
  const pad = (n: number) => String(n).padStart(2, "0")
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`
}

interface Filters {
  start: string
  end: string
  requestID: string
  model: string
  channelID: string
  status: string
  userID: string
}

function defaultFilters(): Filters {
  const now = new Date()
  // datetime-local has minute precision; round the end up so records created
  // within the current minute are not excluded.
  const end = new Date(Math.ceil(now.getTime() / 60_000) * 60_000)
  return {
    start: toLocalInput(new Date(now.getTime() - 24 * 3_600_000)),
    end: toLocalInput(end),
    requestID: "",
    model: "",
    channelID: "",
    status: "all",
    userID: "",
  }
}

function validate(f: Filters, isAdmin: boolean): string {
  const start = new Date(f.start)
  const end = new Date(f.end)
  if (Number.isNaN(start.getTime()) || Number.isNaN(end.getTime())) {
    return "请填写完整的起止时间"
  }
  if (end.getTime() <= start.getTime()) return "结束时间必须晚于开始时间"
  if (end.getTime() - start.getTime() > MAX_SPAN) return "时间范围不能超过 31 天"
  if (f.channelID.trim() !== "") {
    const n = Number(f.channelID.trim())
    if (!Number.isInteger(n) || n <= 0) return "渠道 ID 须为正整数"
  }
  if (isAdmin && f.userID.trim() !== "") {
    const n = Number(f.userID.trim())
    if (!Number.isInteger(n) || n < 0) return "用户 ID 须为非负整数"
  }
  if (f.requestID.length > 128) return "请求 ID 不能超过 128 个字符"
  return ""
}

export function UsageLogsPage() {
  const { isAdmin } = useAuth()
  const [draft, setDraft] = useState<Filters>(defaultFilters)
  const [applied, setApplied] = useState<Filters>(defaultFilters)
  const [page, setPage] = useState(1)
  const [pageSize, setPageSize] = useState(50)
  const [exporting, setExporting] = useState(false)
  const exportAbortRef = useRef<AbortController | null>(null)

  useEffect(() => {
    return () => {
      exportAbortRef.current?.abort()
    }
  }, [])

  const problem = validate(draft, isAdmin)
  const appliedProblem = validate(applied, isAdmin)

  const set = (patch: Partial<Filters>) => setDraft((f) => ({ ...f, ...patch }))

  const logs = useQuery({
    queryKey: ["usage", "logs", applied, page, pageSize],
    queryFn: ({ signal }) =>
      usageLogs(
        {
          start: new Date(applied.start).toISOString(),
          end: new Date(applied.end).toISOString(),
          request_id: applied.requestID.trim() || undefined,
          model: applied.model.trim() || undefined,
          channel_id:
            applied.channelID.trim() === "" ? undefined : Number(applied.channelID.trim()),
          status: applied.status === "all" ? undefined : (applied.status as "success" | "error"),
          user_id:
            isAdmin && applied.userID.trim() !== "" ? Number(applied.userID.trim()) : undefined,
          page,
          page_size: pageSize,
        },
        signal,
      ),
    enabled: appliedProblem === "",
    placeholderData: keepPreviousData,
  })

  const total = logs.data?.total ?? 0
  const totalPages = Math.max(1, Math.ceil(total / pageSize))

  const search = () => {
    if (problem !== "") return
    setApplied(draft)
    setPage(1)
  }

  // Export walks every page of the current filter, not just the visible one,
  // so the file is a complete answer to what the user filtered on. The server
  // caps page_size at 1000; a bounded loop stops a runaway range from pulling
  // silently forever.
  const exportCSV = async () => {
    if (appliedProblem !== "") return
    exportAbortRef.current?.abort()
    const controller = new AbortController()
    exportAbortRef.current = controller
    setExporting(true)
    try {
      const startTime = new Date(applied.start)
      const appliedEnd = new Date(applied.end)
      const now = new Date()
      // Clamp a rounded-up future end bound to now so records arriving mid-export
      // cannot shift OFFSET-based pages.
      const clampedEnd = appliedEnd.getTime() > now.getTime() ? now : appliedEnd
      const endTime = clampedEnd.getTime() > startTime.getTime() ? clampedEnd : appliedEnd
      const rows: UsageLog[] = []
      const seen = new Set<number>()
      const pageSize = 1000
      const maxPages = 100
      let current = 1
      let total = 0
      let truncated = false
      while (current <= maxPages) {
        const res = await usageLogs(
          {
            start: startTime.toISOString(),
            end: endTime.toISOString(),
            request_id: applied.requestID.trim() || undefined,
            model: applied.model.trim() || undefined,
            channel_id:
              applied.channelID.trim() === "" ? undefined : Number(applied.channelID.trim()),
            status: applied.status === "all" ? undefined : (applied.status as "success" | "error"),
            user_id:
              isAdmin && applied.userID.trim() !== "" ? Number(applied.userID.trim()) : undefined,
            page: current,
            page_size: pageSize,
          },
          controller.signal,
        )
        total = res.total
        for (const item of res.items) {
          if (!seen.has(item.id)) {
            seen.add(item.id)
            rows.push(item)
          }
        }
        if (res.items.length < pageSize || rows.length >= total) {
          break
        }
        if (current === maxPages) {
          truncated = true
          break
        }
        current += 1
      }

      if (controller.signal.aborted) return
      if (truncated) {
        toast.error(`数据量超过 10 万条，仅导出前 ${rows.length} 条，请缩小时间范围`)
      }
      const stamp = new Date().toISOString().slice(0, 19).replace(/[:T]/g, "-")
      downloadCSV(`usage-logs-${stamp}.csv`, usageLogsToCSV(rows))
      toast.success(`已导出 ${rows.length} 条记录`)
    } catch (e) {
      if (controller.signal.aborted || (e instanceof DOMException && e.name === "AbortError")) {
        return
      }
      toast.error(e instanceof Error ? e.message : "导出失败")
    } finally {
      if (exportAbortRef.current === controller) {
        exportAbortRef.current = null
        if (!controller.signal.aborted) {
          setExporting(false)
        }
      }
    }
  }

  return (
    <div>
      <PageHeader
        title="用量明细"
        description="逐条请求记录与过滤查询"
        actions={
          <Button
            variant="outline"
            size="sm"
            disabled={appliedProblem !== "" || exporting}
            onClick={exportCSV}
          >
            <Download className="mr-1.5 size-4" />
            {exporting ? "导出中…" : "导出 CSV"}
          </Button>
        }
      />

      <Card>
        <CardContent className="space-y-4">
          <div className="flex flex-wrap items-end gap-3">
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
            <div className="space-y-1">
              <Label className="text-xs">请求 ID</Label>
              <Input
                className="w-48"
                placeholder="精确匹配"
                value={draft.requestID}
                onChange={(e) => set({ requestID: e.target.value })}
              />
            </div>
            <div className="space-y-1">
              <Label className="text-xs">模型</Label>
              <Input
                className="w-40"
                placeholder="按模型过滤"
                value={draft.model}
                onChange={(e) => set({ model: e.target.value })}
              />
            </div>
            <div className="space-y-1">
              <Label className="text-xs">渠道 ID</Label>
              <Input
                className="w-28"
                placeholder="可选"
                value={draft.channelID}
                onChange={(e) => set({ channelID: e.target.value })}
                inputMode="numeric"
              />
            </div>
            <div className="space-y-1">
              <Label className="text-xs">状态</Label>
              <Select value={draft.status} onValueChange={(v) => set({ status: v })}>
                <SelectTrigger className="w-28">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="all">全部</SelectItem>
                  <SelectItem value="success">成功</SelectItem>
                  <SelectItem value="error">失败</SelectItem>
                </SelectContent>
              </Select>
            </div>
            {isAdmin && (
              <div className="space-y-1">
                <Label className="text-xs">用户 ID</Label>
                <Input
                  className="w-28"
                  placeholder="全部用户"
                  value={draft.userID}
                  onChange={(e) => set({ userID: e.target.value })}
                  inputMode="numeric"
                />
              </div>
            )}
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
            <p className="py-10 text-center text-sm text-muted-foreground">
              该时间范围内暂无请求记录
            </p>
          ) : (
            <>
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>时间</TableHead>
                    <TableHead>请求 ID</TableHead>
                    <TableHead>模型</TableHead>
                    <TableHead>渠道</TableHead>
                    <TableHead className="text-right">Tokens</TableHead>
                    <TableHead>状态</TableHead>
                    <TableHead className="text-right">延迟</TableHead>
                    <TableHead className="text-right">首字</TableHead>
                    <TableHead>错误</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {logs.data?.items.map((log) => (
                    <TableRow key={log.id}>
                      <TableCell className="text-xs whitespace-nowrap text-muted-foreground">
                        {formatDateTime(log.created_at)}
                      </TableCell>
                      <TableCell className="max-w-36">
                        <span className="block truncate font-mono text-xs" title={log.request_id}>
                          {log.request_id}
                        </span>
                      </TableCell>
                      <TableCell className="max-w-40">
                        <span className="block truncate text-xs" title={log.model}>
                          {log.model}
                        </span>
                      </TableCell>
                      <TableCell className="text-xs">{log.channel_id ?? "—"}</TableCell>
                      <TableCell className="text-right text-xs whitespace-nowrap">
                        {formatNumber(log.prompt_tokens + log.completion_tokens)}
                      </TableCell>
                      <TableCell>
                        <Badge variant={log.status_code < 400 ? "secondary" : "destructive"}>
                          {log.status_code}
                        </Badge>
                      </TableCell>
                      <TableCell className="text-right text-xs">
                        {log.latency_ms != null ? `${formatNumber(log.latency_ms)} ms` : "—"}
                      </TableCell>
                      <TableCell className="text-right text-xs">
                        {log.first_token_ms != null ? `${formatNumber(log.first_token_ms)} ms` : "—"}
                      </TableCell>
                      <TableCell className="max-w-40">
                        {log.error_code ? (
                          <span
                            className="block truncate text-xs text-destructive"
                            title={log.upstream_error ?? log.error_code}
                          >
                            {log.error_code}
                          </span>
                        ) : (
                          <span className="text-xs text-muted-foreground">—</span>
                        )}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
              <div className="flex flex-wrap items-center justify-between gap-3 text-sm text-muted-foreground">
                <span>
                  共 {formatNumber(total)} 条 · 第 {page} / {totalPages} 页
                </span>
                <div className="flex items-center gap-2">
                  <Select
                    value={String(pageSize)}
                    onValueChange={(v) => {
                      setPageSize(Number(v))
                      setPage(1)
                    }}
                  >
                    <SelectTrigger className="w-24">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="20">20 条/页</SelectItem>
                      <SelectItem value="50">50 条/页</SelectItem>
                      <SelectItem value="100">100 条/页</SelectItem>
                    </SelectContent>
                  </Select>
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
    </div>
  )
}
