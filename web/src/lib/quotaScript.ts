import type { QuotaAuthSource, QuotaConfig } from "@/lib/api/types"

export interface QuotaScriptTemplate {
  id: string
  name: string
  description: string
  category: "custom" | "official"
  authSource: QuotaAuthSource
  script: string
}

function zhipuQuotaScript(url: string, planName: string) {
  return `({
  request: {
    url: "${url}",
    method: "GET",
    headers: { Authorization: "{{apiKey}}", "Accept-Language": "en-US,en" }
  },
  extractor: function (response) {
    var body = response.body || {};
    if (body.success !== true || !body.data) return { isValid: false };
    var data = body.data;
    var fiveHour = null;
    var weekly = null;
    var other = [];
    var limits = Array.isArray(data.limits) ? data.limits : [];
    for (var i = 0; i < limits.length; i++) {
      var item = limits[i];
      var type = String(item.type || "").toUpperCase();
      if (type !== "TOKENS_LIMIT" && type !== "CREDIT_LIMIT") continue;
      var used = Number(item.percentage);
      if (!isFinite(used)) continue;
      var result = {
        isValid: true, total: 100, used: used, remaining: 100 - used, unit: "%",
        reset_at: item.nextResetTime ? Number(item.nextResetTime) / 1000 : null
      };
      if (item.unit === 3 && !fiveHour) fiveHour = result;
      else if (item.unit === 6 && !weekly) weekly = result;
      else other.push(result);
    }
    other.sort(function (a, b) { return (a.reset_at || 0) - (b.reset_at || 0); });
    var noReset = other.filter(function (r) { return !r.reset_at; });
    var withReset = other.filter(function (r) { return !!r.reset_at; });
    if (!fiveHour && noReset.length > 0) fiveHour = noReset.shift();
    for (var j = 0; j < withReset.length; j++) {
      if (!fiveHour) fiveHour = withReset[j];
      else if (!weekly) weekly = withReset[j];
    }
    if (!weekly && noReset.length > 0) weekly = noReset.shift();
    var items = [];
    if (fiveHour) {
      fiveHour.label = "5 小时窗口"; fiveHour.window = "hour";
      fiveHour.planName = data.level || "${planName}"; items.push(fiveHour);
    }
    if (weekly) {
      weekly.label = "每周窗口"; weekly.window = "week";
      weekly.planName = data.level || "${planName}"; items.push(weekly);
    }
    return items.length ? items : { isValid: false };
  }
})`
}

export const QUOTA_SCRIPT_TEMPLATES: QuotaScriptTemplate[] = [
  {
    id: "custom",
    name: "自定义脚本",
    description: "从空白结构开始，自行适配上游响应",
    category: "custom",
    authSource: "none",
    script: `({
  request: {
    url: "{{baseUrl}}/quota",
    method: "GET",
    headers: {}
  },
  extractor: function (response) {
    const data = response.body.data ?? response.body
    return {
      isValid: true,
      remaining: data.remaining,
      unit: "USD"
    }
  }
})`,
  },
  {
    id: "generic",
    name: "通用余额接口",
    description: "适配 remaining / balance 字段，复用渠道 Key",
    category: "custom",
    authSource: "channel_key",
    script: `({
  request: {
    url: "{{baseUrl}}/quota",
    method: "GET",
    headers: {
      Authorization: "Bearer {{apiKey}}"
    }
  },
  extractor: function (response) {
    const data = response.body.data ?? response.body
    const remaining = data.remaining ?? data.balance
    return {
      isValid: typeof remaining === "number",
      remaining: remaining,
      total: data.total ?? data.limit,
      used: data.used,
      unit: data.unit ?? "USD",
      planName: data.plan_name ?? "",
      extra: data.extra ?? ""
    }
  }
})`,
  },
  {
    id: "newapi",
    name: "NewAPI",
    description: "查询 /api/usage/token，自动换算无限额度",
    category: "custom",
    authSource: "channel_key",
    script: `({
  request: {
    url: "{{baseUrl}}".replace(/^(https?:\/\/[^/?#]+).*$/i, "$1") + "/api/usage/token",
    method: "GET",
    headers: {
      Authorization: "Bearer {{apiKey}}"
    }
  },
  extractor: function (response) {
    const data = response.body.data ?? {}
    if (!response.body.success) return { isValid: false }
    return {
      isValid: true,
      unlimited: data.unlimited_quota === true,
      remaining: data.unlimited_quota ? null : data.total_available / 500000,
      unit: "USD",
      extra: data.username ? "账户：" + data.username : ""
    }
  }
})`,
  },
  {
    id: "sub2api",
    name: "Sub2API",
    description: "查询 /v1/usage 剩余额度",
    category: "custom",
    authSource: "channel_key",
    script: `({
  request: {
    url: "{{baseUrl}}".replace(/^(https?:\/\/[^/?#]+).*$/i, "$1") + "/v1/usage",
    method: "GET",
    headers: {
      Authorization: "Bearer {{apiKey}}"
    }
  },
  extractor: function (response) {
    const data = response.body.data ?? response.body
    return {
      isValid: true,
      remaining: data.remaining,
      total: data.total,
      used: data.used,
      unit: data.unit ?? "USD",
      planName: data.plan_name ?? "",
      extra: data.extra ?? ""
    }
  }
})`,
  },
  {
    id: "official-kimi",
    name: "官方套餐 · Kimi For Coding",
    description: "查询官方 5 小时与每周窗口，仅向 api.kimi.com 发送渠道 Key",
    category: "official",
    authSource: "channel_key",
    script: `({
  request: {
    url: "https://api.kimi.com/coding/v1/usages",
    method: "GET",
    headers: { Authorization: "Bearer {{apiKey}}" }
  },
  extractor: function (response) {
    var body = response.body || {};
    var items = [];
    function percentage(label, limit, remaining, resetTime, window) {
      var total = Number(limit);
      var left = Number(remaining);
      if (!isFinite(total) || !isFinite(left) || total <= 0) return;
      var used = Math.max(0, Math.min(100, (total - left) / total * 100));
      items.push({
        isValid: true, label: label, planName: "Kimi For Coding",
        total: 100, used: used, remaining: 100 - used, unit: "%", window: window,
        reset_at: resetTime ? Number(resetTime) / 1000 : null
      });
    }
    var limits = Array.isArray(body.limits) ? body.limits : [];
    for (var i = 0; i < limits.length; i++) {
      var detail = limits[i].detail;
      if (detail) percentage("5 小时窗口", detail.limit, detail.remaining, detail.resetTime, "hour");
    }
    if (body.usage) percentage("每周窗口", body.usage.limit, body.usage.remaining, body.usage.resetTime, "week");
    return items.length ? items : { isValid: false };
  }
})`,
  },
  {
    id: "official-zhipu-cn",
    name: "官方套餐 · 智谱 GLM（国内）",
    description: "查询 open.bigmodel.cn 的 5 小时与每周额度，Key 不加 Bearer 前缀",
    category: "official",
    authSource: "channel_key",
    script: zhipuQuotaScript(
      "https://open.bigmodel.cn/api/monitor/usage/quota/limit",
      "智谱 GLM Coding Plan",
    ),
  },
  {
    id: "official-zhipu-global",
    name: "官方套餐 · 智谱 GLM（国际）",
    description: "查询 api.z.ai 的 5 小时与每周额度，Key 不加 Bearer 前缀",
    category: "official",
    authSource: "channel_key",
    script: zhipuQuotaScript(
      "https://api.z.ai/api/monitor/usage/quota/limit",
      "Zhipu GLM Coding Plan",
    ),
  },
  {
    id: "official-minimax",
    name: "官方套餐 · MiniMax",
    description: "按渠道域名选择国内或国际官方额度接口，展示 5 小时与每周窗口",
    category: "official",
    authSource: "channel_key",
    script: `({
  request: {
    url: "{{baseUrl}}".indexOf("minimax.io") >= 0
      ? "https://api.minimax.io/v1/api/openplatform/coding_plan/remains"
      : "https://api.minimaxi.com/v1/api/openplatform/coding_plan/remains",
    method: "GET",
    headers: { Authorization: "Bearer {{apiKey}}" }
  },
  extractor: function (response) {
    var body = response.body || {};
    if (body.base_resp && body.base_resp.status_code !== 0) return { isValid: false };
    var models = Array.isArray(body.model_remains) ? body.model_remains : [];
    var general = null;
    for (var i = 0; i < models.length; i++) {
      if (models[i].model_name === "general") { general = models[i]; break; }
    }
    if (!general) return { isValid: false };
    var items = [];
    function remainingWindow(label, remaining, endTime, window) {
      var left = Number(remaining);
      if (!isFinite(left)) return;
      items.push({
        isValid: true, label: label, planName: "MiniMax Coding Plan",
        total: 100, used: 100 - left, remaining: left, unit: "%", window: window,
        reset_at: endTime ? Number(endTime) / 1000 : null
      });
    }
    remainingWindow("5 小时窗口", general.current_interval_remaining_percent, general.end_time, "hour");
    if (general.current_weekly_status === 1 || general.current_weekly_status === 2) {
      remainingWindow("每周窗口", general.current_weekly_remaining_percent, general.weekly_end_time, "week");
    }
    return items.length ? items : { isValid: false };
  }
})`,
  },
  {
    id: "official-opencode-go",
    name: "官方套餐 · OpenCode Go",
    description: "查询官方滚动 5 小时、每周与每月额度",
    category: "official",
    authSource: "channel_key",
    script: `({
  request: {
    url: "https://opencode.ai/zen/go/v1/usage",
    method: "GET",
    headers: { Authorization: "Bearer {{apiKey}}" }
  },
  extractor: function (response) {
    var usage = (response.body || {}).usage || {};
    var windows = [
      ["rolling", "5 小时窗口", "hour"],
      ["weekly", "每周窗口", "week"],
      ["monthly", "每月窗口", "month"]
    ];
    var items = [];
    for (var i = 0; i < windows.length; i++) {
      var key = windows[i][0];
      var value = usage[key];
      var used = Number(value && value.percent);
      if (!value || !isFinite(used)) continue;
      items.push({
        isValid: true, label: windows[i][1], planName: "OpenCode Go",
        total: 100, used: used, remaining: 100 - used, unit: "%", window: windows[i][2],
        reset_at: used > 0 && value.resetsAt ? value.resetsAt : null
      });
    }
    return items.length ? items : { isValid: false };
  }
})`,
  },
  {
    id: "official-ollama-cloud",
    name: "官方套餐 · Ollama Cloud",
    description: "查询官方包含额度，兼容按月余额与旧版会话/每周窗口",
    category: "official",
    authSource: "channel_key",
    script: `({
  request: {
    url: "https://ollama.com/api/balance",
    method: "GET",
    headers: { Authorization: "Bearer {{apiKey}}" }
  },
  extractor: function (response) {
    var included = (response.body || {}).included || {};
    var balance = Number(included.balance_usd);
    var allowance = Number(included.allowance_usd);
    if (isFinite(balance) && isFinite(allowance) && allowance > 0) {
      return {
        isValid: true, label: "本期包含额度", planName: "Ollama Cloud",
        total: allowance, used: Math.max(0, allowance - balance), remaining: balance,
        unit: "USD", window: "month",
        reset_at: included.period && included.period.until ? included.period.until : null
      };
    }
    var items = [];
    var windows = [["session", "会话窗口", "hour"], ["weekly", "每周窗口", "week"]];
    for (var i = 0; i < windows.length; i++) {
      var value = included[windows[i][0]];
      var remaining = Number(value && value.remaining_percent);
      if (!value || !isFinite(remaining)) continue;
      items.push({
        isValid: true, label: windows[i][1], planName: "Ollama Cloud",
        total: 100, used: 100 - remaining, remaining: remaining, unit: "%",
        window: windows[i][2], reset_at: value.resets_at || null
      });
    }
    return items.length ? items : { isValid: false };
  }
})`,
  },
  {
    id: "official-mimo",
    name: "官方套餐 · 小米 MiMo Token Plan",
    description: "使用 tp- 开头 Key 查询本期积分总额、已用与剩余",
    category: "official",
    authSource: "channel_key",
    script: `({
  request: {
    url: "https://token-plan-cn.xiaomimimo.com/v1/platform/token_plan",
    method: "GET",
    headers: { Authorization: "Bearer {{apiKey}}" }
  },
  extractor: function (response) {
    var quota = (response.body || {}).quota || {};
    var total = Number(quota.total_credits);
    var used = Number(quota.used_credits);
    var remaining = Number(quota.remaining_credits);
    if (!isFinite(total) || total <= 0 || !isFinite(used)) return { isValid: false };
    if (!isFinite(remaining)) remaining = Math.max(0, total - used);
    var reset = (response.body || {}).period && response.body.period.end_at;
    if (typeof reset === "string" && reset.indexOf("T") < 0) reset = reset.replace(" ", "T") + "Z";
    return {
      isValid: true, label: "本期套餐积分", planName: "MiMo Token Plan",
      total: total, used: used, remaining: remaining, unit: "credits", reset_at: reset || null
    };
  }
})`,
  },
  {
    id: "token-plan",
    name: "通用 Token 套餐",
    description: "使用独立加密 Key 查询套餐余额",
    category: "custom",
    authSource: "custom_key",
    script: `({
  request: {
    url: "{{baseUrl}}/api/token/plan",
    method: "GET",
    headers: {
      Authorization: "Bearer {{quotaKey}}"
    }
  },
  extractor: function (response) {
    const data = response.body.data ?? response.body
    return {
      isValid: true,
      remaining: data.remaining,
      total: data.total,
      used: data.used,
      unit: data.unit ?? "USD",
      planName: data.plan_name ?? data.name ?? "",
      extra: data.extra ?? ""
    }
  }
})`,
  },
]

export function defaultQuotaScript() {
  return QUOTA_SCRIPT_TEMPLATES[0].script
}

export function formatQuotaScript(source: string): string {
  const lines = source.replace(/\r\n?/g, "\n").split("\n")
  const output: string[] = []
  let indent = 0
  let quote = ""
  let escaped = false
  let blockComment = false

  for (const raw of lines) {
    const trimmed = raw.trim()
    if (quote || blockComment || !trimmed) {
      output.push(raw.trimEnd())
    } else {
      const lineIndent = Math.max(0, indent - (/^[}\]]/.test(trimmed) ? 1 : 0))
      output.push("  ".repeat(lineIndent) + trimmed)
    }

    if (quote) {
      for (const char of raw) {
        if (escaped) escaped = false
        else if (char === "\\") escaped = true
        else if (char === quote) quote = ""
      }
      continue
    }

    let stringQuote = ""
    let stringEscaped = false
    for (let i = 0; i < raw.length; i += 1) {
      const char = raw[i]
      const next = raw[i + 1]
      if (stringQuote) {
        if (stringEscaped) stringEscaped = false
        else if (char === "\\") stringEscaped = true
        else if (char === stringQuote) stringQuote = ""
        continue
      }
      if (blockComment) {
        if (char === "*" && next === "/") {
          blockComment = false
          i += 1
        }
        continue
      }
      if (char === "/" && next === "/") break
      if (char === "/" && next === "*") {
        blockComment = true
        i += 1
        continue
      }
      if (char === '"' || char === "'" || char === "`") {
        stringQuote = char
      } else if (char === "{" || char === "[") {
        indent += 1
      } else if (char === "}" || char === "]") {
        indent = Math.max(0, indent - 1)
      }
    }
    if (stringQuote) {
      quote = stringQuote
      escaped = stringEscaped
    }
  }
  return output.join("\n").trim()
}

export function quotaScriptProblems(config: QuotaConfig, hasStoredKey: boolean, suppliedKey: string): string[] {
  const problems: string[] = []
  if (!Number.isInteger(config.timeout_seconds) || config.timeout_seconds < 1 || config.timeout_seconds > 30) {
    problems.push("脚本超时须为 1–30 秒的整数")
  }
  if (!Number.isInteger(config.refresh_interval_minutes) || config.refresh_interval_minutes < 0 || config.refresh_interval_minutes > 1440) {
    problems.push("自动查询间隔须为 0–1440 分钟的整数")
  }
  if (!config.script.trim() || config.script.length > 32768) {
    problems.push("额度脚本须为 1–32768 字符")
  }
  for (const match of config.script.matchAll(/\{\{([^{}]+)\}\}/g)) {
    const variable = match[1]
    if (!["baseUrl", "apiKey", "quotaKey"].includes(variable)) {
      problems.push(`脚本包含不支持的变量：{{${variable}}}`)
    }
    if (variable === "apiKey" && config.auth_source !== "channel_key") {
      problems.push("使用 {{apiKey}} 时须选择“复用渠道 API Key”")
    }
    if (variable === "quotaKey" && config.auth_source !== "custom_key") {
      problems.push("使用 {{quotaKey}} 时须选择“独立加密 Key”")
    }
  }
  if (config.auth_source === "custom_key" && config.script.includes("{{quotaKey}}") && !hasStoredKey && !suppliedKey) {
    problems.push("自定义鉴权 Key 至少 8 个字符")
  }
  return problems
}
