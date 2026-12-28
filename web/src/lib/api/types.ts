export interface Page<T> {
  items: T[]
  total: number
  page: number
  page_size: number
}

export interface Me {
  id: number
  name: string
  email: string
  role: "admin" | "user"
}

export type ChannelType = "openai" | "claude" | "gemini"
export type ChannelHealth = "ok" | "degraded" | "down" | "unknown"

/** How a channel spreads requests over its key pool. */
export type KeyStrategy =
  | "round_robin"
  | "weighted_round_robin"
  | "random"
  | "weighted_random"
  | "least_used"

export interface KeyAutoDisable {
  enabled: boolean
  threshold: number
  status_codes: number[]
  keywords: string[]
}

export interface KeyPolicy {
  strategy: KeyStrategy
  auto_disable: KeyAutoDisable
  /** 0 means an auto-disabled key stays out of rotation until it is re-enabled by hand. */
  cooldown_minutes: number
}

/** One stored upstream key. The secret is never returned, only its last 4 chars as `hint`. */
export interface ChannelKey {
  id: number
  label: string
  hint: string
  weight: number
  /** 1 enabled / 2 disabled (out of rotation). */
  status: number
  disabled_at: string | null
  disabled_until: string | null
  created_at: string
  updated_at: string
}

/**
 * One entry of a key-pool sync. On create every entry inserts a new key; on
 * update an entry with `id` updates that stored key (`key: ""` keeps the stored
 * secret), an entry without `id` inserts, and any stored key missing from the
 * list is deleted. Status is deliberately absent: it is changed through the
 * dedicated enable/disable endpoints only.
 */
export interface ChannelKeyInput {
  id?: number
  label: string
  key: string
  weight: number
}

export interface Channel {
  id: number
  owner_id: number
  owner_name: string
  name: string
  type: ChannelType
  models: string[]
  priority: number
  weight: number
  status: number
  health: ChannelHealth
  created_at: string
  updated_at: string
  can_edit: boolean
  base_url?: string
  model_mapping?: Record<string, string>
  /** Owner/admin only, like base_url and model_mapping; absent otherwise. */
  keys?: ChannelKey[]
  keys_enabled: number
  auto_disable: AutoDisableConfig
  key_policy: KeyPolicy
  proxy_configured: boolean
  quota_config: QuotaConfig
  quota_key_configured: boolean
  quota: QuotaSnapshot
}

export type QuotaAuthSource = "none" | "channel_key" | "custom_key"
export type QuotaMode = "declarative" | "script"

export interface QuotaConfigItem {
  key: string
  label: string
  scope?: string
  unit: string
  window?: "minute" | "day" | "month"
  limit_path?: string
  used_path?: string
  remaining_path?: string
  unlimited_path?: string
  reset_path?: string
  divisor: number
}

export interface QuotaConfig {
  enabled: boolean
  mode: QuotaMode | ""
  url: string
  method: "GET" | "POST" | ""
  auth_source: QuotaAuthSource | ""
  auth_header: string
  auth_prefix: string
  headers?: Record<string, string> | null
  body?: string
  items?: QuotaConfigItem[] | null
  script: string
  timeout_seconds: number
  refresh_interval_minutes: number
}

export type QuotaState = "ok" | "unsupported" | "error" | "unknown"
export type QuotaSource =
  | "openrouter_credits"
  | "deepseek_balance"
  | "moonshot_balance"
  | "newapi_balance"
  | "sub2api_balance"
  | "response_headers"
  | "custom"

export interface QuotaItem {
  key: string
  label: string
  plan_name?: string
  scope?: string
  limit?: number
  used?: number
  remaining?: number
  unit: string
  window?: string
  reset_at?: string
  unlimited?: boolean
  extra?: string
}

export interface QuotaError {
  code: string
  message: string
  retry_after_seconds?: number
}

export interface QuotaSnapshot {
  state: QuotaState
  source?: QuotaSource
  checked_at?: string
  last_success_at?: string
  stale: boolean
  items: QuotaItem[]
  error?: QuotaError
}

export interface AutoDisableConfig {
  enabled: boolean
  threshold: number
  latency_seconds: number
  status_codes: number[]
  keywords: string[]
}

export interface ChannelCreate {
  name: string
  type: ChannelType
  base_url: string
  /** At least one key; the array order is the round-robin order. */
  keys: ChannelKeyInput[]
  models: string[]
  model_mapping?: Record<string, string>
  priority?: number
  weight?: number
  status?: number
  auto_disable?: AutoDisableConfig
  key_policy?: KeyPolicy
  proxy_url?: string
  quota_config?: QuotaConfig
  quota_key?: string
}

export interface ChannelUpdate {
  name?: string
  base_url?: string
  /** Omit to leave the pool untouched; a present array is a full sync. */
  keys?: ChannelKeyInput[]
  models?: string[]
  model_mapping?: Record<string, string>
  priority?: number
  weight?: number
  status?: number
  auto_disable?: AutoDisableConfig
  key_policy?: KeyPolicy
  proxy_url?: string
  quota_config?: QuotaConfig
  quota_key?: string
}

export interface ChannelTestResult {
  ok: boolean
  latency_ms: number
  model: string
  upstream_model: string
  error: string | null
}

export type RuleType =
  | "time_window"
  | "usage_percent"
  | "concurrency"
  | "context_limit"
  | "cooldown"
  | "reject"

export interface Rule {
  id: number
  channel_id: number
  rule_type: RuleType
  config: unknown
  enabled: boolean
  created_by: number
  created_at: string
  updated_at: string
}

export interface Token {
  id: number
  user_id: number
  name: string
  status: number
  expires_at: string | null
  created_at: string
  daily_token_limit: number
}

export interface TokenCreated {
  id: number
  key: string
  name: string
  expires_at: string | null
  daily_token_limit: number
}

export interface User {
  id: number
  name: string
  email: string
  role: "admin" | "user"
  status: number
  created_at: string
  last_login_at: string | null
}

export interface Setting {
  key: string
  value: unknown
  updated_at: string
  updated_by: number | null
}

export interface UsageTotals {
  requests: number
  prompt_tokens: number
  completion_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  errors: number
  avg_latency_ms: number
}

export interface UsageSummary {
  range: { start: string; end: string }
  total: UsageTotals
  items: ({ key: string } & UsageTotals)[]
}

export type UsageGroupBy = "model" | "channel" | "user" | "entry_protocol" | "kind"
export type UsageInterval = "hour" | "day"

export interface UsageBucket extends UsageTotals {
  bucket: string
}

export interface UsageTimeseries {
  interval: UsageInterval
  range: { start: string; end: string }
  items: UsageBucket[]
}

export interface UsageLog {
  id: number
  request_id: string
  user_id: number
  token_id: number | null
  channel_id: number | null
  entry_protocol: string
  kind: string
  model: string
  upstream_model: string | null
  is_stream: boolean
  prompt_tokens: number
  completion_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  status_code: number
  error_code: string | null
  end_reason: string | null
  latency_ms: number | null
  first_token_ms: number | null
  retry_count: number
  upstream_error: string | null
  created_at: string
}

export interface AuditLog {
  id: number
  actor_user_id: number | null
  action: string
  object_type: string
  object_id: string
  before: unknown
  after: unknown
  ip: string
  created_at: string
}

export interface Health {
  status: string
  version: string
  uptime_seconds: number
  checks: Record<string, string | number>
}

export interface ModelStat {
  model: string
  requests: number
  errors: number
  success_rate: number | null
  avg_latency_ms: number | null
  throughput_tps: number | null
}

export interface ModelStats {
  window_hours: number
  items: ModelStat[]
}

export interface PersonalUsageTotals {
  requests: number
  prompt_tokens: number
  completion_tokens: number
  errors: number
  avg_latency_ms: number
}

export interface PersonalTotals {
  last_24h: PersonalUsageTotals
  all_time: PersonalUsageTotals
}

export interface AnalysisRow {
  key: string
  requests: number
  prompt_tokens: number
  completion_tokens: number
  cache_read_tokens: number
  cache_write_tokens: number
  errors: number
  avg_latency_ms: number | null
  success_rate: number | null
  throughput_tps: number | null
  rpm: number
  tpm: number
}

export interface UsageAnalysis {
  range: { start: string; end: string }
  total: AnalysisRow
  items: AnalysisRow[]
}

export interface RankingRow {
  rank: number
  key: string
  name: string
  requests: number
  prompt_tokens: number
  completion_tokens: number
  total_tokens: number
  errors: number
}

export interface UsageRanking {
  kind: "model" | "user"
  range: { start: string; end: string }
  items: RankingRow[]
}

export interface UsageHeatmapDay {
  date: string
  requests: number
  tokens: number
}

export interface UsageHeatmap {
  metric: "tokens" | "requests"
  scope_user_id: number
  range: { start: string; end: string }
  oldest_month: string
  threshold: { mode: "auto" | "manual"; value: number }
  max: { tokens: number; requests: number }
  items: UsageHeatmapDay[]
}
