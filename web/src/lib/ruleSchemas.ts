import { z } from "zod"
import type { RuleType } from "@/lib/api/types"

export const ruleTypeLabels: Record<RuleType, string> = {
  time_window: "时间窗",
  usage_percent: "用量百分比",
  concurrency: "并发限制",
  context_limit: "上下文限制",
  cooldown: "熔断冷却",
  reject: "直接拒绝",
}

export const ruleTypeDescriptions: Record<RuleType, string> = {
  time_window: "仅在指定时间窗内跳过或拒绝该渠道",
  usage_percent: "周期用量达到基线百分比后跳过渠道",
  concurrency: "限制渠道并发请求数，超限排队或拒绝",
  context_limit: "限制上下文与输出 token 上限",
  cooldown: "连续失败或失败率超阈值后冷却渠道",
  reject: "对命中请求直接返回指定错误",
}

const clock = z.string().regex(/^([01][0-9]|2[0-3]):[0-5][0-9]$/, "须为 HH:MM 格式")

const timezone = z.string().refine((tz) => {
  try {
    new Intl.DateTimeFormat("en-US", { timeZone: tz })
    return true
  } catch {
    return false
  }
}, "未知时区")

const rfc3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$/

export const timeWindowSchema = z.object({
  windows: z
    .array(
      z.object({
        days: z.array(z.enum(["mon", "tue", "wed", "thu", "fri", "sat", "sun"])),
        start: clock,
        end: clock,
      }),
    )
    .min(1, "至少需要一个时间窗"),
  timezone,
  action: z.enum(["skip", "reject"]),
})

export const usagePercentSchema = z
  .object({
    basis: z.enum(["channel_total", "channel_model", "custom"]),
    period: z.enum(["day", "week", "month"]),
    metric: z.enum(["tokens", "requests"]),
    timezone,
    threshold_percent: z.number().min(1, "须在 1–100 之间").max(100, "须在 1–100 之间"),
    baseline: z.number().int().min(0),
    action: z.literal("skip"),
  })
  .refine((v) => v.basis !== "custom" || v.baseline > 0, {
    message: "basis 为 custom 时 baseline 必须为正整数",
    path: ["baseline"],
  })

export const concurrencySchema = z.object({
  limit: z.number().int().positive("必须为正整数"),
  action: z.enum(["queue", "reject"]),
  queue_timeout_seconds: z.number().int().min(0, "不能为负"),
})

export const contextLimitSchema = z.object({
  max_context_tokens: z.number().int().positive("必须为正整数"),
  max_output_tokens: z.number().int().min(0, "不能为负"),
})

export const cooldownSchema = z
  .object({
    consecutive_failures: z.number().int().min(0),
    failure_rate: z.number().min(0).max(1, "须在 0–1 之间"),
    min_requests: z.number().int().min(0),
    window_seconds: z.number().int().positive("必须为正整数"),
    cooldown_seconds: z.number().int().positive("必须为正整数"),
    max_cooldown_seconds: z.number().int().min(0),
  })
  .refine((v) => v.consecutive_failures > 0 || v.failure_rate > 0, {
    message: "consecutive_failures 与 failure_rate 至少一项大于 0",
    path: ["consecutive_failures"],
  })
  .refine((v) => v.max_cooldown_seconds === 0 || v.max_cooldown_seconds >= v.cooldown_seconds, {
    message: "不能小于 cooldown_seconds",
    path: ["max_cooldown_seconds"],
  })

export const rejectSchema = z.object({
  status_code: z
    .number()
    .int()
    .refine((v) => v === 0 || (v >= 400 && v <= 599), "须为 400–599（0 表示默认）"),
  message: z.string(),
  until: z.string().refine((v) => v === "" || rfc3339.test(v), "须为 RFC3339 时间，留空表示永久"),
})

export type TimeWindowConfig = z.infer<typeof timeWindowSchema>
export type UsagePercentConfig = z.infer<typeof usagePercentSchema>
export type ConcurrencyConfig = z.infer<typeof concurrencySchema>
export type ContextLimitConfig = z.infer<typeof contextLimitSchema>
export type CooldownConfig = z.infer<typeof cooldownSchema>
export type RejectConfig = z.infer<typeof rejectSchema>

export const dayLabels: Record<string, string> = {
  mon: "周一",
  tue: "周二",
  wed: "周三",
  thu: "周四",
  fri: "周五",
  sat: "周六",
  sun: "周日",
}

export function formatZodError(err: z.ZodError): string[] {
  return err.issues.map((issue) => {
    const path = issue.path.join(".")
    return path ? `${path}: ${issue.message}` : issue.message
  })
}
