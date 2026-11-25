import { useQuery } from "@tanstack/react-query"
import { RefreshCw } from "lucide-react"
import { PageHeader } from "@/components/layout/PageHeader"
import { Badge } from "@/components/ui/Badge"
import { Button } from "@/components/ui/Button"
import { Card, CardContent } from "@/components/ui/Card"
import { Skeleton } from "@/components/ui/Skeleton"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/Table"
import { modelStats } from "@/lib/api/models"
import type { ModelStat } from "@/lib/api/types"
import { errorMessage, formatNumber } from "@/lib/utils"

function StatusBadge({ stat }: { stat: ModelStat }) {
  if (stat.requests === 0 || stat.success_rate === null) {
    return <Badge variant="outline">无数据</Badge>
  }
  if (stat.success_rate >= 0.99) {
    return <Badge variant="secondary">正常</Badge>
  }
  if (stat.success_rate >= 0.95) {
    return (
      <Badge variant="outline" className="border-amber-500/50 text-amber-600">
        降级
      </Badge>
    )
  }
  return <Badge variant="destructive">异常</Badge>
}

function percent(v: number | null): string {
  return v === null ? "—" : `${(v * 100).toFixed(1)}%`
}

export function ModelsPage() {
  const stats = useQuery({
    queryKey: ["model-stats"],
    queryFn: modelStats,
    refetchInterval: 60_000,
  })

  return (
    <div>
      <PageHeader
        title="可用模型"
        description="近 12 小时上游模型状态：成功率、延迟与输出吞吐"
        actions={
          <Button
            variant="outline"
            size="sm"
            onClick={() => void stats.refetch()}
            disabled={stats.isFetching}
          >
            <RefreshCw /> 刷新
          </Button>
        }
      />

      <Card>
        <CardContent>
          {stats.isLoading ? (
            <div className="space-y-2">
              {Array.from({ length: 4 }, (_, i) => (
                <Skeleton key={i} className="h-10 w-full" />
              ))}
            </div>
          ) : stats.isError ? (
            <p className="py-6 text-center text-sm text-destructive">
              {errorMessage(stats.error)}
            </p>
          ) : stats.data?.items.length === 0 ? (
            <p className="py-10 text-center text-sm text-muted-foreground">
              暂无可用模型，请先由管理员配置渠道
            </p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>模型</TableHead>
                  <TableHead>状态</TableHead>
                  <TableHead>成功率（12h）</TableHead>
                  <TableHead>平均延迟</TableHead>
                  <TableHead>吞吐</TableHead>
                  <TableHead>请求数</TableHead>
                  <TableHead>错误数</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {stats.data?.items.map((s) => (
                  <TableRow key={s.model}>
                    <TableCell className="font-mono text-sm font-medium">{s.model}</TableCell>
                    <TableCell>
                      <StatusBadge stat={s} />
                    </TableCell>
                    <TableCell>{percent(s.success_rate)}</TableCell>
                    <TableCell>
                      {s.avg_latency_ms === null ? "—" : `${Math.round(s.avg_latency_ms)} ms`}
                    </TableCell>
                    <TableCell>
                      {s.throughput_tps === null ? "—" : `${s.throughput_tps.toFixed(1)} t/s`}
                    </TableCell>
                    <TableCell>{formatNumber(s.requests)}</TableCell>
                    <TableCell className={s.errors > 0 ? "text-destructive" : ""}>
                      {formatNumber(s.errors)}
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
          <p className="pt-3 text-xs text-muted-foreground">
            吞吐 = 输出 Token 数 ÷ 请求总耗时；状态阈值：成功率 ≥99% 正常，≥95% 降级，&lt;95% 异常。
          </p>
        </CardContent>
      </Card>
    </div>
  )
}
