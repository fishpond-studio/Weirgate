import { useState, type ReactNode } from "react"
import { Plus, Trash2 } from "lucide-react"
import { Button } from "@/components/ui/Button"
import { Input } from "@/components/ui/Input"
import { Label } from "@/components/ui/Label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/Select"
import { cn } from "@/lib/utils"
import {
  timeWindowSchema,
  usagePercentSchema,
  concurrencySchema,
  contextLimitSchema,
  cooldownSchema,
  rejectSchema,
  dayLabels,
  formatZodError,
  type TimeWindowConfig,
  type UsagePercentConfig,
  type ConcurrencyConfig,
  type ContextLimitConfig,
  type CooldownConfig,
  type RejectConfig,
} from "@/lib/ruleSchemas"

export interface RuleFormProps {
  initial?: unknown
  pending: boolean
  onSave: (config: unknown) => void
}

function Field({ label, hint, children }: { label: string; hint?: string; children: ReactNode }) {
  return (
    <div className="space-y-1.5">
      <Label>{label}</Label>
      {children}
      {hint && <p className="text-xs text-muted-foreground">{hint}</p>}
    </div>
  )
}

function FormShell({
  errors,
  pending,
  onSubmit,
  children,
}: {
  errors: string[]
  pending: boolean
  onSubmit: () => void
  children: ReactNode
}) {
  return (
    <form
      className="space-y-4"
      onSubmit={(e) => {
        e.preventDefault()
        onSubmit()
      }}
    >
      {children}
      {errors.length > 0 && (
        <ul className="rounded-md border border-destructive/40 bg-destructive/5 p-3 text-xs text-destructive">
          {errors.map((msg) => (
            <li key={msg}>{msg}</li>
          ))}
        </ul>
      )}
      <div className="flex justify-end">
        <Button type="submit" disabled={pending}>
          {pending ? "保存中…" : "保存"}
        </Button>
      </div>
    </form>
  )
}

function num(s: string): number {
  return s.trim() === "" ? Number.NaN : Number(s)
}

function asConfig<T>(initial: unknown): Partial<T> {
  return typeof initial === "object" && initial !== null ? (initial as Partial<T>) : {}
}

const DAYS = ["mon", "tue", "wed", "thu", "fri", "sat", "sun"] as const

export function TimeWindowForm({ initial, pending, onSave }: RuleFormProps) {
  const cfg = asConfig<TimeWindowConfig>(initial)
  const [windows, setWindows] = useState(
    cfg.windows?.map((w) => ({ days: w.days ?? [], start: w.start ?? "", end: w.end ?? "" })) ?? [
      { days: [] as string[], start: "00:00", end: "06:00" },
    ],
  )
  const [timezone, setTimezone] = useState(cfg.timezone ?? "Asia/Shanghai")
  const [action, setAction] = useState<string>(cfg.action ?? "skip")
  const [errors, setErrors] = useState<string[]>([])

  const patch = (i: number, p: Partial<(typeof windows)[number]>) =>
    setWindows((ws) => ws.map((w, j) => (j === i ? { ...w, ...p } : w)))

  return (
    <FormShell
      errors={errors}
      pending={pending}
      onSubmit={() => {
        const result = timeWindowSchema.safeParse({ windows, timezone, action })
        if (!result.success) return setErrors(formatZodError(result.error))
        onSave(result.data)
      }}
    >
      <div className="space-y-3">
        <Label>时间窗（可跨天；days 为空表示每天）</Label>
        {windows.map((w, i) => (
          <div key={i} className="space-y-2 rounded-md border p-3">
            <div className="flex flex-wrap gap-1">
              {DAYS.map((d) => (
                <button
                  key={d}
                  type="button"
                  className={cn(
                    "rounded-md border px-2 py-1 text-xs",
                    w.days.includes(d)
                      ? "border-primary bg-primary text-primary-foreground"
                      : "hover:bg-accent",
                  )}
                  onClick={() =>
                    patch(i, {
                      days: w.days.includes(d) ? w.days.filter((x) => x !== d) : [...w.days, d],
                    })
                  }
                >
                  {dayLabels[d]}
                </button>
              ))}
            </div>
            <div className="flex items-center gap-2">
              <Input
                className="w-28"
                placeholder="HH:MM"
                value={w.start}
                onChange={(e) => patch(i, { start: e.target.value })}
              />
              <span className="text-sm text-muted-foreground">至</span>
              <Input
                className="w-28"
                placeholder="HH:MM"
                value={w.end}
                onChange={(e) => patch(i, { end: e.target.value })}
              />
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="ml-auto text-destructive"
                disabled={windows.length <= 1}
                onClick={() => setWindows((ws) => ws.filter((_, j) => j !== i))}
              >
                <Trash2 />
              </Button>
            </div>
          </div>
        ))}
        <Button
          type="button"
          variant="outline"
          size="sm"
          onClick={() => setWindows((ws) => [...ws, { days: [], start: "00:00", end: "06:00" }])}
        >
          <Plus /> 添加时间窗
        </Button>
      </div>
      <Field label="时区">
        <Input value={timezone} onChange={(e) => setTimezone(e.target.value)} />
      </Field>
      <Field label="命中动作">
        <Select value={action} onValueChange={setAction}>
          <SelectTrigger>
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="skip">跳过（尝试下一渠道）</SelectItem>
            <SelectItem value="reject">拒绝（返回错误）</SelectItem>
          </SelectContent>
        </Select>
      </Field>
    </FormShell>
  )
}

export function UsagePercentForm({ initial, pending, onSave }: RuleFormProps) {
  const cfg = asConfig<UsagePercentConfig>(initial)
  const [basis, setBasis] = useState<string>(cfg.basis ?? "channel_total")
  const [period, setPeriod] = useState<string>(cfg.period ?? "day")
  const [metric, setMetric] = useState<string>(cfg.metric ?? "tokens")
  const [timezone, setTimezone] = useState(cfg.timezone ?? "Asia/Shanghai")
  const [threshold, setThreshold] = useState(String(cfg.threshold_percent ?? 80))
  const [baseline, setBaseline] = useState(String(cfg.baseline ?? 0))
  const [errors, setErrors] = useState<string[]>([])

  return (
    <FormShell
      errors={errors}
      pending={pending}
      onSubmit={() => {
        const result = usagePercentSchema.safeParse({
          basis,
          period,
          metric,
          timezone,
          threshold_percent: num(threshold),
          baseline: num(baseline),
          action: "skip",
        })
        if (!result.success) return setErrors(formatZodError(result.error))
        onSave(result.data)
      }}
    >
      <Field label="统计口径">
        <Select value={basis} onValueChange={setBasis}>
          <SelectTrigger>
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="channel_total">渠道总量</SelectItem>
            <SelectItem value="channel_model">渠道 × 模型</SelectItem>
            <SelectItem value="custom">自定义基线</SelectItem>
          </SelectContent>
        </Select>
      </Field>
      <div className="grid grid-cols-2 gap-3">
        <Field label="周期">
          <Select value={period} onValueChange={setPeriod}>
            <SelectTrigger>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="day">日</SelectItem>
              <SelectItem value="week">周</SelectItem>
              <SelectItem value="month">月</SelectItem>
            </SelectContent>
          </Select>
        </Field>
        <Field label="指标">
          <Select value={metric} onValueChange={setMetric}>
            <SelectTrigger>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="tokens">Tokens</SelectItem>
              <SelectItem value="requests">请求数</SelectItem>
            </SelectContent>
          </Select>
        </Field>
      </div>
      <div className="grid grid-cols-2 gap-3">
        <Field label="阈值（%）">
          <Input type="number" value={threshold} onChange={(e) => setThreshold(e.target.value)} />
        </Field>
        {basis === "custom" && (
          <Field label="基线">
            <Input type="number" value={baseline} onChange={(e) => setBaseline(e.target.value)} />
          </Field>
        )}
      </div>
      <Field label="时区">
        <Input value={timezone} onChange={(e) => setTimezone(e.target.value)} />
      </Field>
      <p className="text-xs text-muted-foreground">达到阈值后跳过该渠道（action=skip）。</p>
    </FormShell>
  )
}

export function ConcurrencyForm({ initial, pending, onSave }: RuleFormProps) {
  const cfg = asConfig<ConcurrencyConfig>(initial)
  const [limit, setLimit] = useState(String(cfg.limit ?? 10))
  const [action, setAction] = useState<string>(cfg.action ?? "queue")
  const [queueTimeout, setQueueTimeout] = useState(String(cfg.queue_timeout_seconds ?? 30))
  const [errors, setErrors] = useState<string[]>([])

  return (
    <FormShell
      errors={errors}
      pending={pending}
      onSubmit={() => {
        const result = concurrencySchema.safeParse({
          limit: num(limit),
          action,
          queue_timeout_seconds: num(queueTimeout),
        })
        if (!result.success) return setErrors(formatZodError(result.error))
        onSave(result.data)
      }}
    >
      <Field label="并发上限" hint="同渠道多条并发规则取最小值。">
        <Input type="number" value={limit} onChange={(e) => setLimit(e.target.value)} />
      </Field>
      <Field label="超限动作">
        <Select value={action} onValueChange={setAction}>
          <SelectTrigger>
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="queue">排队等待</SelectItem>
            <SelectItem value="reject">直接拒绝</SelectItem>
          </SelectContent>
        </Select>
      </Field>
      {action === "queue" && (
        <Field label="排队超时（秒）">
          <Input type="number" value={queueTimeout} onChange={(e) => setQueueTimeout(e.target.value)} />
        </Field>
      )}
    </FormShell>
  )
}

export function ContextLimitForm({ initial, pending, onSave }: RuleFormProps) {
  const cfg = asConfig<ContextLimitConfig>(initial)
  const [maxContext, setMaxContext] = useState(String(cfg.max_context_tokens ?? 32768))
  const [maxOutput, setMaxOutput] = useState(String(cfg.max_output_tokens ?? 4096))
  const [errors, setErrors] = useState<string[]>([])

  return (
    <FormShell
      errors={errors}
      pending={pending}
      onSubmit={() => {
        const result = contextLimitSchema.safeParse({
          max_context_tokens: num(maxContext),
          max_output_tokens: num(maxOutput),
        })
        if (!result.success) return setErrors(formatZodError(result.error))
        onSave(result.data)
      }}
    >
      <Field label="最大上下文 tokens" hint="超限返回 400 context_limit_exceeded。">
        <Input type="number" value={maxContext} onChange={(e) => setMaxContext(e.target.value)} />
      </Field>
      <Field label="最大输出 tokens（0 表示不限制）">
        <Input type="number" value={maxOutput} onChange={(e) => setMaxOutput(e.target.value)} />
      </Field>
    </FormShell>
  )
}

export function CooldownForm({ initial, pending, onSave }: RuleFormProps) {
  const cfg = asConfig<CooldownConfig>(initial)
  const [consecutive, setConsecutive] = useState(String(cfg.consecutive_failures ?? 5))
  const [failureRate, setFailureRate] = useState(String(cfg.failure_rate ?? 0))
  const [minRequests, setMinRequests] = useState(String(cfg.min_requests ?? 0))
  const [windowSeconds, setWindowSeconds] = useState(String(cfg.window_seconds ?? 60))
  const [cooldownSeconds, setCooldownSeconds] = useState(String(cfg.cooldown_seconds ?? 60))
  const [maxCooldown, setMaxCooldown] = useState(String(cfg.max_cooldown_seconds ?? 0))
  const [errors, setErrors] = useState<string[]>([])

  return (
    <FormShell
      errors={errors}
      pending={pending}
      onSubmit={() => {
        const result = cooldownSchema.safeParse({
          consecutive_failures: num(consecutive),
          failure_rate: num(failureRate),
          min_requests: num(minRequests),
          window_seconds: num(windowSeconds),
          cooldown_seconds: num(cooldownSeconds),
          max_cooldown_seconds: num(maxCooldown),
        })
        if (!result.success) return setErrors(formatZodError(result.error))
        onSave(result.data)
      }}
    >
      <div className="grid grid-cols-2 gap-3">
        <Field label="连续失败次数">
          <Input type="number" value={consecutive} onChange={(e) => setConsecutive(e.target.value)} />
        </Field>
        <Field label="失败率（0–1）">
          <Input
            type="number"
            step="0.01"
            value={failureRate}
            onChange={(e) => setFailureRate(e.target.value)}
          />
        </Field>
        <Field label="失败率最少请求数">
          <Input type="number" value={minRequests} onChange={(e) => setMinRequests(e.target.value)} />
        </Field>
        <Field label="统计窗口（秒）">
          <Input type="number" value={windowSeconds} onChange={(e) => setWindowSeconds(e.target.value)} />
        </Field>
        <Field label="冷却时长（秒）">
          <Input
            type="number"
            value={cooldownSeconds}
            onChange={(e) => setCooldownSeconds(e.target.value)}
          />
        </Field>
        <Field label="最大冷却（秒，0 表示不递增）">
          <Input type="number" value={maxCooldown} onChange={(e) => setMaxCooldown(e.target.value)} />
        </Field>
      </div>
      <p className="text-xs text-muted-foreground">
        连续失败与失败率至少配置一项；客户端断开不计入失败。
      </p>
    </FormShell>
  )
}

export function RejectForm({ initial, pending, onSave }: RuleFormProps) {
  const cfg = asConfig<RejectConfig>(initial)
  const [statusCode, setStatusCode] = useState(String(cfg.status_code ?? 429))
  const [message, setMessage] = useState(cfg.message ?? "")
  const [until, setUntil] = useState(cfg.until ?? "")
  const [errors, setErrors] = useState<string[]>([])

  return (
    <FormShell
      errors={errors}
      pending={pending}
      onSubmit={() => {
        const result = rejectSchema.safeParse({
          status_code: num(statusCode),
          message,
          until,
        })
        if (!result.success) return setErrors(formatZodError(result.error))
        onSave(result.data)
      }}
    >
      <Field label="HTTP 状态码（400–599）">
        <Input type="number" value={statusCode} onChange={(e) => setStatusCode(e.target.value)} />
      </Field>
      <Field label="错误消息">
        <Input value={message} onChange={(e) => setMessage(e.target.value)} />
      </Field>
      <Field label="截止时间（RFC3339，留空表示永久）">
        <Input
          placeholder="2026-12-01T00:00:00+08:00"
          value={until}
          onChange={(e) => setUntil(e.target.value)}
        />
      </Field>
    </FormShell>
  )
}
