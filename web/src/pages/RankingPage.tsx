import { useMemo, useState } from "react"
import { keepPreviousData, useQuery } from "@tanstack/react-query"
import { RefreshCw } from "lucide-react"
import { PageHeader } from "@/components/layout/PageHeader"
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
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/Tabs"
import { ApiError } from "@/lib/api/client"
import { usageRanking } from "@/lib/api/usage"
import { errorMessage, formatNumber } from "@/lib/utils"

const DAY = 86_400_000
const MAX_SPAN = 366 * DAY

type Period = "today" | "week" | "month" | "year" | "custom"

const PERIODS: { value: Period; label: string }[] = [
  { value: "today", label: "今天" },
  { value: "week", label: "本周" },
  { value: "month", label: "本月" },
  { value: "year", label: "本年" },
  { value: "custom", label: "自定义" },
]

function periodRange(period: Period, now: Date): { start: Date; end: Date } {
  const end = now
  const start = new Date(now)
  start.setHours(0, 0, 0, 0)
  switch (period) {
    case "week": {
      const dow = (start.getDay() + 6) % 7
      start.setDate(start.getDate() - dow)
      break
    }
    case "month":
      start.setDate(1)
      break
    case "year":
      start.setMonth(0, 1)
      break
    default:
      break
  }
  return { start, end }
}

function toLocalInput(d: Date): string {
  const pad = (n: number) => String(n).padStart(2, "0")
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`
}

export function RankingPage() {
  const [period, setPeriod] = useState<Period>("today")
  const [kind, setKind] = useState<"model" | "user">("model")
  const [customStart, setCustomStart] = useState(() => toLocalInput(new Date(Date.now() - 7 * DAY)))
  const [customEnd, setCustomEnd] = useState(() => toLocalInput(new Date()))
  const [tick, setTick] = useState(() => Date.now())

  const range = useMemo(() => {
    if (period === "custom") {
      const start = new Date(customStart)
      const end = new Date(customEnd)
      if (Number.isNaN(start.getTime()) || Number.isNaN(end.getTime())) return null
      if (end.getTime() <= start.getTime()) return null
      if (end.getTime() - start.getTime() > MAX_SPAN) return null
      return { start: start.toISOString(), end: end.toISOString() }
    }
    const { start, end } = periodRange(period, new Date(tick))
    return { start: start.toISOString(), end: end.toISOString() }
  }, [period, customStart, customEnd, tick])

  const customProblem =
    period !== "custom" || range !== null
      ? ""
      : "自定义时间无效：起止须完整、结束晚于开始、跨度不超过 366 天"

  const ranking = useQuery({
    queryKey: ["usage", "ranking", kind, range],
    queryFn: () => usageRanking({ ...range!, kind }),
    enabled: range !== null,
    placeholderData: keepPreviousData,
    retry: (count, err) => !(err instanceof ApiError && err.status === 403) && count < 2,
  })

  const disabled =
    ranking.error instanceof ApiError &&
    ranking.error.status === 403 &&
    ranking.error.code === "ranking_disabled"

  return (
    <div>
      <PageHeader
        title="排行榜"
        description="按 Token 消耗排序的模型与用户榜单"
        actions={
          <Button variant="outline" onClick={() => setTick(Date.now())}>
            <RefreshCw /> 刷新
          </Button>
        }
      />

      <Card>
        <CardContent className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <Tabs value={period} onValueChange={(v) => setPeriod(v as Period)}>
              <TabsList>
                {PERIODS.map((p) => (
                  <TabsTrigger key={p.value} value={p.value}>
                    {p.label}
                  </TabsTrigger>
                ))}
              </TabsList>
            </Tabs>
            <Tabs value={kind} onValueChange={(v) => setKind(v as "model" | "user")}>
              <TabsList>
                <TabsTrigger value="model">模型榜</TabsTrigger>
                <TabsTrigger value="user">用户榜</TabsTrigger>
              </TabsList>
            </Tabs>
          </div>

          {period === "custom" && (
            <div className="flex flex-wrap items-end gap-3">
              <div className="space-y-1">
                <Label className="text-xs">开始时间</Label>
                <Input
                  type="datetime-local"
                  className="w-52"
                  value={customStart}
                  onChange={(e) => setCustomStart(e.target.value)}
                />
              </div>
              <div className="space-y-1">
                <Label className="text-xs">结束时间</Label>
                <Input
                  type="datetime-local"
                  className="w-52"
                  value={customEnd}
                  onChange={(e) => setCustomEnd(e.target.value)}
                />
              </div>
              {customProblem && <p className="text-sm text-destructive">{customProblem}</p>}
            </div>
          )}

          {ranking.isLoading ? (
            <div className="space-y-2">
              {Array.from({ length: 8 }, (_, i) => (
                <Skeleton key={i} className="h-10 w-full" />
              ))}
            </div>
          ) : disabled ? (
            <p className="py-10 text-center text-sm text-muted-foreground">
              管理员已关闭用户排行榜
            </p>
          ) : ranking.isError ? (
            <p className="py-6 text-center text-sm text-destructive">
              {errorMessage(ranking.error)}
            </p>
          ) : ranking.data?.items.length === 0 ? (
            <p className="py-10 text-center text-sm text-muted-foreground">该时间段暂无数据</p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead className="w-16">排名</TableHead>
                  <TableHead>{kind === "model" ? "模型" : "用户"}</TableHead>
                  <TableHead>总 Token</TableHead>
                  <TableHead>输入</TableHead>
                  <TableHead>输出</TableHead>
                  <TableHead>请求数</TableHead>
                  <TableHead>错误</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {ranking.data?.items.map((row) => (
                  <TableRow key={row.key}>
                    <TableCell className="text-muted-foreground">{row.rank}</TableCell>
                    <TableCell className="font-medium">
                      {kind === "model" ? (
                        <span className="font-mono text-sm">{row.key}</span>
                      ) : (
                        row.name || row.key
                      )}
                    </TableCell>
                    <TableCell>{formatNumber(row.total_tokens)}</TableCell>
                    <TableCell>{formatNumber(row.prompt_tokens)}</TableCell>
                    <TableCell>{formatNumber(row.completion_tokens)}</TableCell>
                    <TableCell>{formatNumber(row.requests)}</TableCell>
                    <TableCell className={row.errors > 0 ? "text-destructive" : ""}>
                      {formatNumber(row.errors)}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>
    </div>
  )
}
