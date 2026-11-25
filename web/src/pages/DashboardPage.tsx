import { useMemo, useState } from "react"
import { useQuery } from "@tanstack/react-query"
import { RefreshCw } from "lucide-react"
import { PageHeader } from "@/components/layout/PageHeader"
import { useAuth } from "@/hooks/useAuth"
import { TopList } from "@/components/dashboard/TopList"
import { UsageChart, zeroFill } from "@/components/dashboard/UsageChart"
import { Button } from "@/components/ui/Button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/Card"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/Select"
import { Skeleton } from "@/components/ui/Skeleton"
import { usageSummary, usageTimeseries, usageTotals } from "@/lib/api/usage"
import type { UsageInterval } from "@/lib/api/types"
import { errorMessage, formatNumber } from "@/lib/utils"

const HOUR = 3_600_000
const DAY = 24 * HOUR

const PRESETS: Record<string, { label: string; span: number; interval: UsageInterval }> = {
  "24h": { label: "最近 24 小时", span: DAY, interval: "hour" },
  "7d": { label: "最近 7 天", span: 7 * DAY, interval: "hour" },
  "30d": { label: "最近 30 天", span: 30 * DAY, interval: "day" },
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

export function DashboardPage() {
  const { isAdmin } = useAuth()
  const [preset, setPreset] = useState("7d")
  const [tick, setTick] = useState(() => Date.now())

  const { span, interval } = PRESETS[preset]
  const range = useMemo(() => {
    const end = new Date(tick)
    const start = new Date(tick - span)
    return { start: start.toISOString(), end: end.toISOString() }
  }, [tick, span])

  const summaryModel = useQuery({
    queryKey: ["usage", "summary", range, "model"],
    queryFn: () => usageSummary({ ...range, group_by: "model" }),
  })
  const summaryChannel = useQuery({
    queryKey: ["usage", "summary", range, "channel"],
    queryFn: () => usageSummary({ ...range, group_by: "channel" }),
  })
  const series = useQuery({
    queryKey: ["usage", "timeseries", range, interval],
    queryFn: () => usageTimeseries({ ...range, interval }),
  })
  const personal = useQuery({
    queryKey: ["usage", "totals", tick],
    queryFn: usageTotals,
  })

  const total = summaryModel.data?.total
  const points = useMemo(() => {
    if (!series.data) return []
    return zeroFill(
      series.data.items,
      interval,
      new Date(range.start),
      new Date(range.end),
    )
  }, [series.data, interval, range])

  return (
    <div>
      <PageHeader
        title="仪表盘"
        description="用量趋势与 Top 榜单"
        actions={
          <div className="flex items-center gap-2">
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

      <div className="space-y-4">
        <div>
          <p className="pb-2 text-sm font-medium text-muted-foreground">我的用量</p>
          {personal.isError ? (
            <p className="py-2 text-sm text-destructive">{errorMessage(personal.error)}</p>
          ) : (
            <div className="grid gap-4 sm:grid-cols-3">
              <StatCard
                label="近 24h 消耗 Token"
                value={
                  personal.data
                    ? formatNumber(
                        personal.data.last_24h.prompt_tokens +
                          personal.data.last_24h.completion_tokens,
                      )
                    : "—"
                }
                hint={
                  personal.data
                    ? `输入 ${formatNumber(personal.data.last_24h.prompt_tokens)} · 输出 ${formatNumber(personal.data.last_24h.completion_tokens)}`
                    : undefined
                }
              />
              <StatCard
                label="历史总 Token"
                value={
                  personal.data
                    ? formatNumber(
                        personal.data.all_time.prompt_tokens +
                          personal.data.all_time.completion_tokens,
                      )
                    : "—"
                }
                hint={
                  personal.data
                    ? `输入 ${formatNumber(personal.data.all_time.prompt_tokens)} · 输出 ${formatNumber(personal.data.all_time.completion_tokens)}`
                    : undefined
                }
              />
              <StatCard
                label="总请求计数"
                value={personal.data ? formatNumber(personal.data.all_time.requests) : "—"}
                hint={
                  personal.data
                    ? `近 24h ${formatNumber(personal.data.last_24h.requests)} 次 · 错误 ${formatNumber(personal.data.all_time.errors)} 次`
                    : undefined
                }
              />
            </div>
          )}
        </div>

        <p className="pt-2 text-sm font-medium text-muted-foreground">
          {isAdmin ? "全站用量" : "我的用量趋势"}
        </p>
        {summaryModel.isError ? (
          <p className="py-4 text-center text-sm text-destructive">
            {errorMessage(summaryModel.error)}
          </p>
        ) : (
          <div className="grid grid-cols-2 gap-4 lg:grid-cols-4">
            <StatCard
              label="请求数"
              value={total ? formatNumber(total.requests) : "—"}
            />
            <StatCard
              label="Token 总量"
              value={
                total ? formatNumber(total.prompt_tokens + total.completion_tokens) : "—"
              }
              hint={
                total
                  ? `输入 ${formatNumber(total.prompt_tokens)} · 输出 ${formatNumber(total.completion_tokens)}`
                  : undefined
              }
            />
            <StatCard
              label="错误数"
              value={total ? formatNumber(total.errors) : "—"}
            />
            <StatCard
              label="平均延迟"
              value={total ? `${Math.round(total.avg_latency_ms)} ms` : "—"}
            />
          </div>
        )}

        <Card>
          <CardHeader>
            <CardTitle className="text-base">请求趋势</CardTitle>
          </CardHeader>
          <CardContent>
            {series.isLoading ? (
              <Skeleton className="h-72 w-full" />
            ) : series.isError ? (
              <p className="py-6 text-center text-sm text-destructive">
                {errorMessage(series.error)}
              </p>
            ) : (
              <UsageChart points={points} interval={interval} />
            )}
          </CardContent>
        </Card>

        <div className="grid gap-4 lg:grid-cols-2">
          {summaryModel.isLoading ? (
            <Skeleton className="h-64 w-full" />
          ) : (
            <TopList title="Top 模型" items={summaryModel.data?.items ?? []} />
          )}
          {summaryChannel.isLoading ? (
            <Skeleton className="h-64 w-full" />
          ) : (
            <TopList title="Top 渠道" items={summaryChannel.data?.items ?? []} />
          )}
        </div>
      </div>
    </div>
  )
}
