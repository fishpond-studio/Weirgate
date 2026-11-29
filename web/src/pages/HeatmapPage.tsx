import { useEffect, useMemo, useRef, useState } from "react"
import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query"
import { Check, ChevronDown, RefreshCw, Save } from "lucide-react"
import { toast } from "sonner"
import { PageHeader } from "@/components/layout/PageHeader"
import { Button } from "@/components/ui/Button"
import { Card, CardContent } from "@/components/ui/Card"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/DropdownMenu"
import { Input } from "@/components/ui/Input"
import { Label } from "@/components/ui/Label"
import { Skeleton } from "@/components/ui/Skeleton"
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/Tabs"
import { useAuth } from "@/hooks/useAuth"
import { updateSetting } from "@/lib/api/settings"
import type { User } from "@/lib/api/types"
import { usageHeatmap } from "@/lib/api/usage"
import { listUsers } from "@/lib/api/users"
import { cn, errorMessage, formatNumber } from "@/lib/utils"

const ROW_LABELS = ["周一", "", "周三", "", "周五", "", "周日"]
const CELL_CLASS = [
  "bg-muted/50",
  "bg-sky-500/25",
  "bg-sky-500/50",
  "bg-sky-500/75",
  "bg-sky-400",
]

// quartileLevelFn grades values like a calendar of contributions: the
// quartiles of the non-zero days set the shades, so one spike day cannot
// flatten every other day into the lightest shade. Sparse ranges fall back
// to a share of the busiest day.
function quartileLevelFn(values: number[]): (v: number) => number {
  const nz = values.filter((v) => v > 0).sort((a, b) => a - b)
  if (nz.length === 0) return () => 0
  if (nz.length < 8) {
    const most = nz[nz.length - 1]
    return (v) => (v <= 0 ? 0 : Math.min(4, Math.max(1, Math.ceil((4 * v) / most - 1e-9))))
  }
  const q = (p: number) => nz[Math.min(nz.length - 1, Math.floor(p * nz.length))]
  const [a, b, c, top] = [q(0.25), q(0.5), q(0.75), nz[nz.length - 1]]
  return (v) => (v <= 0 ? 0 : v >= top ? 4 : v <= a ? 1 : v <= b ? 2 : v <= c ? 3 : 4)
}

type Metric = "tokens" | "requests"

const SCOPE_BTN =
  "inline-flex h-[calc(100%-1px)] items-center justify-center gap-1.5 rounded-md border border-transparent px-2 py-1 text-sm font-medium whitespace-nowrap transition-[color,box-shadow]"
const SCOPE_BTN_ON = "bg-background text-foreground shadow-sm"

interface TipState {
  date: string
  x: number
  y: number
}

function utcDayKey(date: Date): string {
  const pad = (n: number) => String(n).padStart(2, "0")
  return `${date.getUTCFullYear()}-${pad(date.getUTCMonth() + 1)}-${pad(date.getUTCDate())}`
}

function addDays(date: Date, days: number): Date {
  const next = new Date(date)
  next.setUTCDate(next.getUTCDate() + days)
  return next
}

const USER_PAGE_SIZE = 100
// A sane ceiling so a bad `total` from the API cannot make the picker page
// forever; at the default page size of 100 this covers 20k users.
const MAX_USER_PAGES = 200

// UserListTooLargeError marks the deterministic page-cap failure: retrying
// cannot succeed, so the picker must not offer a retry action for it.
class UserListTooLargeError extends Error {}

async function loadAllUsers(): Promise<User[]> {
  const first = await listUsers({ page: 1, page_size: USER_PAGE_SIZE })
  // Page by the server's effective size; the requested one may be clamped.
  const pageSize = first.page_size || USER_PAGE_SIZE
  const pages = Math.ceil(first.total / pageSize)
  if (pages > MAX_USER_PAGES) {
    throw new UserListTooLargeError(`用户数量超出选择器上限（${first.total}）`)
  }
  const users = [...first.items]
  for (let page = 2; page <= pages; page += 1) {
    const res = await listUsers({ page, page_size: pageSize })
    if (res.items.length === 0) break
    users.push(...res.items)
  }
  return users
}

export function HeatmapPage() {
  const { isAdmin } = useAuth()
  const queryClient = useQueryClient()
  const [metric, setMetric] = useState<Metric>("tokens")
  const [scope, setScope] = useState(0)
  const [hover, setHover] = useState<TipState | null>(null)
  const [pinned, setPinned] = useState<TipState | null>(null)
  const [thresholdMode, setThresholdMode] = useState<"auto" | "manual">("auto")
  const [thresholdValue, setThresholdValue] = useState("1000")
  const [oldestMonth, setOldestMonth] = useState("")
  const [saving, setSaving] = useState(false)
  const initialized = useRef(false)
  const gridRef = useRef<HTMLDivElement>(null)

  const heatmap = useQuery({
    queryKey: ["usage", "heatmap", metric, scope],
    queryFn: () => usageHeatmap({ metric, user_id: scope || undefined }),
    placeholderData: keepPreviousData,
  })
  const users = useQuery({
    queryKey: ["users", "heatmap-scope"],
    queryFn: loadAllUsers,
    enabled: isAdmin,
    // The scope picker is a convenience; avoid re-paging every mount.
    staleTime: 5 * 60_000,
  })

  const data = heatmap.data
  const scopeUser = users.data?.find((u) => u.id === scope)
  useEffect(() => {
    if (!data || initialized.current) return
    initialized.current = true
    setThresholdMode(data.threshold.mode)
    setThresholdValue(String(data.threshold.value))
    setOldestMonth(data.oldest_month)
  }, [data])

  const dayMap = useMemo(() => {
    const map = new Map<string, { requests: number; tokens: number }>()
    for (const item of data?.items ?? []) map.set(item.date, item)
    return map
  }, [data])

  const weeks = useMemo(() => {
    if (!data) return []
    const start = new Date(data.range.start)
    const end = new Date(data.range.end)
    const out: { start: Date; label: string }[] = []
    for (let d = addDays(start, -((start.getUTCDay() + 6) % 7)); d <= end; d = addDays(d, 7)) {
      let label = ""
      for (let i = 0; i < 7; i++) {
        const day = addDays(d, i)
        if (day.getUTCDate() === 1) label = `${day.getUTCMonth() + 1}月`
      }
      out.push({ start: d, label })
    }
    if (out.length > 0 && out[0].label === "") {
      out[0].label = `${out[0].start.getUTCMonth() + 1}月`
    }
    return out
  }, [data])

  const rangeKeys = useMemo(() => {
    if (!data) return null
    return {
      start: utcDayKey(new Date(data.range.start)),
      end: utcDayKey(new Date(data.range.end)),
    }
  }, [data])
  const levelOf = useMemo(() => {
    if (!data) return () => 0
    if (data.threshold.mode === "manual") {
      const cap = data.threshold.value > 0 ? Number(data.threshold.value) : 1
      return (v: number) =>
        v <= 0 ? 0 : Math.min(4, Math.max(1, Math.ceil((4 * v) / cap - 1e-9)))
    }
    return quartileLevelFn(
      (data.items ?? []).map((i) => (metric === "tokens" ? i.tokens : i.requests)),
    )
  }, [data, metric])

  const placeTip = (date: string, el: HTMLElement): TipState | null => {
    const grid = gridRef.current
    if (!grid) return null
    const cell = el.getBoundingClientRect()
    const box = grid.getBoundingClientRect()
    const x = Math.min(Math.max(cell.left - box.left + cell.width / 2, 80), grid.clientWidth - 80)
    return { date, x, y: cell.top - box.top }
  }

  const tip = hover ?? pinned
  const tipDay = tip ? dayMap.get(tip.date) : undefined
  const tipValue = tipDay ? (metric === "tokens" ? tipDay.tokens : tipDay.requests) : 0
  const metricLabel = metric === "tokens" ? "Token 用量" : "请求次数"

  const dirty =
    data !== undefined &&
    (thresholdMode !== data.threshold.mode ||
      thresholdValue !== String(data.threshold.value) ||
      oldestMonth !== data.oldest_month)

  const saveSettings = async () => {
    if (!data) return
    const value = Number(thresholdValue)
    if (!Number.isInteger(value) || value < 1) {
      toast.error("手动阈值须为大于零的整数")
      return
    }
    setSaving(true)
    try {
      if (thresholdMode !== data.threshold.mode) {
        await updateSetting("heatmap.threshold_mode", thresholdMode)
      }
      if (value !== data.threshold.value) {
        await updateSetting("heatmap.threshold_value", value)
      }
      if (oldestMonth !== data.oldest_month) {
        await updateSetting("heatmap.oldest_month", oldestMonth)
      }
      toast.success("热力图设置已保存")
      await queryClient.invalidateQueries({ queryKey: ["usage", "heatmap"] })
    } catch (err) {
      toast.error(errorMessage(err))
    } finally {
      setSaving(false)
    }
  }

  return (
    <div>
      <PageHeader
        title="用量热力图"
        description={isAdmin ? "全站或指定用户的每日用量分布" : "当前用户的每日用量分布"}
        actions={
          <Button variant="outline" onClick={() => void heatmap.refetch()}>
            <RefreshCw /> 刷新
          </Button>
        }
      />

      <Card>
        <CardContent className="space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <Tabs value={metric} onValueChange={(v) => setMetric(v as Metric)}>
              <TabsList>
                <TabsTrigger value="tokens">Token</TabsTrigger>
                <TabsTrigger value="requests">请求次数</TabsTrigger>
              </TabsList>
            </Tabs>
            {isAdmin && (
              <div className="bg-muted text-muted-foreground inline-flex h-9 w-fit items-center justify-center rounded-lg p-[3px]">
                <button
                  type="button"
                  onClick={() => setScope(0)}
                  className={cn(SCOPE_BTN, scope === 0 && SCOPE_BTN_ON)}
                >
                  全站汇总
                </button>
                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <button
                      type="button"
                      className={cn(SCOPE_BTN, scope !== 0 && SCOPE_BTN_ON)}
                    >
                      {scopeUser ? scopeUser.name : scope !== 0 ? `用户 ${scope}` : "指定用户"}
                      <ChevronDown className="size-3.5" />
                    </button>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent align="start" className="max-h-72 overflow-y-auto">
                    {users.isLoading ? (
                      <div className="px-2 py-1.5 text-xs text-muted-foreground">
                        正在加载用户…
                      </div>
                    ) : users.isError ? (
                      <>
                        <div className="text-destructive max-w-64 px-2 py-1.5 text-xs">
                          {errorMessage(users.error)}
                        </div>
                        {!(users.error instanceof UserListTooLargeError) && (
                          <DropdownMenuItem
                            onSelect={(e) => {
                              // Keep the menu open so the retry is visibly re-loading.
                              e.preventDefault()
                              void users.refetch()
                            }}
                          >
                            点击重试
                          </DropdownMenuItem>
                        )}
                      </>
                    ) : users.data && users.data.length > 0 ? (
                      users.data.map((u) => (
                        <DropdownMenuItem key={u.id} onSelect={() => setScope(u.id)}>
                          {u.name}
                          {scope === u.id && <Check className="size-3.5" />}
                        </DropdownMenuItem>
                      ))
                    ) : (
                      <div className="px-2 py-1.5 text-xs text-muted-foreground">
                        暂无可选用户
                      </div>
                    )}
                  </DropdownMenuContent>
                </DropdownMenu>
              </div>
            )}
          </div>

          {isAdmin && data && (
            <div className="flex flex-wrap items-end gap-3 rounded-md border p-3">
              <div className="space-y-1">
                <Label className="text-xs">色阶阈值</Label>
                <Tabs
                  value={thresholdMode}
                  onValueChange={(v) => setThresholdMode(v as "auto" | "manual")}
                >
                  <TabsList>
                    <TabsTrigger value="auto">自动</TabsTrigger>
                    <TabsTrigger value="manual">手动</TabsTrigger>
                  </TabsList>
                </Tabs>
              </div>
              {thresholdMode === "manual" && (
                <div className="space-y-1">
                  <Label className="text-xs">阈值</Label>
                  <Input
                    type="number"
                    min={1}
                    className="w-36"
                    value={thresholdValue}
                    onChange={(e) => setThresholdValue(e.target.value)}
                  />
                </div>
              )}
              <div className="space-y-1">
                <Label className="text-xs">最早可见月份</Label>
                <Input
                  type="month"
                  className="w-40"
                  value={oldestMonth}
                  onChange={(e) => setOldestMonth(e.target.value)}
                />
              </div>
              <Button onClick={() => void saveSettings()} disabled={!dirty || saving}>
                <Save /> 保存设置
              </Button>
              <p className="text-xs text-muted-foreground">
                「最早可见月份」留空时默认展示近六个月；手动模式下，阈值为最亮色对应的用量值。
              </p>
            </div>
          )}

          {heatmap.isLoading ? (
            <div className="space-y-2">
              {Array.from({ length: 7 }, (_, i) => (
                <Skeleton key={i} className="h-4 w-full" />
              ))}
            </div>
          ) : heatmap.isError ? (
            <p className="py-6 text-center text-sm text-destructive">
              {errorMessage(heatmap.error)}
            </p>
          ) : (
            <div ref={gridRef} className="relative">
              {tip && (
                <div
                  className="pointer-events-none absolute z-10 -translate-x-1/2 -translate-y-full whitespace-nowrap rounded-md border bg-popover px-2 py-1 text-xs text-popover-foreground shadow-md"
                  style={{ left: tip.x, top: tip.y - 6 }}
                >
                  {tip.date} · {metricLabel} {formatNumber(tipValue)}
                </div>
              )}
              <div className="overflow-x-auto pb-1">
                <div className="flex gap-[3px]">
                  <div className="flex flex-col gap-[3px] pr-1">
                    <span className="h-4" />
                    {ROW_LABELS.map((label, i) => (
                      <span
                        key={i}
                        className="flex h-3 items-center text-[10px] text-muted-foreground"
                      >
                        {label}
                      </span>
                    ))}
                  </div>
                  {weeks.map((week) => (
                    <div key={week.start.toISOString()} className="flex flex-col gap-[3px]">
                      <span className="h-4 text-[10px] text-muted-foreground">{week.label}</span>
                      {Array.from({ length: 7 }, (_, row) => {
                        const day = addDays(week.start, row)
                        const key = utcDayKey(day)
                        const entry = dayMap.get(key)
                        // Rely on the server range rather than the client clock:
                        // a lagging local clock would otherwise disable "today".
                        const inactive =
                          !rangeKeys || key < rangeKeys.start || key > rangeKeys.end
                        const value = entry
                          ? metric === "tokens"
                            ? entry.tokens
                            : entry.requests
                          : 0
                        return (
                          <button
                            key={key}
                            type="button"
                            disabled={inactive}
                            aria-label={`${key} ${metricLabel} ${formatNumber(value)}`}
                            className={cn(
                              "size-3 rounded-[3px]",
                              inactive ? "bg-transparent" : CELL_CLASS[levelOf(value)],
                              !inactive && "hover:ring-1 hover:ring-foreground/40",
                              pinned?.date === key && "ring-1 ring-foreground",
                            )}
                            onMouseEnter={(e) => {
                              if (inactive) return
                              const next = placeTip(key, e.currentTarget)
                              if (next) setHover(next)
                            }}
                            onMouseLeave={() => setHover(null)}
                            onClick={(e) => {
                              if (inactive) return
                              const next = placeTip(key, e.currentTarget)
                              setPinned((prev) =>
                                prev?.date === key || !next ? null : next,
                              )
                            }}
                          />
                        )
                      })}
                    </div>
                  ))}
                </div>
              </div>
            </div>
          )}

          <div className="flex items-center gap-1 text-xs text-muted-foreground">
            少
            {CELL_CLASS.map((cell, i) => (
              <span key={i} className={cn("size-3 rounded-[3px]", cell)} />
            ))}
            多
            {data &&
              (data.threshold.mode === "manual" ? (
                <span className="ml-2">
                  手动模式：最亮色对应 {formatNumber(Number(data.threshold.value))} {metricLabel}
                </span>
              ) : (
                <span className="ml-2">自动模式：按非零日四分位数划分色阶</span>
              ))}
          </div>
        </CardContent>
      </Card>
    </div>
  )
}
