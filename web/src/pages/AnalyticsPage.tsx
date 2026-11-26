import { useMemo, useState } from "react"
import { useQuery } from "@tanstack/react-query"
import { RefreshCw } from "lucide-react"
import { PageHeader } from "@/components/layout/PageHeader"
import { SharePie } from "@/components/dashboard/SharePie"
import { Button } from "@/components/ui/Button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/Card"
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
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/Tabs"
import { usageAnalysis, usageRanking } from "@/lib/api/usage"
import { errorMessage, formatNumber } from "@/lib/utils"

const HOUR = 3_600_000
const DAY = 24 * HOUR
const MAX_SPAN = 90 * DAY

const PRESETS: Record<string, { label: string; span: number }> = {
  "24h": { label: "最近 24 小时", span: DAY },
  "7d": { label: "最近 7 天", span: 7 * DAY },
  "30d": { label: "最近 30 天", span: 30 * DAY },
  custom: { label: "自定义", span: 0 },
}

function toLocalInput(d: Date): string {
  const pad = (n: number) => String(n).padStart(2, "0")
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`
}

function StatCard({ label, value, hint }: { label: string; value: string; hint?: string }) {
  return (
    <Card>
      <CardHeader className="pb-2">
        <CardTitle className="text-sm font-medium text-muted-foreground">{label}</CardTitle>
      </CardHeader>
      <CardContent>
        <p className="text-2xl font-semibold">{value}</p>
        {hint && <p className="mt-1 text-xs text-muted-foreground">{hint}</p>}
      </CardContent>
    </Card>
  )
}

export function AnalyticsPage() {
  const [preset, setPreset] = useState("7d")
  const [customStart, setCustomStart] = useState(() => toLocalInput(new Date(Date.now() - 7 * DAY)))
  const [customEnd, setCustomEnd] = useState(() => toLocalInput(new Date()))
  const [shareBy, setShareBy] = useState<"tokens" | "requests">("tokens")
  const [tick, setTick] = useState(() => Date.now())

  const range = useMemo(() => {
    if (preset === "custom") {
      const start = new Date(customStart)
      const end = new Date(customEnd)
      if (Number.isNaN(start.getTime()) || Number.isNaN(end.getTime())) return null
      if (end.getTime() <= start.getTime()) return null
      if (end.getTime() - start.getTime() > MAX_SPAN) return null
      return { start: start.toISOString(), end: end.toISOString() }
    }
    const end = new Date(tick)
    return {
      start: new Date(tick - PRESETS[preset].span).toISOString(),
      end: end.toISOString(),
    }
  }, [preset, customStart, customEnd, tick])

  const customProblem =
    preset !== "custom"
      ? ""
      : range === null
        ? "自定义时间无效：起止须完整、结束晚于开始、跨度不超过 90 天"
        : ""

  const analysis = useQuery({
    queryKey: ["usage", "analysis", range],
    queryFn: () => usageAnalysis(range!),
    enabled: range !== null,
  })
  const userRanking = useQuery({
    queryKey: ["usage", "ranking", "user", range],
    queryFn: () => usageRanking({ ...range!, kind: "user" }),
    enabled: range !== null,
  })

  const total = analysis.data?.total
  const pieItems = useMemo(() => {
    const items = analysis.data?.items ?? []
    return items
      .map((row) => ({
        name: row.key,
        value:
          shareBy === "tokens"
            ? row.prompt_tokens + row.completion_tokens
            : row.requests,
      }))
      .filter((x) => x.value > 0)
  }, [analysis.data, shareBy])

  const pct = (v: number | null | undefined) =>
    v === null || v === undefined ? "—" : `${(v * 100).toFixed(1)}%`

  return (
    <div>
      <PageHeader
        title="数据看板"
        description="模型调用分析与用户消耗排行（管理员）"
        actions={
          <div className="flex flex-wrap items-center gap-2">
            <Select value={preset} onValueChange={setPreset}>
              <SelectTrigger className="w-36">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {Object.entries(PRESETS).map(([key, p]) => (
                  <SelectItem key={key} value={key}>
                    {p.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Button variant="outline" onClick={() => setTick(Date.now())}>
              <RefreshCw /> 刷新
            </Button>
          </div>
        }
      />

      {preset === "custom" && (
        <Card className="mb-4">
          <CardContent className="flex flex-wrap items-end gap-3">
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
          </CardContent>
        </Card>
      )}

      <div className="space-y-4">
        {analysis.isError ? (
          <p className="py-4 text-center text-sm text-destructive">
            {errorMessage(analysis.error)}
          </p>
        ) : analysis.isLoading || !total ? (
          <div className="grid grid-cols-2 gap-4 lg:grid-cols-3">
            {Array.from({ length: 9 }, (_, i) => (
              <Skeleton key={i} className="h-28 w-full" />
            ))}
          </div>
        ) : (
          <div className="grid grid-cols-2 gap-4 lg:grid-cols-3">
            <StatCard label="总请求数" value={formatNumber(total.requests)} />
            <StatCard
              label="总 Token 数"
              value={formatNumber(total.prompt_tokens + total.completion_tokens)}
              hint={`输入 ${formatNumber(total.prompt_tokens)} · 输出 ${formatNumber(total.completion_tokens)}`}
            />
            <StatCard label="总缓存读数" value={formatNumber(total.cache_read_tokens)} />
            <StatCard label="总缓存写入" value={formatNumber(total.cache_write_tokens)} />
            <StatCard label="每分平均 RPM" value={total.rpm.toFixed(2)} />
            <StatCard label="每分平均 TPM" value={total.tpm.toFixed(1)} />
            <StatCard
              label="总成功率"
              value={pct(total.success_rate)}
              hint={`错误 ${formatNumber(total.errors)} 次`}
            />
            <StatCard
              label="平均延迟"
              value={total.avg_latency_ms === null ? "—" : `${Math.round(total.avg_latency_ms)} ms`}
            />
            <StatCard
              label="吞吐量"
              value={total.throughput_tps === null ? "—" : `${total.throughput_tps.toFixed(1)} t/s`}
              hint="输出 Token ÷ 请求总耗时"
            />
          </div>
        )}

        <Card>
          <CardHeader className="flex-row items-center justify-between space-y-0">
            <CardTitle className="text-base">模型分流</CardTitle>
            <Tabs value={shareBy} onValueChange={(v) => setShareBy(v as "tokens" | "requests")}>
              <TabsList>
                <TabsTrigger value="tokens">按 Token</TabsTrigger>
                <TabsTrigger value="requests">按请求</TabsTrigger>
              </TabsList>
            </Tabs>
          </CardHeader>
          <CardContent>
            {analysis.isLoading ? (
              <Skeleton className="h-72 w-full" />
            ) : pieItems.length === 0 ? (
              <p className="py-10 text-center text-sm text-muted-foreground">暂无数据</p>
            ) : (
              <SharePie items={pieItems} unit={shareBy === "tokens" ? "tokens" : "次"} />
            )}
          </CardContent>
        </Card>

        <Card>
          <CardHeader>
            <CardTitle className="text-base">用户消耗 Token 排行</CardTitle>
          </CardHeader>
          <CardContent>
            {userRanking.isLoading ? (
              <div className="space-y-2">
                {Array.from({ length: 5 }, (_, i) => (
                  <Skeleton key={i} className="h-10 w-full" />
                ))}
              </div>
            ) : userRanking.isError ? (
              <p className="py-6 text-center text-sm text-destructive">
                {errorMessage(userRanking.error)}
              </p>
            ) : userRanking.data?.items.length === 0 ? (
              <p className="py-10 text-center text-sm text-muted-foreground">暂无数据</p>
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead className="w-16">排名</TableHead>
                    <TableHead>用户</TableHead>
                    <TableHead>总 Token</TableHead>
                    <TableHead>输入</TableHead>
                    <TableHead>输出</TableHead>
                    <TableHead>请求数</TableHead>
                    <TableHead>错误</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {userRanking.data?.items.map((row) => (
                    <TableRow key={row.key}>
                      <TableCell className="text-muted-foreground">{row.rank}</TableCell>
                      <TableCell className="font-medium">{row.name || row.key}</TableCell>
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
    </div>
  )
}
