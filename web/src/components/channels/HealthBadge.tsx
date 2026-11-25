import { Badge } from "@/components/ui/Badge"
import { cn } from "@/lib/utils"
import type { ChannelHealth } from "@/lib/api/types"

const healthLabels: Record<ChannelHealth, string> = {
  ok: "正常",
  degraded: "降级",
  down: "不可用",
  unknown: "未知",
}

const healthClasses: Record<ChannelHealth, string> = {
  ok: "bg-emerald-100 text-emerald-700",
  degraded: "bg-amber-100 text-amber-700",
  down: "bg-red-100 text-red-700",
  unknown: "bg-gray-100 text-gray-600",
}

export function HealthBadge({ health }: { health: ChannelHealth }) {
  return (
    <Badge variant="secondary" className={cn("font-normal", healthClasses[health])}>
      {healthLabels[health]}
    </Badge>
  )
}
