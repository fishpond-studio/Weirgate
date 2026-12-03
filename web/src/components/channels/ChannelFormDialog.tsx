import { useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { ArrowDown, ArrowUp, Braces, Plus, RefreshCw, Trash2, WandSparkles } from "lucide-react"
import { toast } from "sonner"
import { Button } from "@/components/ui/Button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/Dialog"
import { Input } from "@/components/ui/Input"
import { Label } from "@/components/ui/Label"
import {
  Select,
  SelectContent,
  SelectGroup,
  SelectItem,
  SelectLabel,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/Select"
import { Switch } from "@/components/ui/Switch"
import { Textarea } from "@/components/ui/Textarea"
import { SnapshotDetails } from "@/components/channels/ChannelQuotaDialog"
import {
  createChannel,
  fetchUpstreamModels,
  testChannelQuota,
  testTransientChannel,
  updateChannel,
} from "@/lib/api/channels"
import type {
  Channel,
  ChannelKey,
  ChannelKeyInput,
  ChannelTestResult,
  ChannelType,
  KeyPolicy,
  KeyStrategy,
  QuotaAuthSource,
  QuotaConfig,
  QuotaConfigItem,
  QuotaMode,
  QuotaSnapshot,
} from "@/lib/api/types"
import {
  defaultQuotaScript,
  formatQuotaScript,
  QUOTA_SCRIPT_TEMPLATES,
  quotaScriptProblems,
} from "@/lib/quotaScript"
import { cn, errorMessage, formatDateTime } from "@/lib/utils"
import { isWeightedStrategy, resolveKeyWeight } from "@/components/channels/keyFormWeights"

const NAME_PATTERN = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/
const QUOTA_KEY_PATTERN = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/
const HEADER_NAME_PATTERN = /^[!#$%&'*+.^_`|~0-9A-Za-z-]+$/
const FORBIDDEN_QUOTA_HEADERS = new Set([
  "authorization",
  "proxy-authorization",
  "cookie",
  "host",
  "content-length",
  "transfer-encoding",
  "connection",
])

interface KeyForm {
  /** Local identity for list rendering; never submitted. */
  uid: number
  /** Stored key id; absent marks a row that inserts a new key on save. */
  id?: number
  label: string
  /** Empty on an existing row means "keep the stored secret". */
  key: string
  weight: number
  /** Distinguishes an explicit zero from the default zero during strategy changes. */
  weightTouched: boolean
  /** Last 4 chars of the stored secret, for telling rows apart. */
  hint: string
  /** 1 enabled / 2 disabled; display only, the form never submits it. */
  status: number
  disabled_until: string | null
}

const MAX_KEYS = 64
const MAX_KEY_LABEL = 128
const KEY_STATUS_ENABLED = 1
const KEY_STATUS_DISABLED = 2

let keyRowSeq = 0

function nextKeyRowUid(): number {
  keyRowSeq += 1
  return keyRowSeq
}

function emptyKeyForm(): KeyForm {
  return {
    uid: nextKeyRowUid(),
    label: "",
    key: "",
    weight: 0,
    weightTouched: false,
    hint: "",
    status: KEY_STATUS_ENABLED,
    disabled_until: null,
  }
}

function keyFormsOf(stored: ChannelKey[] | undefined): KeyForm[] {
  return stored?.length
    ? stored.map((k) => ({
        uid: nextKeyRowUid(),
        id: k.id,
        label: k.label,
        key: "",
        weight: k.weight,
        weightTouched: false,
        hint: k.hint,
        status: k.status,
        disabled_until: k.disabled_until,
      }))
    : [emptyKeyForm()]
}

// Structural comparison against the snapshot the form was initialized with, so
// an untouched pool is omitted from the update body instead of being rewritten.
// Display-only fields (hint, status) are deliberately ignored.
function sameKeyForms(a: KeyForm[], b: KeyForm[]): boolean {
  return (
    a.length === b.length &&
    a.every((row, index) => {
      const other = b[index]
      return (
        row.id === other.id &&
        row.label === other.label &&
        row.key === other.key &&
        row.weight === other.weight
      )
    })
  )
}

// The weight default is resolved here, at the submit boundary, so form state
// always holds exactly what the admin typed. Bumping rows on strategy change
// used to leave a residual weight behind when switching back (issue #30).
function keyInputsOf(rows: KeyForm[], strategy: string): ChannelKeyInput[] {
  return rows.map((row) => ({
    ...(row.id !== undefined ? { id: row.id } : {}),
    label: row.label.trim(),
    key: row.key.trim(),
    weight: resolveKeyWeight(row, strategy, row.weightTouched),
  }))
}

/** Fills policy defaults; the key-level status codes differ from the channel-level ones. */
function defaultKeyPolicy(policy: KeyPolicy | undefined): KeyPolicy {
  return {
    strategy: policy?.strategy ?? "round_robin",
    auto_disable: {
      enabled: policy?.auto_disable?.enabled ?? false,
      threshold: policy?.auto_disable?.threshold ?? 3,
      status_codes: policy?.auto_disable?.status_codes ?? [401, 403],
      keywords: policy?.auto_disable?.keywords ?? [],
    },
    cooldown_minutes: policy?.cooldown_minutes ?? 0,
  }
}

interface QuotaItemForm {
  key: string
  label: string
  scope: string
  unit: string
  window: string
  limit_path: string
  used_path: string
  remaining_path: string
  unlimited_path: string
  reset_path: string
  divisor: string
}

function emptyQuotaItem(): QuotaItemForm {
  return {
    key: "",
    label: "",
    scope: "",
    unit: "USD",
    window: "",
    limit_path: "",
    used_path: "",
    remaining_path: "",
    unlimited_path: "",
    reset_path: "",
    divisor: "1",
  }
}

function quotaItemToForm(item: QuotaConfigItem): QuotaItemForm {
  return {
    key: item.key,
    label: item.label,
    scope: item.scope ?? "",
    unit: item.unit,
    window: item.window ?? "",
    limit_path: item.limit_path ?? "",
    used_path: item.used_path ?? "",
    remaining_path: item.remaining_path ?? "",
    unlimited_path: item.unlimited_path ?? "",
    reset_path: item.reset_path ?? "",
    divisor: String(item.divisor || 1),
  }
}

function headersToText(headers: Record<string, string> | null | undefined) {
  return Object.entries(headers ?? {})
    .map(([name, value]) => `${name}=${value}`)
    .join("\n")
}

function parseHeaders(text: string) {
  const headers: Record<string, string> = {}
  const names = new Set<string>()
  for (const line of text.split("\n")) {
    const trimmed = line.trim()
    if (!trimmed) continue
    const eq = trimmed.indexOf("=")
    if (eq <= 0) throw new Error(`自定义请求头格式错误：「${trimmed}」，应为 名称=值`)
    const name = trimmed.slice(0, eq).trim()
    const value = trimmed.slice(eq + 1).trim()
    if (!HEADER_NAME_PATTERN.test(name) || name.length > 128) {
      throw new Error(`自定义请求头名称无效：「${name}」`)
    }
    if (FORBIDDEN_QUOTA_HEADERS.has(name.toLowerCase())) {
      throw new Error(`自定义请求头不能设置 ${name}，请使用鉴权配置`)
    }
    const normalizedName = name.toLowerCase()
    if (names.has(normalizedName)) {
      throw new Error(`自定义请求头重复：「${name}」`)
    }
    names.add(normalizedName)
    if (value.length > 1024) throw new Error(`自定义请求头 ${name} 的值不能超过 1024 字符`)
    headers[name] = value
  }
  return headers
}

function validJSONPointer(path: string) {
  if (!path.startsWith("/")) return false
  for (let i = 0; i < path.length; i += 1) {
    if (path[i] !== "~") continue
    if (path[i + 1] !== "0" && path[i + 1] !== "1") return false
    i += 1
  }
  return true
}

const PROTOCOLS: { value: ChannelType; label: string; desc: string; urlHint: string }[] = [
  {
    value: "openai",
    label: "OpenAI",
    desc: "Chat Completions 及兼容网关",
    urlHint: "https://api.openai.com/v1",
  },
  {
    value: "claude",
    label: "Claude",
    desc: "Anthropic Messages 协议",
    urlHint: "https://api.anthropic.com/v1",
  },
  {
    value: "gemini",
    label: "Gemini",
    desc: "Google Generative Language",
    urlHint: "https://generativelanguage.googleapis.com/v1beta",
  },
]

const KEY_STRATEGIES: { value: KeyStrategy; label: string; desc: string }[] = [
  { value: "round_robin", label: "轮询", desc: "按列表顺序依次分发请求" },
  { value: "weighted_round_robin", label: "加权轮询", desc: "按权重比例轮转，权重越高分到的请求越多" },
  { value: "random", label: "随机", desc: "在可用密钥中随机选择" },
  { value: "weighted_random", label: "加权随机", desc: "按权重比例随机选择" },
  { value: "least_used", label: "最少并发", desc: "优先选择在途请求最少的密钥" },
]

function parseModels(text: string): string[] {
  return [...new Set(text.split(/[\n,]/).map((s) => s.trim()).filter(Boolean))]
}

function mappingToText(mapping: Record<string, string> | undefined): string {
  return Object.entries(mapping ?? {})
    .map(([k, v]) => `${k}=${v}`)
    .join("\n")
}

function parseMapping(text: string): Record<string, string> {
  const out: Record<string, string> = {}
  for (const line of text.split("\n")) {
    const trimmed = line.trim()
    if (!trimmed) continue
    const eq = trimmed.indexOf("=")
    if (eq <= 0 || eq === trimmed.length - 1) {
      throw new Error(`模型映射格式错误：「${trimmed}」，应为 对外模型=上游模型`)
    }
    out[trimmed.slice(0, eq).trim()] = trimmed.slice(eq + 1).trim()
  }
  return out
}

export function ChannelFormDialog({
  channel,
  open,
  onOpenChange,
}: {
  channel?: Channel
  open: boolean
  onOpenChange: (open: boolean) => void
}) {
  const editing = channel !== undefined
  const queryClient = useQueryClient()
  const savedQuota = channel?.quota_config
  const kp = defaultKeyPolicy(channel?.key_policy)

  const [name, setName] = useState(channel?.name ?? "")
  const [type, setType] = useState<ChannelType>(channel?.type ?? "openai")
  const [baseURL, setBaseURL] = useState(channel?.base_url ?? "")
  // Key pool: one row per upstream key, in rotation order. When editing, rows
  // start with an empty secret, which means "keep the stored one".
  const [keyRows, setKeyRows] = useState<KeyForm[]>(() => keyFormsOf(channel?.keys))
  const [initialKeyRows] = useState<KeyForm[]>(() => keyFormsOf(channel?.keys))
  const [modelsText, setModelsText] = useState(channel?.models.join("\n") ?? "")
  const [mappingText, setMappingText] = useState(mappingToText(channel?.model_mapping))
  const [priority, setPriority] = useState(String(channel?.priority ?? 0))
  const [weight, setWeight] = useState(String(channel?.weight ?? 0))
  const [enabled, setEnabled] = useState(channel ? channel.status === 1 : true)
  const [errors, setErrors] = useState<string[]>([])

  const ad = channel?.auto_disable
  const [adEnabled, setAdEnabled] = useState(ad?.enabled ?? false)
  const [adThreshold, setAdThreshold] = useState(String(ad?.threshold ?? 5))
  const [adLatency, setAdLatency] = useState(String(ad?.latency_seconds ?? 0))
  const [adCodes, setAdCodes] = useState((ad?.status_codes ?? []).join(", "))
  const [adKeywords, setAdKeywords] = useState((ad?.keywords ?? []).join("\n"))

  const [keyStrategy, setKeyStrategy] = useState<KeyStrategy>(kp.strategy)
  const [keyAdEnabled, setKeyAdEnabled] = useState(kp.auto_disable.enabled)
  const [keyAdThreshold, setKeyAdThreshold] = useState(String(kp.auto_disable.threshold))
  const [keyAdCodes, setKeyAdCodes] = useState(kp.auto_disable.status_codes.join(", "))
  const [keyAdKeywords, setKeyAdKeywords] = useState(kp.auto_disable.keywords.join("\n"))
  const [keyCooldown, setKeyCooldown] = useState(String(kp.cooldown_minutes))

  const [proxyEnabled, setProxyEnabled] = useState(channel?.proxy_configured ?? false)
  const [proxyText, setProxyText] = useState("")
  // Explicit removal of a stored proxy: ON + empty input means "keep", so
  // deleting needs its own action that sends proxy_url: "".
  const [proxyRemove, setProxyRemove] = useState(false)

  const [quotaEnabled, setQuotaEnabled] = useState(savedQuota?.enabled ?? false)
  const [quotaMode, setQuotaMode] = useState<QuotaMode | "">(
    savedQuota?.mode || (savedQuota?.script ? "script" : savedQuota?.enabled ? "declarative" : ""),
  )
  const [quotaTemplate, setQuotaTemplate] = useState("")
  const [quotaScript, setQuotaScript] = useState(
    savedQuota?.script || (savedQuota?.mode === "script" ? defaultQuotaScript() : ""),
  )
  const [quotaTimeout, setQuotaTimeout] = useState(String(savedQuota?.timeout_seconds || 10))
  const [quotaRefreshInterval, setQuotaRefreshInterval] = useState(
    String(savedQuota?.refresh_interval_minutes || 0),
  )
  const [quotaTestResult, setQuotaTestResult] = useState<QuotaSnapshot | null>(null)
  const [quotaTestError, setQuotaTestError] = useState("")
  const [quotaURL, setQuotaURL] = useState(savedQuota?.url ?? "")
  const [quotaMethod, setQuotaMethod] = useState<"GET" | "POST">(
    savedQuota?.method === "POST" ? "POST" : "GET",
  )
  const [quotaAuthSource, setQuotaAuthSource] = useState<QuotaAuthSource>(
    savedQuota?.auth_source || "none",
  )
  const [quotaAuthHeader, setQuotaAuthHeader] = useState(
    savedQuota?.auth_header || "Authorization",
  )
  const [quotaAuthPrefix, setQuotaAuthPrefix] = useState(savedQuota?.auth_prefix ?? "")
  const [quotaHeadersText, setQuotaHeadersText] = useState(headersToText(savedQuota?.headers))
  const [quotaBody, setQuotaBody] = useState(savedQuota?.body ?? "")
  const [quotaItems, setQuotaItems] = useState<QuotaItemForm[]>(() =>
    savedQuota?.items?.length ? savedQuota.items.map(quotaItemToForm) : [emptyQuotaItem()],
  )
  const [quotaKey, setQuotaKey] = useState("")

  const [fetched, setFetched] = useState<string[] | null>(null)
  const [fetchError, setFetchError] = useState("")
  const [testModel, setTestModel] = useState("")
  const [testResult, setTestResult] = useState<ChannelTestResult | null>(null)
  const [testError, setTestError] = useState("")

  const models = parseModels(modelsText)
  const protocol = PROTOCOLS.find((p) => p.value === type) ?? PROTOCOLS[0]
  const strategy = KEY_STRATEGIES.find((s) => s.value === keyStrategy) ?? KEY_STRATEGIES[0]
  const keysChanged = !sameKeyForms(initialKeyRows, keyRows)
  const weightedStrategy = isWeightedStrategy(keyStrategy)
  // Under a weighted strategy a zero-weight enabled key receives nothing as soon
  // as any other enabled key has a positive weight. Surface it without blocking
  // the save: zero can be a deliberate "do not route here". Disabled keys are
  // ignored because they never take part in scheduling.
  // Weights are read as they are shown and submitted (both go through
  // resolveKeyWeight), so the warning always matches the numbers on screen.
  const zeroWeightWarning = (() => {
    if (!weightedStrategy) return ""
    const weights = keyRows
      .filter((row) => row.status === KEY_STATUS_ENABLED)
      .map((row) => resolveKeyWeight(row, keyStrategy, row.weightTouched))
    return weights.some((w) => w === 0) && weights.some((w) => w > 0)
      ? "加权策略下权重为 0 的启用密钥不会分配流量；如需其参与调度，请为其设置正权重。"
      : ""
  })()
  // The draft probe endpoints still take a singular api_key: use the first
  // filled row, and let channel_id fall back to the stored secret when empty.
  const draftKey = keyRows.find((row) => row.key.trim() !== "")?.key.trim() ?? ""
  // An enabled key policy without any condition never fires; channels created
  // before this feature store an empty list, so surface that instead of hiding it.
  const keyPolicyDraft = parseKeyPolicy()
  const keyAdIdle =
    keyAdEnabled &&
    keyPolicyDraft.auto_disable.status_codes.length === 0 &&
    keyPolicyDraft.auto_disable.keywords.length === 0

  const fetchModels = useMutation({
    mutationFn: () =>
      fetchUpstreamModels({
        type,
        base_url: baseURL.trim(),
        api_key: draftKey,
        ...(editing ? { channel_id: channel.id } : {}),
        ...(proxyEnabled && proxyText.trim() !== "" ? { proxy_url: proxyText.trim() } : {}),
      }),
    onSuccess: (data) => {
      setFetched(data.items)
      setFetchError("")
      if (data.items.length === 0) setFetchError("上游未返回任何模型")
    },
    onError: (err) => {
      setFetched(null)
      setFetchError(errorMessage(err))
    },
  })

  const probe = useMutation({
    mutationFn: () =>
      testTransientChannel({
        type,
        base_url: baseURL.trim(),
        api_key: draftKey,
        model: testModel,
        ...(editing ? { channel_id: channel.id } : {}),
        ...(proxyEnabled && proxyText.trim() !== "" ? { proxy_url: proxyText.trim() } : {}),
      }),
    onSuccess: (res) => {
      setTestResult(res)
      setTestError("")
    },
    onError: (err) => {
      setTestResult(null)
      setTestError(errorMessage(err))
    },
  })

  const quotaTest = useMutation({
    mutationFn: () =>
      testChannelQuota({
        ...(editing ? { channel_id: channel.id } : {}),
        base_url: baseURL.trim(),
        ...(draftKey !== "" ? { api_key: draftKey } : {}),
        ...(proxyEnabled && proxyText.trim() !== "" ? { proxy_url: proxyText.trim() } : {}),
        ...(quotaEnabled && quotaKey !== "" ? { quota_key: quotaKey } : {}),
        quota_config: buildQuotaConfig(),
      }),
    onSuccess: (snapshot) => {
      setQuotaTestResult(snapshot)
      setQuotaTestError("")
    },
    onError: (err) => {
      setQuotaTestResult(null)
      setQuotaTestError(errorMessage(err))
    },
  })

  function updateKeyRow(index: number, patch: Partial<KeyForm>) {
    setKeyRows((current) =>
      current.map((row, rowIndex) =>
        rowIndex === index
          ? { ...row, ...patch, ...(patch.weight !== undefined ? { weightTouched: true } : {}) }
          : row,
      ),
    )
  }

  function addKeyRow() {
    setKeyRows((current) =>
      current.length >= MAX_KEYS ? current : [...current, emptyKeyForm()],
    )
  }

  // The pool must never be empty: a channel without a key cannot be scheduled.
  function removeKeyRow(index: number) {
    setKeyRows((current) =>
      current.length <= 1 ? current : current.filter((_, rowIndex) => rowIndex !== index),
    )
  }

  // Row order is the round-robin order, so moving a row reorders the pool.
  function moveKeyRow(index: number, offset: number) {
    setKeyRows((current) => {
      const target = index + offset
      if (target < 0 || target >= current.length) return current
      const next = [...current]
      const [row] = next.splice(index, 1)
      next.splice(target, 0, row)
      return next
    })
  }

  function toggleModel(id: string) {
    const current = parseModels(modelsText)
    const next = current.includes(id)
      ? current.filter((m) => m !== id)
      : [...current, id]
    setModelsText(next.join("\n"))
  }

  function parseAutoDisable() {
    const codes = adCodes
      .split(/[,，\s]+/)
      .map((s) => s.trim())
      .filter(Boolean)
      .map(Number)
    const keywords = adKeywords
      .split("\n")
      .map((s) => s.trim())
      .filter(Boolean)
    return {
      enabled: adEnabled,
      threshold: Number(adThreshold),
      latency_seconds: Number(adLatency),
      status_codes: codes,
      keywords,
    }
  }

  function parseKeyPolicy(): KeyPolicy {
    const codes = keyAdCodes
      .split(/[,，\s]+/)
      .map((s) => s.trim())
      .filter(Boolean)
      .map(Number)
    const keywords = keyAdKeywords
      .split("\n")
      .map((s) => s.trim())
      .filter(Boolean)
    return {
      strategy: keyStrategy,
      auto_disable: {
        enabled: keyAdEnabled,
        threshold: Number(keyAdThreshold),
        status_codes: codes,
        keywords,
      },
      cooldown_minutes: Number(keyCooldown),
    }
  }

  // Key problems only matter for what is actually submitted: an untouched pool
  // is left out of the update body, so there is nothing to validate.
  function keyProblems(): string[] {
    if (editing && !keysChanged) return []
    const problems: string[] = []
    if (keyRows.length === 0 || keyRows.length > MAX_KEYS) {
      problems.push(`密钥数量须为 1–${MAX_KEYS} 个`)
    }
    const seen = new Set<string>()
    // Length limits count Unicode code points, matching the backend's rune
    // counts; String.length would count an astral character as two.
    for (const [index, row] of keyRows.entries()) {
      const at = `第 ${index + 1} 个密钥`
      const secret = row.key.trim()
      if (secret === "") {
        // A stored row keeps its secret; a new row without one cannot be created.
        if (row.id === undefined) problems.push(`${at}须填写密钥，至少 8 个字符`)
      } else if ([...secret].length < 8 || [...secret].length > 4096 || /[\r\n]/.test(secret)) {
        problems.push(`${at}须为 8–4096 字符且不能包含换行`)
      } else if (seen.has(secret)) {
        problems.push(`${at}与列表中的其他密钥重复`)
      } else {
        seen.add(secret)
      }
      const label = row.label.trim()
      if ([...label].length > MAX_KEY_LABEL) {
        problems.push(`${at}的标签不能超过 ${MAX_KEY_LABEL} 字符`)
      }
      if (/[\r\n]/.test(row.label)) problems.push(`${at}的标签不能包含换行`)
      if (!Number.isInteger(row.weight) || row.weight < 0 || row.weight > 1000) {
        problems.push(`${at}的权重须为 0–1000 的整数`)
      }
    }
    return problems
  }

  function keyPolicyProblems(): string[] {
    const policy = parseKeyPolicy()
    const problems: string[] = []
    const { threshold, status_codes: codes, keywords } = policy.auto_disable
    if (!Number.isInteger(threshold) || threshold < 1 || threshold > 1000) {
      problems.push("密钥摘除阈值须为 1–1000 的整数")
    }
    if (codes.length > 50) problems.push("密钥摘除状态码最多 50 个")
    if (codes.some((c) => !Number.isInteger(c) || c < 100 || c > 599)) {
      problems.push("密钥摘除状态码须为 100–599 的整数")
    }
    if (keywords.length > 50) problems.push("密钥摘除关键字最多 50 条")
    if (keywords.some((k) => [...k].length > 128)) {
      problems.push("密钥摘除关键字单条不能超过 128 字符")
    }
    const cooldown = policy.cooldown_minutes
    if (!Number.isInteger(cooldown) || cooldown < 0 || cooldown > 10080) {
      problems.push("密钥冷却时长须为 0–10080 分钟的整数")
    }
    return problems
  }

  function buildQuotaConfig(): QuotaConfig {
    const common = {
      enabled: quotaEnabled,
      mode: quotaMode,
      timeout_seconds: Number(quotaTimeout),
      refresh_interval_minutes: Number(quotaRefreshInterval),
    }
    if (!quotaEnabled) {
      return {
        ...common,
        enabled: false,
        mode: "declarative",
        url: "",
        method: "GET",
        auth_source: "none",
        auth_header: "Authorization",
        auth_prefix: "",
        headers: {},
        body: "",
        items: [],
        script: "",
        timeout_seconds: 10,
        refresh_interval_minutes: 0,
      }
    }
    if (quotaMode === "script") {
      return {
        ...common,
        mode: "script",
        url: "",
        method: "GET",
        auth_source: quotaAuthSource,
        auth_header: "Authorization",
        auth_prefix: "",
        headers: {},
        body: "",
        items: [],
        script: quotaScript,
      }
    }
    return {
      ...common,
      mode: "declarative",
      url: quotaURL.trim(),
      method: quotaMethod,
      auth_source: quotaAuthSource,
      auth_header: quotaAuthHeader.trim() || "Authorization",
      auth_prefix: quotaAuthPrefix,
      headers: parseHeaders(quotaHeadersText),
      body: quotaBody,
      items: quotaItems.map((item) => ({
        key: item.key.trim(),
        label: item.label.trim(),
        scope: item.scope.trim(),
        unit: item.unit.trim(),
        window: item.window as QuotaConfigItem["window"],
        limit_path: item.limit_path,
        used_path: item.used_path,
        remaining_path: item.remaining_path,
        unlimited_path: item.unlimited_path,
        reset_path: item.reset_path,
        divisor: Number(item.divisor),
      })),
      script: "",
    }
  }

  function quotaProblems() {
    if (!quotaEnabled) return []
    if (quotaMode === "script") {
      const config = buildQuotaConfig()
      const problems = quotaScriptProblems(
        config,
        channel?.quota_key_configured ?? false,
        quotaKey,
      )
      if (quotaKey !== "" && (quotaKey.length < 8 || quotaKey.length > 4096 || /[\r\n]/.test(quotaKey))) {
        problems.push("自定义鉴权 Key 须为 8–4096 字符且不能包含换行")
      }
      return problems
    }
    const problems: string[] = []
    const timeout = Number(quotaTimeout)
    if (!Number.isInteger(timeout) || timeout < 1 || timeout > 30) {
      problems.push("超时时间须为 1–30 秒的整数")
    }
    const interval = Number(quotaRefreshInterval)
    if (!Number.isInteger(interval) || interval < 0 || interval > 1440) {
      problems.push("自动刷新间隔须为 0–1440 分钟的整数")
    }
    try {
      const parsed = new URL(quotaURL.trim())
      if (!["http:", "https:"].includes(parsed.protocol)) problems.push("自定义额度地址须使用 http 或 https")
      if (!parsed.hostname) problems.push("自定义额度地址须包含主机名")
      if (parsed.username || parsed.password) problems.push("自定义额度地址不能包含用户名或密码")
      if (parsed.hash) problems.push("自定义额度地址不能包含片段")
    } catch {
      problems.push("自定义额度地址须为有效 URL")
    }
    if (quotaAuthSource !== "none") {
      if (!HEADER_NAME_PATTERN.test(quotaAuthHeader.trim()) || quotaAuthHeader.trim().length > 128) {
        problems.push("鉴权头名称无效")
      }
      if (/[\r\n]/.test(quotaAuthPrefix) || quotaAuthPrefix.length > 128) {
        problems.push("鉴权前缀不能超过 128 字符且不能包含换行")
      }
    }
    try {
      if (Object.keys(parseHeaders(quotaHeadersText)).length > 20) {
        problems.push("自定义请求头最多 20 条")
      }
    } catch (err) {
      problems.push(errorMessage(err))
    }
    if (quotaMethod === "POST" && quotaBody !== "") {
      if (quotaBody.length > 16384) problems.push("自定义请求体不能超过 16384 字符")
      try {
        JSON.parse(quotaBody)
      } catch {
        problems.push("自定义请求体须为有效 JSON")
      }
    } else if (quotaMethod === "GET" && quotaBody !== "") {
      problems.push("GET 请求不能配置请求体")
    }
    if (quotaItems.length === 0 || quotaItems.length > 20) problems.push("额度取值项须为 1–20 个")
    const keys = new Set<string>()
    for (const [index, item] of quotaItems.entries()) {
      const key = item.key.trim()
      if (!QUOTA_KEY_PATTERN.test(key)) problems.push(`第 ${index + 1} 个额度项的标识无效`)
      if (keys.has(key)) problems.push(`额度项标识重复：${key}`)
      keys.add(key)
      if (!item.label.trim() || item.label.trim().length > 80) problems.push(`第 ${index + 1} 个额度项的标签须为 1–80 字符`)
      if (!item.unit.trim() || item.unit.trim().length > 32) problems.push(`第 ${index + 1} 个额度项的单位无效`)
      if (item.scope.length > 80) problems.push(`第 ${index + 1} 个额度项的范围不能超过 80 字符`)
      if (item.window && !["minute", "day", "month"].includes(item.window)) problems.push(`第 ${index + 1} 个额度项的窗口无效`)
      const divisor = Number(item.divisor)
      if (!Number.isFinite(divisor) || divisor <= 0 || divisor > 1e12) problems.push(`第 ${index + 1} 个额度项的除数须大于 0 且不超过 1e12`)
      const paths = [item.limit_path, item.used_path, item.remaining_path, item.unlimited_path]
      if (!paths.some(Boolean)) problems.push(`第 ${index + 1} 个额度项至少配置一个取值路径`)
      for (const path of [...paths, item.reset_path]) {
        if (path && !validJSONPointer(path)) problems.push(`第 ${index + 1} 个额度项的 JSON Pointer 无效：${path}`)
      }
    }
    if (quotaAuthSource === "custom_key" && !channel?.quota_key_configured && quotaKey === "") {
      problems.push("自定义鉴权 Key 至少 8 个字符")
    }
    if (quotaKey !== "") {
      if (quotaAuthSource !== "custom_key") problems.push("独立鉴权 Key 只能在自定义 Key 鉴权下填写")
      if (quotaKey.length < 8 || quotaKey.length > 4096 || /[\r\n]/.test(quotaKey)) {
        problems.push("自定义鉴权 Key 须为 8–4096 字符且不能包含换行")
      }
    }
    return problems
  }

  const mutation = useMutation({
    mutationFn: async () => {
      const parsed = parseModels(modelsText)
      const mapping = parseMapping(mappingText)
      const common = {
        name: name.trim(),
        base_url: baseURL.trim(),
        models: parsed,
        model_mapping: mapping,
        priority: Number(priority),
        weight: Number(weight),
        status: enabled ? 1 : 2,
        auto_disable: parseAutoDisable(),
        key_policy: parseKeyPolicy(),
        quota_config: buildQuotaConfig(),
        ...(quotaEnabled && quotaKey !== "" ? { quota_key: quotaKey } : {}),
        ...(proxyRemove
          ? { proxy_url: "" }
          : proxyEnabled
            ? proxyText.trim() !== ""
              ? { proxy_url: proxyText.trim() }
              : {}
            : { proxy_url: "" }),
      }
      if (editing) {
        return updateChannel(channel.id, {
          ...common,
          // keys is a full sync, so an untouched pool is left out entirely.
          ...(keysChanged ? { keys: keyInputsOf(keyRows, keyStrategy) } : {}),
        })
      }
      return createChannel({ ...common, type, keys: keyInputsOf(keyRows, keyStrategy) })
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["channels"] })
      toast.success(editing ? "渠道已更新" : "渠道已创建")
      onOpenChange(false)
    },
    onError: (err) => toast.error(errorMessage(err)),
  })

  function submit() {
    const problems: string[] = []
    if (!NAME_PATTERN.test(name.trim())) {
      problems.push("名称须为 1–128 位字母、数字、点、下划线或短横线，且以字母或数字开头")
    }
    if (!/^https?:\/\/.+/.test(baseURL.trim())) {
      problems.push("Base URL 须以 http:// 或 https:// 开头")
    }
    problems.push(...keyProblems())
    problems.push(...keyPolicyProblems())
    const parsed = parseModels(modelsText)
    if (parsed.length === 0) problems.push("模型列表不能为空")
    if (parsed.some((m) => m.length > 255)) problems.push("单个模型名不能超过 255 字符")
    try {
      parseMapping(mappingText)
    } catch (err) {
      problems.push(errorMessage(err))
    }
    const w = Number(weight)
    if (!Number.isInteger(w) || w < 0 || w > 1000) problems.push("渠道权重须为 0–1000 的整数")
    const p = Number(priority)
    if (!Number.isInteger(p) || p < 0) problems.push("优先级须为非负整数")
    const auto = parseAutoDisable()
    if (!Number.isInteger(auto.threshold) || auto.threshold < 1 || auto.threshold > 1000) {
      problems.push("渠道自动禁用阈值须为 1–1000 的整数")
    }
    if (Number.isNaN(auto.latency_seconds) || auto.latency_seconds < 0 || auto.latency_seconds > 3600) {
      problems.push("耗时阈值须为 0–3600 秒（0 表示不检查）")
    }
    if (auto.status_codes.some((c) => !Number.isInteger(c) || c < 100 || c > 599)) {
      problems.push("渠道自动禁用状态码须为 100–599 的整数")
    }
    if (auto.keywords.some((k) => [...k].length > 128)) {
      problems.push("渠道自动禁用关键字单条不能超过 128 字符")
    }
    if (
      proxyEnabled &&
      !proxyRemove &&
      proxyText.trim() !== "" &&
      !/^(https?|socks5h?):\/\/.+/.test(proxyText.trim())
    ) {
      problems.push("代理须为 http/https/socks5/socks5h URL，如 socks5://127.0.0.1:1080")
    }
    problems.push(...quotaProblems())
    setErrors(problems)
    if (problems.length === 0) mutation.mutate()
  }

  function runQuotaTest() {
    const problems: string[] = []
    if (!/^https?:\/\/.+/.test(baseURL.trim())) problems.push("请先填写有效的 Base URL")
    problems.push(...quotaProblems())
    setErrors(problems)
    setQuotaTestResult(null)
    setQuotaTestError("")
    if (problems.length === 0) quotaTest.mutate()
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[92vh] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{editing ? `编辑渠道 · ${channel.name}` : "新建渠道"}</DialogTitle>
          <DialogDescription>
            {editing ? "密钥留空表示保持原有密钥不变。" : "配置上游协议、地址与可用模型。"}
          </DialogDescription>
        </DialogHeader>
        <form
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault()
            submit()
          }}
        >
          <div className="space-y-1.5">
            <Label>名称</Label>
            <Input value={name} onChange={(e) => setName(e.target.value)} />
          </div>

          <div className="space-y-1.5">
            <Label>协议类型</Label>
            <div className="grid grid-cols-1 gap-2 sm:grid-cols-3">
              {PROTOCOLS.map((p) => (
                <button
                  key={p.value}
                  type="button"
                  disabled={editing}
                  onClick={() => {
                    setType(p.value)
                    setFetched(null)
                    setFetchError("")
                  }}
                  className={cn(
                    "rounded-lg border p-3 text-left transition-colors",
                    type === p.value
                      ? "border-primary bg-primary/5 ring-1 ring-primary"
                      : "hover:border-muted-foreground/40",
                    editing && "cursor-not-allowed opacity-60",
                  )}
                >
                  <p className="text-sm font-medium">{p.label}</p>
                  <p className="mt-0.5 text-xs text-muted-foreground">{p.desc}</p>
                </button>
              ))}
            </div>
            {editing && (
              <p className="text-xs text-muted-foreground">协议类型创建后不可更改。</p>
            )}
          </div>

          <div className="space-y-1.5">
            <Label>Base URL</Label>
            <Input
              placeholder={protocol.urlHint}
              value={baseURL}
              onChange={(e) => setBaseURL(e.target.value)}
            />
            <p className="text-xs text-muted-foreground">
              需包含版本前缀（如 /v1），网关将在此基础上拼接接口路径。
            </p>
          </div>
          <div className="space-y-3 rounded-md border p-3">
            <div className="flex items-center justify-between gap-3">
              <div>
                <Label>密钥</Label>
                <p className="text-xs text-muted-foreground">
                  一个渠道可挂载多个上游密钥，请求按调度策略在密钥池中分配；列表顺序即轮询顺序。
                </p>
              </div>
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={keyRows.length >= MAX_KEYS}
                onClick={addKeyRow}
              >
                <Plus />
                添加
              </Button>
            </div>
            {editing && (
              <p className="text-xs text-muted-foreground">
                密钥留空表示保持原有密钥不变；移除某一行即在保存时删除该密钥，保存后密钥池至少保留一个密钥。
              </p>
            )}
            {keyRows.map((row, index) => (
              <div key={row.uid} className="space-y-3 rounded-md border bg-muted/20 p-3">
                <div className="flex items-center justify-between gap-2">
                  <p className="text-xs font-medium">密钥 {index + 1}</p>
                  <div className="flex items-center gap-0.5">
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      aria-label={`上移密钥 ${index + 1}`}
                      disabled={index === 0}
                      onClick={() => moveKeyRow(index, -1)}
                    >
                      <ArrowUp />
                    </Button>
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      aria-label={`下移密钥 ${index + 1}`}
                      disabled={index === keyRows.length - 1}
                      onClick={() => moveKeyRow(index, 1)}
                    >
                      <ArrowDown />
                    </Button>
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      aria-label={`删除密钥 ${index + 1}`}
                      disabled={keyRows.length <= 1}
                      onClick={() => removeKeyRow(index)}
                    >
                      <Trash2 />
                    </Button>
                  </div>
                </div>
                <div className="space-y-1.5">
                  <Label className="text-xs">上游密钥</Label>
                  <Input
                    type="password"
                    autoComplete="new-password"
                    placeholder={row.id === undefined ? "至少 8 个字符" : "留空保持不变"}
                    value={row.key}
                    onChange={(e) => updateKeyRow(index, { key: e.target.value })}
                  />
                  {row.hint !== "" && (
                    <p className="text-xs text-muted-foreground">已保存 ····{row.hint}</p>
                  )}
                </div>
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <div className="space-y-1.5">
                    <Label className="text-xs">标签（可选）</Label>
                    <Input
                      placeholder="主账号"
                      value={row.label}
                      onChange={(e) => updateKeyRow(index, { label: e.target.value })}
                    />
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">权重（0–1000）</Label>
                    <Input
                      type="number"
                      min="0"
                      max="1000"
                      // Show the weight as it will be submitted, so the box and
                      // the persisted value never disagree (a weighted new row
                      // displays 1, not a stale untouched 0).
                      value={resolveKeyWeight(row, keyStrategy, row.weightTouched)}
                      onChange={(e) => {
                        const next = Number(e.target.value)
                        updateKeyRow(index, { weight: Number.isFinite(next) ? next : 0 })
                      }}
                    />
                    {weightedStrategy && (
                      <p className="text-xs text-muted-foreground">
                        权重为 0 的密钥不分配流量；仅当全部密钥权重均为 0 时才按等权处理。
                      </p>
                    )}
                  </div>
                </div>
                {row.status === KEY_STATUS_DISABLED && (
                  <p className="text-xs text-destructive">
                    该密钥已被摘除，
                    {row.disabled_until
                      ? `冷却至 ${formatDateTime(row.disabled_until)} 后自动恢复`
                      : "需在渠道列表中手动启用"}
                    ；保存表单不会改变其状态。
                  </p>
                )}
              </div>
            ))}
            {zeroWeightWarning && (
              <p className="text-xs text-amber-600 dark:text-amber-400">{zeroWeightWarning}</p>
            )}
          </div>

          <div className="space-y-1.5 rounded-md border p-3">
            <Label>密钥调度</Label>
            <p className="text-xs text-muted-foreground">
              请求在密钥池内的分配方式；已摘除的密钥不参与调度。
            </p>
            <Select
              value={keyStrategy}
              onValueChange={(v) => setKeyStrategy(v as KeyStrategy)}
            >
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {KEY_STRATEGIES.map((s) => (
                  <SelectItem key={s.value} value={s.value}>
                    {s.label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <p className="text-xs text-muted-foreground">
              {strategy.desc}
              {weightedStrategy
                ? "；权重为 0 的密钥不分配流量，仅当全部密钥权重均为 0 时才按等权处理。"
                : "。"}
            </p>
          </div>

          <div className="space-y-1.5">
            <div className="flex items-center justify-between">
              <Label>模型列表（每行一个，或逗号分隔）</Label>
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={fetchModels.isPending || !/^https?:\/\/.+/.test(baseURL.trim())}
                onClick={() => fetchModels.mutate()}
              >
                <RefreshCw className={cn(fetchModels.isPending && "animate-spin")} />
                获取模型列表
              </Button>
            </div>
            {editing && (
              <p className="text-xs text-muted-foreground">
                编辑态获取模型与测活优先使用新填写的密钥，未填写时回退到已保存的密钥（取池中第一个可用密钥）与代理。
              </p>
            )}
            <Textarea
              rows={4}
              placeholder={"gpt-4o\ngpt-4o-mini"}
              value={modelsText}
              onChange={(e) => setModelsText(e.target.value)}
            />
            {fetchError && <p className="text-xs text-destructive">{fetchError}</p>}
            {fetched !== null && fetched.length > 0 && (
              <div className="max-h-40 space-y-1 overflow-y-auto rounded-md border p-2">
                <p className="pb-1 text-xs text-muted-foreground">
                  上游返回 {fetched.length} 个模型，勾选加入列表：
                </p>
                {fetched.map((id) => (
                  <label
                    key={id}
                    className="flex cursor-pointer items-center gap-2 rounded px-1 py-0.5 text-sm hover:bg-muted"
                  >
                    <input
                      type="checkbox"
                      className="size-3.5 accent-[var(--primary)]"
                      checked={models.includes(id)}
                      onChange={() => toggleModel(id)}
                    />
                    <span className="font-mono text-xs">{id}</span>
                  </label>
                ))}
              </div>
            )}
          </div>

          {!editing && (
            <div className="space-y-1.5 rounded-md border p-3">
              <Label>创建前测活（可选）</Label>
              <p className="text-xs text-muted-foreground">
                使用密钥池中第一个已填写的密钥发起一次真实请求。
              </p>
              <div className="flex items-center gap-2">
                <Select
                  value={testModel}
                  onValueChange={(v) => {
                    setTestModel(v)
                    setTestResult(null)
                    setTestError("")
                  }}
                  disabled={models.length === 0}
                >
                  <SelectTrigger className="w-52">
                    <SelectValue placeholder={models.length === 0 ? "先填写模型" : "选择模型"} />
                  </SelectTrigger>
                  <SelectContent>
                    {models.map((m) => (
                      <SelectItem key={m} value={m}>
                        {m}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={
                    probe.isPending ||
                    testModel === "" ||
                    draftKey.length < 8 ||
                    !/^https?:\/\/.+/.test(baseURL.trim())
                  }
                  onClick={() => probe.mutate()}
                >
                  {probe.isPending ? "测试中…" : "测活"}
                </Button>
              </div>
              {testResult && (
                <p
                  className={cn(
                    "text-xs",
                    testResult.ok ? "text-emerald-600" : "text-destructive",
                  )}
                >
                  {testResult.ok
                    ? `成功 · ${testResult.latency_ms} ms · 上游模型 ${testResult.upstream_model}`
                    : `失败：${testResult.error ?? "未知错误"}`}
                </p>
              )}
              {testError && <p className="text-xs text-destructive">{testError}</p>}
            </div>
          )}

          <div className="space-y-3 rounded-md border p-3">
            <div className="flex items-center justify-between">
              <div>
                <Label>出站代理（可选）</Label>
                <p className="text-xs text-muted-foreground">
                  支持 http / https / socks5 / socks5h；凭据加密存储，不会回显
                </p>
              </div>
              <Switch
                checked={proxyEnabled}
                onCheckedChange={(v) => {
                  setProxyEnabled(v)
                  if (!v) setProxyRemove(false)
                }}
              />
            </div>
            {proxyEnabled && (
              <>
                <Input
                  placeholder={
                    editing && channel?.proxy_configured
                      ? "已配置，输入新地址覆盖，留空保持不变"
                      : "http://127.0.0.1:7890 或 socks5://user:pass@host:1080"
                  }
                  value={proxyText}
                  disabled={proxyRemove}
                  onChange={(e) => setProxyText(e.target.value)}
                />
                {editing && channel?.proxy_configured && (
                  <label className="flex cursor-pointer items-center gap-2 text-xs">
                    <input
                      type="checkbox"
                      className="size-3.5 accent-[var(--primary)]"
                      checked={proxyRemove}
                      onChange={(e) => {
                        setProxyRemove(e.target.checked)
                        if (e.target.checked) setProxyText("")
                      }}
                    />
                    <span className={proxyRemove ? "text-destructive" : "text-muted-foreground"}>
                      保存时移除已配置的代理（移除后直连上游）
                    </span>
                  </label>
                )}
              </>
            )}
            {editing && channel?.proxy_configured && !proxyEnabled && (
              <p className="text-xs text-destructive">
                开关已关闭：保存后将移除已存储的代理，流量直连上游。
              </p>
            )}
          </div>

          <div className="space-y-1.5">
            <Label>模型映射（可选，每行 对外模型=上游模型；对外模型保存后自动纳入路由）</Label>
            <Textarea
              rows={2}
              placeholder="gpt-4o=gpt-4o-2024-11-20"
              value={mappingText}
              onChange={(e) => setMappingText(e.target.value)}
            />
          </div>
          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-1.5">
              <Label>优先级（越大越优先）</Label>
              <Input type="number" value={priority} onChange={(e) => setPriority(e.target.value)} />
            </div>
            <div className="space-y-1.5">
              <Label>权重（0–1000）</Label>
              <Input type="number" value={weight} onChange={(e) => setWeight(e.target.value)} />
            </div>
          </div>
          <div className="flex items-center gap-2">
            <Switch checked={enabled} onCheckedChange={setEnabled} />
            <Label>启用</Label>
          </div>

          <div className="space-y-3 rounded-md border p-3">
            <div className="flex items-center justify-between">
              <div>
                <Label>渠道自动禁用</Label>
                <p className="text-xs text-muted-foreground">
                  连续命中条件 N 次后停用整个渠道，池内所有密钥一并停止服务，需手动重新启用。
                </p>
              </div>
              <Switch checked={adEnabled} onCheckedChange={setAdEnabled} />
            </div>
            {adEnabled && (
              <div className="space-y-3">
                <div className="grid grid-cols-2 gap-3">
                  <div className="space-y-1.5">
                    <Label className="text-xs">连续失败次数</Label>
                    <Input
                      type="number"
                      value={adThreshold}
                      onChange={(e) => setAdThreshold(e.target.value)}
                    />
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">耗时阈值（秒，0 不检查）</Label>
                    <Input
                      type="number"
                      step="0.1"
                      value={adLatency}
                      onChange={(e) => setAdLatency(e.target.value)}
                    />
                  </div>
                </div>
                <div className="space-y-1.5">
                  <Label className="text-xs">状态码（逗号分隔，如 429, 503）</Label>
                  <Input
                    placeholder="429, 503"
                    value={adCodes}
                    onChange={(e) => setAdCodes(e.target.value)}
                  />
                </div>
                <div className="space-y-1.5">
                  <Label className="text-xs">
                    错误关键字（每行一条，不区分大小写，命中即计入）
                  </Label>
                  <Textarea
                    rows={2}
                    placeholder={"quota\nbilling"}
                    value={adKeywords}
                    onChange={(e) => setAdKeywords(e.target.value)}
                  />
                </div>
              </div>
            )}
          </div>
          <div className="space-y-3 rounded-md border p-3">
            <div className="flex items-center justify-between">
              <div>
                <Label>密钥自动摘除</Label>
                <p className="text-xs text-muted-foreground">
                  连续命中条件 N 次后仅将该密钥移出密钥池，其余密钥继续提供服务；与渠道自动禁用相互独立，池中密钥全部摘除时渠道停用。
                </p>
              </div>
              <Switch checked={keyAdEnabled} onCheckedChange={setKeyAdEnabled} />
            </div>
            {keyAdEnabled && (
              <div className="space-y-3">
                {keyAdIdle && (
                  <p className="text-xs text-destructive">
                    尚未配置状态码或错误关键字，自动摘除不会触发。
                  </p>
                )}
                <div className="grid grid-cols-2 gap-3">
                  <div className="space-y-1.5">
                    <Label className="text-xs">连续失败次数</Label>
                    <Input
                      type="number"
                      value={keyAdThreshold}
                      onChange={(e) => setKeyAdThreshold(e.target.value)}
                    />
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">冷却时长（分钟，0 为需人工启用）</Label>
                    <Input
                      type="number"
                      min="0"
                      max="10080"
                      value={keyCooldown}
                      onChange={(e) => setKeyCooldown(e.target.value)}
                    />
                  </div>
                </div>
                <div className="space-y-1.5">
                  <Label className="text-xs">状态码（逗号分隔，如 401, 403）</Label>
                  <Input
                    placeholder="401, 403"
                    value={keyAdCodes}
                    onChange={(e) => setKeyAdCodes(e.target.value)}
                  />
                </div>
                <div className="space-y-1.5">
                  <Label className="text-xs">
                    错误关键字（每行一条，不区分大小写，命中即计入）
                  </Label>
                  <Textarea
                    rows={2}
                    placeholder={"invalid_api_key\ninsufficient_quota"}
                    value={keyAdKeywords}
                    onChange={(e) => setKeyAdKeywords(e.target.value)}
                  />
                </div>
                <p className="text-xs text-muted-foreground">
                  被摘除的密钥在冷却期满后自动恢复；冷却时长为 0 时须在渠道列表中手动启用。
                </p>
              </div>
            )}
          </div>
          <div className="space-y-3 rounded-md border p-3">
            <div className="flex items-center justify-between gap-3">
              <div>
                <Label>自定义额度查询（可选）</Label>
                <p className="text-xs text-muted-foreground">
                  开启后优先于内置额度接口；仅影响展示，不影响渠道调度。
                </p>
              </div>
              <Switch checked={quotaEnabled} onCheckedChange={setQuotaEnabled} />
            </div>
            {quotaEnabled && (
              <div className="space-y-4">
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <div className="space-y-1.5">
                    <Label className="text-xs">配置方式</Label>
                    <Select
                      value={quotaMode}
                      onValueChange={(v) => {
                        const mode = v as QuotaMode
                        setQuotaMode(mode)
                        setQuotaTestResult(null)
                        setQuotaTestError("")
                        if (mode === "script" && !quotaScript) setQuotaScript(defaultQuotaScript())
                      }}
                    >
                      <SelectTrigger><SelectValue placeholder="请选择" /></SelectTrigger>
                      <SelectContent>
                        <SelectItem value="declarative">表单配置（JSON Pointer）</SelectItem>
                        <SelectItem value="script">脚本配置（JavaScript）</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">查询超时（秒）</Label>
                    <Input
                      type="number"
                      min="1"
                      max="30"
                      value={quotaTimeout}
                      onChange={(e) => setQuotaTimeout(e.target.value)}
                    />
                  </div>
                </div>
                <div className="space-y-1.5">
                  <Label className="text-xs">自动查询间隔（分钟，0 为仅手动）</Label>
                  <Input
                    type="number"
                    min="0"
                    max="1440"
                    value={quotaRefreshInterval}
                    onChange={(e) => setQuotaRefreshInterval(e.target.value)}
                  />
                  <p className="text-xs text-muted-foreground">
                    打开渠道管理页时，按各渠道间隔刷新已到期的额度；不会在后台持续查询。
                  </p>
                </div>
                {quotaMode === "script" ? (
                  <div className="space-y-3">
                    <div className="space-y-1.5">
                      <Label className="text-xs">脚本模板</Label>
                      <Select
                        value={quotaTemplate}
                        onValueChange={(id) => {
                          const template = QUOTA_SCRIPT_TEMPLATES.find((entry) => entry.id === id)
                          if (!template) return
                          setQuotaTemplate(id)
                          setQuotaScript(template.script)
                          setQuotaAuthSource(template.authSource)
                          if (template.authSource !== "custom_key") setQuotaKey("")
                          setQuotaTestResult(null)
                          setQuotaTestError("")
                        }}
                      >
                        <SelectTrigger><SelectValue placeholder="选择模板以填入脚本" /></SelectTrigger>
                        <SelectContent>
                          {([
                            ["custom", "通用与自定义"],
                            ["official", "官方编程套餐"],
                          ] as const).map(([category, label]) => (
                            <SelectGroup key={category}>
                              <SelectLabel>{label}</SelectLabel>
                              {QUOTA_SCRIPT_TEMPLATES.filter((template) => template.category === category).map((template) => (
                                <SelectItem key={template.id} value={template.id}>{template.name}</SelectItem>
                              ))}
                            </SelectGroup>
                          ))}
                        </SelectContent>
                      </Select>
                      {QUOTA_SCRIPT_TEMPLATES.find((entry) => entry.id === quotaTemplate) && (
                        <p className="text-xs text-muted-foreground">
                          {QUOTA_SCRIPT_TEMPLATES.find((entry) => entry.id === quotaTemplate)?.description}
                        </p>
                      )}
                      {QUOTA_SCRIPT_TEMPLATES.find((entry) => entry.id === quotaTemplate)?.category === "official" && (
                        <p className="text-xs text-muted-foreground">
                          官方模板固定请求官方额度域名，只复用当前渠道密钥，不使用 OAuth 或浏览器 Cookie。
                        </p>
                      )}
                    </div>
                    <div className="space-y-1.5">
                      <Label className="text-xs">鉴权变量来源</Label>
                      <Select
                        value={quotaAuthSource}
                        onValueChange={(v) => {
                          setQuotaAuthSource(v as QuotaAuthSource)
                          if (v !== "custom_key") setQuotaKey("")
                          setQuotaTestResult(null)
                        }}
                      >
                        <SelectTrigger><SelectValue /></SelectTrigger>
                        <SelectContent>
                          <SelectItem value="none">无鉴权</SelectItem>
                          <SelectItem value="channel_key">复用渠道密钥（{"{{apiKey}}" }）</SelectItem>
                          <SelectItem value="custom_key">独立加密 Key（{"{{quotaKey}}" }）</SelectItem>
                        </SelectContent>
                      </Select>
                    </div>
                    {quotaAuthSource === "custom_key" && (
                      <div className="space-y-1.5">
                        <Label className="text-xs">独立鉴权 Key</Label>
                        <Input
                          type="password"
                          autoComplete="new-password"
                          placeholder={channel?.quota_key_configured ? "已配置，留空保持不变" : "至少 8 个字符"}
                          value={quotaKey}
                          onChange={(e) => setQuotaKey(e.target.value)}
                        />
                        <p className="text-xs text-muted-foreground">加密存储，不会回显。</p>
                      </div>
                    )}
                    <div className="space-y-1.5">
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <Label className="text-xs">额度查询脚本</Label>
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          onClick={() => {
                            setQuotaScript((current) => formatQuotaScript(current))
                            setQuotaTemplate("")
                          }}
                        >
                          <WandSparkles /> 格式化
                        </Button>
                      </div>
                      <Textarea
                        rows={16}
                        spellCheck={false}
                        className="font-mono text-xs leading-relaxed"
                        value={quotaScript}
                        onChange={(e) => {
                          setQuotaScript(e.target.value)
                          setQuotaTemplate("")
                          setQuotaTestResult(null)
                        }}
                      />
                      <p className="text-xs text-muted-foreground">
                        可用变量：<code>{"{{baseUrl}}"}</code>、<code>{"{{apiKey}}"}</code>、<code>{"{{quotaKey}}"}</code>。
                        脚本在隔离环境执行，仅支持 GET / POST，不能访问网络、文件或系统 API。
                      </p>
                    </div>
                    <div className="flex flex-wrap items-center gap-2">
                      <Button type="button" variant="outline" disabled={quotaTest.isPending} onClick={runQuotaTest}>
                        <Braces className={quotaTest.isPending ? "animate-pulse" : undefined} />
                        {quotaTest.isPending ? "测试中…" : "测试脚本"}
                      </Button>
                      <span className="text-xs text-muted-foreground">测试不会保存配置或更新额度缓存。</span>
                    </div>
                    {quotaTestError && <p className="text-xs text-destructive">{quotaTestError}</p>}
                    {quotaTestResult && (
                      <div className="space-y-2 rounded-md border bg-muted/20 p-3">
                        <p className="text-xs font-medium">测试结果（未保存）</p>
                        <SnapshotDetails snapshot={quotaTestResult} />
                      </div>
                    )}
                  </div>
                ) : (
                  <>
                <div className="space-y-1.5">
                  <Label className="text-xs">查询地址</Label>
                  <Input
                    placeholder="https://quota.example.com/api/balance"
                    value={quotaURL}
                    onChange={(e) => setQuotaURL(e.target.value)}
                  />
                  <p className="text-xs text-muted-foreground">支持查询参数；不要在 URL 中放置密钥。</p>
                </div>
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <div className="space-y-1.5">
                    <Label className="text-xs">请求方法</Label>
                    <Select value={quotaMethod} onValueChange={(v) => setQuotaMethod(v as "GET" | "POST")}>
                      <SelectTrigger>
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="GET">GET</SelectItem>
                        <SelectItem value="POST">POST</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="space-y-1.5">
                    <Label className="text-xs">鉴权方式</Label>
                    <Select
                      value={quotaAuthSource}
                      onValueChange={(v) => {
                        setQuotaAuthSource(v as QuotaAuthSource)
                        if (v !== "custom_key") setQuotaKey("")
                      }}
                    >
                      <SelectTrigger>
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="none">无鉴权</SelectItem>
                        <SelectItem value="channel_key">复用渠道密钥</SelectItem>
                        <SelectItem value="custom_key">独立加密 Key</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>
                </div>
                {quotaAuthSource !== "none" && (
                  <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                    <div className="space-y-1.5">
                      <Label className="text-xs">鉴权头名称</Label>
                      <Input
                        placeholder="Authorization 或 X-API-Key"
                        value={quotaAuthHeader}
                        onChange={(e) => setQuotaAuthHeader(e.target.value)}
                      />
                    </div>
                    <div className="space-y-1.5">
                      <Label className="text-xs">鉴权前缀</Label>
                      <Input
                        placeholder="Bearer "
                        value={quotaAuthPrefix}
                        onChange={(e) => setQuotaAuthPrefix(e.target.value)}
                      />
                      <p className="text-xs text-muted-foreground">
                        按原样拼接；使用 Bearer 时请填写「Bearer 」（含尾部空格）。
                      </p>
                    </div>
                  </div>
                )}
                {quotaAuthSource === "custom_key" && (
                  <div className="space-y-1.5">
                    <Label className="text-xs">独立鉴权 Key</Label>
                    <Input
                      type="password"
                      autoComplete="new-password"
                      placeholder={channel?.quota_key_configured ? "已配置，留空保持不变" : "至少 8 个字符"}
                      value={quotaKey}
                      onChange={(e) => setQuotaKey(e.target.value)}
                    />
                    <p className="text-xs text-muted-foreground">加密存储，不会回显。</p>
                  </div>
                )}
                <div className="space-y-1.5">
                  <Label className="text-xs">自定义请求头（每行 名称=值，可选）</Label>
                  <Textarea
                    rows={2}
                    placeholder={"X-Tenant=acme\nAccept-Language=zh-CN"}
                    value={quotaHeadersText}
                    onChange={(e) => setQuotaHeadersText(e.target.value)}
                  />
                </div>
                {quotaMethod === "POST" && (
                  <div className="space-y-1.5">
                    <Label className="text-xs">JSON 请求体（可选）</Label>
                    <Textarea
                      rows={3}
                      placeholder={'{"period":"month"}'}
                      value={quotaBody}
                      onChange={(e) => setQuotaBody(e.target.value)}
                    />
                  </div>
                )}
                <div className="space-y-3">
                  <div className="flex items-center justify-between gap-3">
                    <div>
                      <Label className="text-xs">额度取值项</Label>
                      <p className="text-xs text-muted-foreground">
                        使用 JSON Pointer，如 /data/balance、/data/items/0/remaining。
                      </p>
                    </div>
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      disabled={quotaItems.length >= 20}
                      onClick={() => setQuotaItems((current) => [...current, emptyQuotaItem()])}
                    >
                      <Plus />
                      添加
                    </Button>
                  </div>
                  {quotaItems.map((item, index) => {
                    const update = (patch: Partial<QuotaItemForm>) => {
                      setQuotaItems((current) =>
                        current.map((entry, itemIndex) => (itemIndex === index ? { ...entry, ...patch } : entry)),
                      )
                    }
                    return (
                      <div key={index} className="space-y-3 rounded-md border bg-muted/20 p-3">
                        <div className="flex items-center justify-between gap-2">
                          <p className="text-xs font-medium">额度项 {index + 1}</p>
                          <Button
                            type="button"
                            variant="ghost"
                            size="icon"
                            aria-label={`移除额度项 ${index + 1}`}
                            onClick={() => setQuotaItems((current) => current.filter((_, itemIndex) => itemIndex !== index))}
                          >
                            <Trash2 />
                          </Button>
                        </div>
                        <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                          <div className="space-y-1.5">
                            <Label className="text-xs">标识</Label>
                            <Input placeholder="balance" value={item.key} onChange={(e) => update({ key: e.target.value })} />
                          </div>
                          <div className="space-y-1.5">
                            <Label className="text-xs">标签</Label>
                            <Input placeholder="账户余额" value={item.label} onChange={(e) => update({ label: e.target.value })} />
                          </div>
                          <div className="space-y-1.5">
                            <Label className="text-xs">单位</Label>
                            <Input placeholder="USD" value={item.unit} onChange={(e) => update({ unit: e.target.value })} />
                          </div>
                        </div>
                        <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                          <div className="space-y-1.5">
                            <Label className="text-xs">范围（可选）</Label>
                            <Input placeholder="账户" value={item.scope} onChange={(e) => update({ scope: e.target.value })} />
                          </div>
                          <div className="space-y-1.5">
                            <Label className="text-xs">窗口</Label>
                            <Select
                              value={item.window || "none"}
                              onValueChange={(v) => update({ window: v === "none" ? "" : v })}
                            >
                              <SelectTrigger>
                                <SelectValue />
                              </SelectTrigger>
                              <SelectContent>
                                <SelectItem value="none">不指定</SelectItem>
                                <SelectItem value="minute">每分钟</SelectItem>
                                <SelectItem value="day">每日</SelectItem>
                                <SelectItem value="month">每月</SelectItem>
                              </SelectContent>
                            </Select>
                          </div>
                          <div className="space-y-1.5">
                            <Label className="text-xs">除数</Label>
                            <Input
                              type="number"
                              min="0"
                              step="any"
                              value={item.divisor}
                              onChange={(e) => update({ divisor: e.target.value })}
                            />
                          </div>
                        </div>
                        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                          <div className="space-y-1.5">
                            <Label className="text-xs">剩余额度路径</Label>
                            <Input placeholder="/data/remaining" value={item.remaining_path} onChange={(e) => update({ remaining_path: e.target.value })} />
                          </div>
                          <div className="space-y-1.5">
                            <Label className="text-xs">总额度路径</Label>
                            <Input placeholder="/data/limit" value={item.limit_path} onChange={(e) => update({ limit_path: e.target.value })} />
                          </div>
                          <div className="space-y-1.5">
                            <Label className="text-xs">已使用路径</Label>
                            <Input placeholder="/data/used" value={item.used_path} onChange={(e) => update({ used_path: e.target.value })} />
                          </div>
                          <div className="space-y-1.5">
                            <Label className="text-xs">不限量标记路径</Label>
                            <Input placeholder="/data/unlimited" value={item.unlimited_path} onChange={(e) => update({ unlimited_path: e.target.value })} />
                          </div>
                          <div className="space-y-1.5 sm:col-span-2">
                            <Label className="text-xs">重置时间路径（RFC3339 或 Unix 秒）</Label>
                            <Input placeholder="/data/reset_at" value={item.reset_path} onChange={(e) => update({ reset_path: e.target.value })} />
                          </div>
                        </div>
                      </div>
                    )
                  })}
                </div>
                  </>
                )}
              </div>
            )}
            {editing && channel?.quota_config.enabled && !quotaEnabled && (
              <p className="text-xs text-destructive">开关已关闭：保存后将移除自定义额度查询配置。</p>
            )}
          </div>
          {errors.length > 0 && (
            <ul className="rounded-md border border-destructive/40 bg-destructive/5 p-3 text-xs text-destructive">
              {errors.map((msg) => (
                <li key={msg}>{msg}</li>
              ))}
            </ul>
          )}
          <DialogFooter>
            <Button type="submit" disabled={mutation.isPending}>
              {mutation.isPending ? "保存中…" : "保存"}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
