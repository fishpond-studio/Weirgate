import { useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { RefreshCw } from "lucide-react"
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
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/Select"
import { Switch } from "@/components/ui/Switch"
import { Textarea } from "@/components/ui/Textarea"
import {
  createChannel,
  fetchUpstreamModels,
  testTransientChannel,
  updateChannel,
} from "@/lib/api/channels"
import type { Channel, ChannelTestResult, ChannelType } from "@/lib/api/types"
import { cn, errorMessage } from "@/lib/utils"

const NAME_PATTERN = /^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/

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

  const [name, setName] = useState(channel?.name ?? "")
  const [type, setType] = useState<ChannelType>(channel?.type ?? "openai")
  const [baseURL, setBaseURL] = useState(channel?.base_url ?? "")
  const [apiKey, setAPIKey] = useState("")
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

  const [proxyEnabled, setProxyEnabled] = useState(channel?.proxy_configured ?? false)
  const [proxyText, setProxyText] = useState("")
  // Explicit removal of a stored proxy: ON + empty input means "keep", so
  // deleting needs its own action that sends proxy_url: "".
  const [proxyRemove, setProxyRemove] = useState(false)

  const [fetched, setFetched] = useState<string[] | null>(null)
  const [fetchError, setFetchError] = useState("")
  const [testModel, setTestModel] = useState("")
  const [testResult, setTestResult] = useState<ChannelTestResult | null>(null)
  const [testError, setTestError] = useState("")

  const models = parseModels(modelsText)
  const protocol = PROTOCOLS.find((p) => p.value === type) ?? PROTOCOLS[0]

  const fetchModels = useMutation({
    mutationFn: () =>
      fetchUpstreamModels({
        type,
        base_url: baseURL.trim(),
        api_key: apiKey,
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
        api_key: apiKey,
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
          ...(apiKey !== "" ? { api_key: apiKey } : {}),
        })
      }
      return createChannel({ ...common, type, api_key: apiKey })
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
    if (!editing && apiKey.length < 8) problems.push("API Key 至少 8 个字符")
    if (editing && apiKey !== "" && apiKey.length < 8) problems.push("API Key 至少 8 个字符")
    const parsed = parseModels(modelsText)
    if (parsed.length === 0) problems.push("模型列表不能为空")
    if (parsed.some((m) => m.length > 255)) problems.push("单个模型名不能超过 255 字符")
    let mapping: Record<string, string> = {}
    try {
      mapping = parseMapping(mappingText)
    } catch (err) {
      problems.push(errorMessage(err))
    }
    for (const key of Object.keys(mapping)) {
      if (!parsed.includes(key)) problems.push(`模型映射的键「${key}」不在模型列表中`)
    }
    const w = Number(weight)
    if (!Number.isInteger(w) || w < 0 || w > 1000) problems.push("权重须为 0–1000 的整数")
    const p = Number(priority)
    if (!Number.isInteger(p) || p < 0) problems.push("优先级须为非负整数")
    const auto = parseAutoDisable()
    if (!Number.isInteger(auto.threshold) || auto.threshold < 1 || auto.threshold > 1000) {
      problems.push("自动禁用阈值须为 1–1000 的整数")
    }
    if (Number.isNaN(auto.latency_seconds) || auto.latency_seconds < 0 || auto.latency_seconds > 3600) {
      problems.push("耗时阈值须为 0–3600 秒（0 表示不检查）")
    }
    if (auto.status_codes.some((c) => !Number.isInteger(c) || c < 100 || c > 599)) {
      problems.push("状态码须为 100–599 的整数")
    }
    if (auto.keywords.some((k) => k.length > 128)) {
      problems.push("关键字单条不能超过 128 字符")
    }
    if (
      proxyEnabled &&
      !proxyRemove &&
      proxyText.trim() !== "" &&
      !/^(https?|socks5h?):\/\/.+/.test(proxyText.trim())
    ) {
      problems.push("代理须为 http/https/socks5/socks5h URL，如 socks5://127.0.0.1:1080")
    }
    setErrors(problems)
    if (problems.length === 0) mutation.mutate()
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-xl">
        <DialogHeader>
          <DialogTitle>{editing ? `编辑渠道 · ${channel.name}` : "新建渠道"}</DialogTitle>
          <DialogDescription>
            {editing ? "API Key 留空表示保持不变。" : "配置上游协议、地址与可用模型。"}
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
          <div className="space-y-1.5">
            <Label>API Key</Label>
            <Input
              type="password"
              autoComplete="new-password"
              placeholder={editing ? "留空保持不变" : "上游密钥"}
              value={apiKey}
              onChange={(e) => setAPIKey(e.target.value)}
            />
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
                编辑态获取模型与测活使用已保存的密钥/代理，无需重新填写。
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
                    apiKey.length < 8 ||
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
            <Label>模型映射（可选，每行 对外模型=上游模型）</Label>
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
                <Label>自动禁用</Label>
                <p className="text-xs text-muted-foreground">
                  连续命中条件 N 次后停用渠道，需手动重新启用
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
