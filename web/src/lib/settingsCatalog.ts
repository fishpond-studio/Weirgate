export type SettingKind = "int" | "duration" | "map" | "list"

export interface SettingDef {
  key: string
  label: string
  kind: SettingKind
  // int 为数值本身；duration 为毫秒
  min?: number
  max?: number
  hint: string
  default: string
}

export interface SettingGroup {
  title: string
  items: SettingDef[]
}

const SECOND = 1000
const MINUTE = 60 * SECOND
const HOUR = 60 * MINUTE

export const SETTING_GROUPS: SettingGroup[] = [
  {
    title: "认证",
    items: [
      {
        key: "auth.session_ttl",
        label: "会话有效期",
        kind: "duration",
        min: HOUR,
        max: 720 * HOUR,
        hint: "1h - 720h",
        default: "168h",
      },
      {
        key: "auth.login_ip_per_minute",
        label: "单 IP 每分钟登录次数",
        kind: "int",
        min: 1,
        hint: "正整数",
        default: "10",
      },
    ],
  },
  {
    title: "限流",
    items: [
      {
        key: "rate_limit.token_per_minute",
        label: "单令牌每分钟请求数",
        kind: "int",
        min: 1,
        hint: "正整数",
        default: "100",
      },
      {
        key: "rate_limit.admin_per_minute",
        label: "管理接口每分钟请求数",
        kind: "int",
        min: 1,
        hint: "正整数",
        default: "300",
      },
      {
        key: "rate_limit.ip_per_minute",
        label: "单 IP 每分钟请求数",
        kind: "int",
        min: 1,
        hint: "正整数",
        default: "20",
      },
      {
        key: "rate_limit.model_per_minute",
        label: "按模型限流",
        kind: "map",
        hint: "每行一条：模型名=每分钟次数（正整数），留空表示不限",
        default: "",
      },
    ],
  },
  {
    title: "转发",
    items: [
      {
        key: "relay.max_retries",
        label: "最大重试次数",
        kind: "int",
        min: 0,
        max: 5,
        hint: "0 - 5",
        default: "2",
      },
      {
        key: "relay.default_max_output_tokens",
        label: "默认最大输出 Tokens",
        kind: "int",
        min: 1,
        max: 65536,
        hint: "1 - 65536",
        default: "4096",
      },
      {
        key: "relay.upstream_connect_timeout",
        label: "上游连接超时",
        kind: "duration",
        min: SECOND,
        max: 60 * SECOND,
        hint: "1s - 60s",
        default: "10s",
      },
      {
        key: "relay.upstream_first_byte_timeout",
        label: "上游首字节超时",
        kind: "duration",
        min: SECOND,
        max: 300 * SECOND,
        hint: "1s - 300s",
        default: "30s",
      },
      {
        key: "relay.non_stream_timeout",
        label: "非流式请求超时",
        kind: "duration",
        min: 10 * SECOND,
        max: 3600 * SECOND,
        hint: "10s - 3600s",
        default: "5m",
      },
      {
        key: "relay.stream_idle_timeout",
        label: "流式空闲超时",
        kind: "duration",
        min: 10 * SECOND,
        max: 600 * SECOND,
        hint: "10s - 600s",
        default: "60s",
      },
      {
        key: "relay.max_request_body_bytes",
        label: "请求体大小上限（字节）",
        kind: "int",
        min: 1024,
        max: 104857600,
        hint: "1024 - 104857600",
        default: "10485760",
      },
      {
        key: "relay.model_allowlist",
        label: "模型白名单",
        kind: "list",
        hint: "每行一个公开模型名；留空表示不限制。被排除的模型对 /v1/* 与 /v1/models 均不可见",
        default: "",
      },
    ],
  },
  {
    title: "规则引擎",
    items: [
      {
        key: "rules.usage_snapshot_interval",
        label: "用量快照刷新间隔",
        kind: "duration",
        min: SECOND,
        max: HOUR,
        hint: "1s - 1h",
        default: "60s",
      },
      {
        key: "rules.usage_snapshot_stale_after",
        label: "用量快照过期阈值",
        kind: "duration",
        min: 10 * SECOND,
        max: 24 * HOUR,
        hint: "10s - 24h",
        default: "5m",
      },
    ],
  },
  {
    title: "渠道",
    items: [
      {
        key: "channel.health_window",
        label: "健康统计窗口",
        kind: "duration",
        min: MINUTE,
        max: HOUR,
        hint: "1m - 1h",
        default: "5m",
      },
    ],
  },
  {
    title: "用量记录",
    items: [
      {
        key: "usage.batch_size",
        label: "批量写入条数",
        kind: "int",
        min: 1,
        max: 1000,
        hint: "1 - 1000",
        default: "100",
      },
      {
        key: "usage.flush_interval",
        label: "批量落盘间隔",
        kind: "duration",
        min: 50,
        max: 10 * SECOND,
        hint: "50ms - 10s",
        default: "500ms",
      },
      {
        key: "usage.retain_days",
        label: "明细保留天数",
        kind: "int",
        min: 7,
        max: 365,
        hint: "7 - 365",
        default: "90",
      },
    ],
  },
  {
    title: "排行榜",
    items: [
      {
        key: "ranking.user_ranking_enabled",
        label: "用户排行榜可见",
        kind: "int",
        min: 0,
        max: 1,
        hint: "1 开启 · 0 关闭（仅影响普通用户，管理员始终可见）",
        default: "1",
      },
    ],
  },
]

const UNIT_MS: Record<string, number> = {
  ns: 1e-6,
  us: 1e-3,
  "µs": 1e-3,
  ms: 1,
  s: SECOND,
  m: MINUTE,
  h: HOUR,
}

// 解析 Go duration 字符串（如 "1h30m"、"500ms"），返回毫秒；非法返回 null。
export function parseDurationMs(s: string): number | null {
  const trimmed = s.trim()
  if (trimmed === "0") return 0
  if (trimmed === "") return null
  const re = /(\d+(?:\.\d+)?)(ns|us|µs|ms|s|m|h)/gy
  let total = 0
  let matched = 0
  let m: RegExpExecArray | null
  while ((m = re.exec(trimmed)) !== null) {
    total += Number(m[1]) * UNIT_MS[m[2]]
    matched = re.lastIndex
  }
  if (matched !== trimmed.length) return null
  return total
}

export function formatSettingValue(kind: SettingKind, value: unknown): string {
  if (kind === "list") {
    if (Array.isArray(value)) return value.map((v) => String(v)).join("\n")
    return ""
  }
  if (kind === "map") {
    if (value && typeof value === "object") {
      return Object.entries(value as Record<string, number>)
        .map(([k, v]) => `${k}=${v}`)
        .join("\n")
    }
    return ""
  }
  return String(value ?? "")
}

// 校验并转换为提交给后端的 JSON 值；返回错误消息或解析结果。
export function parseSettingInput(
  def: SettingDef,
  raw: string,
): { value?: unknown; error?: string } {
  const text = raw.trim()
  if (def.kind === "int") {
    if (!/^\d+$/.test(text)) return { error: "须为非负整数" }
    const n = Number(text)
    if (def.min !== undefined && n < def.min) return { error: `不能小于 ${def.min}` }
    if (def.max !== undefined && n > def.max) return { error: `不能大于 ${def.max}` }
    return { value: n }
  }
  if (def.kind === "duration") {
    const ms = parseDurationMs(text)
    if (ms === null) return { error: "格式如 30s、5m、1h30m、500ms" }
    if (def.min !== undefined && ms < def.min) return { error: `不能小于 ${def.hint} 的下限` }
    if (def.max !== undefined && ms > def.max) return { error: `不能大于 ${def.hint} 的上限` }
    return { value: text }
  }
  if (def.kind === "list") {
    if (text === "") return { value: [] }
    const items: string[] = []
    const seen = new Set<string>()
    for (const line of text.split("\n")) {
      const item = line.trim()
      if (item === "") continue
      if (seen.has(item)) return { error: `重复的条目「${item}」` }
      seen.add(item)
      items.push(item)
    }
    return { value: items }
  }
  const out: Record<string, number> = {}
  if (text !== "") {
    for (const line of text.split("\n")) {
      const trimmedLine = line.trim()
      if (trimmedLine === "") continue
      const eq = trimmedLine.indexOf("=")
      if (eq <= 0) return { error: `行「${trimmedLine}」格式应为 模型名=次数` }
      const model = trimmedLine.slice(0, eq).trim()
      const limitRaw = trimmedLine.slice(eq + 1).trim()
      if (model === "" || !/^\d+$/.test(limitRaw) || Number(limitRaw) <= 0) {
        return { error: `行「${trimmedLine}」须为 模型名=正整数` }
      }
      out[model] = Number(limitRaw)
    }
  }
  return { value: out }
}
