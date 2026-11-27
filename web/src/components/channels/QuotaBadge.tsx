import { Badge } from "@/components/ui/Badge"
import { cn } from "@/lib/utils"
import type { QuotaSnapshot, QuotaState } from "@/lib/api/types"

const stateLabels: Record<QuotaState, string> = {
  ok: "正常",
  unsupported: "不支持",
  error: "查询失败",
  unknown: "未查询",
}

const stateClasses: Record<QuotaState, string> = {
  ok: "bg-emerald-100 text-emerald-700",
  unsupported: "bg-gray-100 text-gray-600",
  error: "bg-red-100 text-red-700",
  unknown: "bg-gray-100 text-gray-600",
}

const compactNumber = new Intl.NumberFormat("zh-CN", {
  notation: "compact",
  maximumFractionDigits: 1,
})

const unitLabels: Record<string, string> = {
  usd: "USD",
  cny: "CNY",
  requests: "次",
  tokens: "tokens",
}

function summaryValue(value: number, unit: string) {
  return `${compactNumber.format(value)} ${unitLabels[unit] ?? unit}`
}

function summary(snapshot: QuotaSnapshot) {
  if (snapshot.state !== "ok") return stateLabels[snapshot.state]
  const key = snapshot.items.find((entry) => entry.key === "key_balance")
  const account = snapshot.items.find(
    (entry) => entry.key === "account_balance" && entry.remaining !== undefined,
  )
  if (key?.remaining !== undefined) {
    return summaryValue(key.remaining, key.unit)
  }
  if (key?.unlimited && account) {
    return summaryValue(account.remaining!, account.unit)
  }
  const item = snapshot.items.find((entry) => entry.remaining !== undefined)
  if (item) return summaryValue(item.remaining!, item.unit)
  if (snapshot.items.some((entry) => entry.unlimited)) return "不限量"
  return "可查询"
}

export function QuotaBadge({
  quota,
  onClick,
}: {
  quota: QuotaSnapshot
  onClick?: () => void
}) {
  const badge = (
    <Badge
      variant="secondary"
      className={cn("font-normal", stateClasses[quota.state])}
      title={quota.stale ? "额度数据已过期，请刷新" : "查看额度详情"}
    >
      {summary(quota)}
      {quota.stale && " · 旧"}
    </Badge>
  )
  if (!onClick) return badge
  return (
    <button
      type="button"
      className="rounded-md focus-visible:ring-ring focus-visible:ring-2 focus-visible:outline-none"
      onClick={onClick}
      aria-label={`查看额度详情：${stateLabels[quota.state]}`}
    >
      {badge}
    </button>
  )
}
