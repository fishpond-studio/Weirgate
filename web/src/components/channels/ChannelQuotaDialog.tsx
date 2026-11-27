import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { AlertTriangle, RefreshCw } from "lucide-react"
import { toast } from "sonner"
import { QuotaBadge } from "@/components/channels/QuotaBadge"
import { Button } from "@/components/ui/Button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/Dialog"
import { getChannelQuota, refreshChannelQuota } from "@/lib/api/channels"
import type { Channel, QuotaItem, QuotaSnapshot, QuotaSource } from "@/lib/api/types"
import { errorMessage, formatDateTime } from "@/lib/utils"

const sourceLabels: Record<QuotaSource, string> = {
  openrouter_credits: "OpenRouter Credits",
  deepseek_balance: "DeepSeek 余额",
  moonshot_balance: "Moonshot 余额",
  newapi_balance: "new-api 额度",
  sub2api_balance: "sub2api 余额",
  response_headers: "上游响应头",
  custom: "自定义接口",
}

const windowLabels: Record<string, string> = {
  minute: "每分钟",
  hour: "每小时",
  day: "每日",
  week: "每周",
  month: "每月",
  year: "每年",
}

const unitLabels: Record<string, string> = {
  usd: "USD",
  cny: "CNY",
  requests: "次",
  tokens: "tokens",
  "%": "%",
  credits: "积分",
}

function formatValue(value: number) {
  return value.toLocaleString("zh-CN", { maximumFractionDigits: 6 })
}

function Metric({ label, value, unit }: { label: string; value?: number; unit?: string }) {
  if (value === undefined) return null
  return (
    <div className="rounded-md border p-3">
      <p className="text-xs text-muted-foreground">{label}</p>
      <p className="mt-1 font-medium tabular-nums">
        {formatValue(value)} <span className="text-xs text-muted-foreground">{unit}</span>
      </p>
    </div>
  )
}

function QuotaItemCard({ item }: { item: QuotaItem }) {
  const unit = unitLabels[item.unit] ?? item.unit.toUpperCase()
  return (
    <div className="space-y-3 rounded-lg border p-4">
      <div className="flex items-start justify-between gap-3">
        <div>
          <p className="font-medium">{item.label}</p>
          {item.scope && <p className="mt-0.5 text-xs text-muted-foreground">{item.scope}</p>}
          {item.plan_name && <p className="mt-0.5 text-xs font-medium text-primary">{item.plan_name}</p>}
          {item.extra && <p className="mt-1 text-xs text-muted-foreground">{item.extra}</p>}
        </div>
        {item.unlimited && (
          <span className="rounded-md bg-emerald-100 px-2 py-1 text-xs text-emerald-700">不限量</span>
        )}
      </div>
      {!item.unlimited && (
        <div className="grid grid-cols-3 gap-2">
          <Metric label="总额度" value={item.limit} unit={unit} />
          <Metric label="已使用" value={item.used} unit={unit} />
          <Metric label="剩余" value={item.remaining} unit={unit} />
        </div>
      )}
      {(item.window || item.reset_at) && (
        <div className="flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground">
          {item.window && <span>窗口：{windowLabels[item.window] ?? item.window}</span>}
          {item.reset_at && <span>重置：{formatDateTime(item.reset_at)}</span>}
        </div>
      )}
    </div>
  )
}

export function SnapshotDetails({ snapshot }: { snapshot: QuotaSnapshot }) {
  return (
    <div className="space-y-4">
      {snapshot.stale && (
        <div className="flex items-start gap-2 rounded-md border border-amber-300 bg-amber-50 p-3 text-sm text-amber-800">
          <AlertTriangle className="mt-0.5 size-4 shrink-0" />
          展示的是上次成功获取的额度，数据已超过 5 分钟。
        </div>
      )}
      {snapshot.state === "error" && (
        <div className="rounded-md border border-destructive/30 bg-destructive/5 p-3 text-sm">
          <p className="font-medium text-destructive">查询失败</p>
          <p className="mt-1 text-muted-foreground">{snapshot.error?.message ?? "请稍后重试"}</p>
          <p className="mt-1 text-xs text-muted-foreground">
            错误码：{snapshot.error?.code ?? "unknown"}
            {snapshot.error?.retry_after_seconds
              ? ` · ${snapshot.error.retry_after_seconds} 秒后重试`
              : ""}
          </p>
        </div>
      )}
      {snapshot.state === "unsupported" && (
        <p className="rounded-md border p-4 text-sm text-muted-foreground">
          上游未提供可识别的额度接口，或该渠道类型暂不支持额度查询。
        </p>
      )}
      {snapshot.state === "unknown" && (
        <p className="rounded-md border p-4 text-sm text-muted-foreground">
          尚未查询上游额度，点击下方按钮开始。
        </p>
      )}
      {snapshot.items.map((item) => (
        <QuotaItemCard key={item.key} item={item} />
      ))}
    </div>
  )
}

export function ChannelQuotaDialog({
  channel,
  open,
  onOpenChange,
}: {
  channel: Channel
  open: boolean
  onOpenChange: (open: boolean) => void
}) {
  const queryClient = useQueryClient()
  const quotaQuery = useQuery({
    queryKey: ["channel-quota", channel.id],
    queryFn: () => getChannelQuota(channel.id),
    initialData: channel.quota,
    enabled: open,
  })
  const refresh = useMutation({
    mutationFn: () => refreshChannelQuota(channel.id),
    onSuccess: (snapshot) => {
      queryClient.setQueryData(["channel-quota", channel.id], snapshot)
      void queryClient.invalidateQueries({ queryKey: ["channels"] })
      if (snapshot.state === "error") toast.error(snapshot.error?.message ?? "额度查询失败")
      else if (snapshot.state === "unsupported") toast.info("该渠道暂不支持额度查询")
      else toast.success("额度已更新")
    },
    onError: (err) => toast.error(errorMessage(err)),
  })
  const snapshot = quotaQuery.data ?? channel.quota

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-xl">
        <DialogHeader>
          <DialogTitle>上游额度 · {channel.name}</DialogTitle>
          <DialogDescription>仅展示上游既有余额或速率限制，不影响渠道调度。</DialogDescription>
        </DialogHeader>
        <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
          <QuotaBadge quota={snapshot} />
          {snapshot.source && <span>来源：{sourceLabels[snapshot.source] ?? snapshot.source}</span>}
          <span>查询时间：{formatDateTime(snapshot.checked_at)}</span>
          {snapshot.last_success_at && <span>上次成功：{formatDateTime(snapshot.last_success_at)}</span>}
        </div>
        {quotaQuery.isError ? (
          <p className="rounded-md border border-destructive/30 p-3 text-sm text-destructive">
            {errorMessage(quotaQuery.error)}
          </p>
        ) : (
          <SnapshotDetails snapshot={snapshot} />
        )}
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)}>
            关闭
          </Button>
          <Button disabled={refresh.isPending} onClick={() => refresh.mutate()}>
            <RefreshCw className={refresh.isPending ? "animate-spin" : undefined} />
            {refresh.isPending ? "查询中…" : "刷新额度"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
