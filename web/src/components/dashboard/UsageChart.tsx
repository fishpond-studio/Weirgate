import { useEffect, useRef } from "react"
import * as echarts from "echarts/core"
import { LineChart } from "echarts/charts"
import { GridComponent, LegendComponent, TooltipComponent } from "echarts/components"
import { CanvasRenderer } from "echarts/renderers"
import type { UsageBucket, UsageInterval } from "@/lib/api/types"

echarts.use([LineChart, GridComponent, LegendComponent, TooltipComponent, CanvasRenderer])

const EMPTY: Omit<UsageBucket, "bucket"> = {
  requests: 0,
  prompt_tokens: 0,
  completion_tokens: 0,
  cache_read_tokens: 0,
  cache_write_tokens: 0,
  errors: 0,
  avg_latency_ms: 0,
}

// 后端省略无数据的桶，前端按步长补零，避免曲线把空闲时段画成直线跨越。
export function zeroFill(
  points: UsageBucket[],
  interval: UsageInterval,
  start: Date,
  end: Date,
): UsageBucket[] {
  const step = interval === "hour" ? 3_600_000 : 86_400_000
  const byTime = new Map(points.map((p) => [new Date(p.bucket).getTime(), p]))
  const out: UsageBucket[] = []
  for (let t = Math.floor(start.getTime() / step) * step; t < end.getTime(); t += step) {
    out.push(byTime.get(t) ?? { bucket: new Date(t).toISOString(), ...EMPTY })
  }
  return out
}

function bucketLabel(iso: string, interval: UsageInterval): string {
  const d = new Date(iso)
  const mm = String(d.getMonth() + 1).padStart(2, "0")
  const dd = String(d.getDate()).padStart(2, "0")
  if (interval === "day") return `${mm}-${dd}`
  return `${mm}-${dd} ${String(d.getHours()).padStart(2, "0")}:00`
}

interface UsageChartProps {
  points: UsageBucket[]
  interval: UsageInterval
}

export function UsageChart({ points, interval }: UsageChartProps) {
  const containerRef = useRef<HTMLDivElement>(null)
  const chartRef = useRef<echarts.ECharts | null>(null)

  useEffect(() => {
    const el = containerRef.current
    if (!el) return
    const chart = echarts.init(el)
    chartRef.current = chart
    const observer = new ResizeObserver(() => chart.resize())
    observer.observe(el)
    return () => {
      observer.disconnect()
      chart.dispose()
      chartRef.current = null
    }
  }, [])

  useEffect(() => {
    chartRef.current?.setOption({
      grid: { left: 48, right: 16, top: 36, bottom: 28 },
      tooltip: { trigger: "axis" },
      legend: { data: ["请求数", "错误数"], top: 0 },
      xAxis: {
        type: "category",
        boundaryGap: false,
        data: points.map((p) => bucketLabel(p.bucket, interval)),
      },
      yAxis: { type: "value", minInterval: 1 },
      series: [
        {
          name: "请求数",
          type: "line",
          smooth: true,
          showSymbol: false,
          data: points.map((p) => p.requests),
          itemStyle: { color: "#3b82f6" },
          areaStyle: { opacity: 0.08 },
        },
        {
          name: "错误数",
          type: "line",
          smooth: true,
          showSymbol: false,
          data: points.map((p) => p.errors),
          itemStyle: { color: "#ef4444" },
        },
      ],
    })
  }, [points, interval])

  return <div ref={containerRef} className="h-72 w-full" />
}
