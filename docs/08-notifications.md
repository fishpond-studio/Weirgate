# 08 · 通知推送

把用量汇总和告警推送到 IM。设计上借鉴 new-api 的"统一入口 + 按类型分派"。

## 1. 接口定义

```go
// internal/notify/notifier.go

type Notifier interface {
    Name() string
    Send(ctx context.Context, msg Message) error
}

type Message struct {
    Title    string
    Markdown string
    Severity Severity
}

type Severity string

const (
    SeverityInfo     Severity = "info"
    SeverityWarning  Severity = "warning"
    SeverityCritical Severity = "critical"
)
```

**为什么用 `Markdown` 而不是结构化字段**

各 IM 的富文本格式差异大（Telegram 用 MarkdownV2、飞书用 lark_md、企微用 markdown）。让调用方给 Markdown，各适配器按自己支持的语法做转换，比定义一套抽象 AST 简单得多。

## 2. 各渠道实现

### 2.1 Telegram

```go
type TelegramNotifier struct {
    BotToken string
    ChatID   string
    client   *http.Client
}

func (n *TelegramNotifier) Name() string { return "telegram" }

func (n *TelegramNotifier) Send(ctx context.Context, msg Message) error {
    payload := map[string]any{
        "chat_id":    n.ChatID,
        "text":       formatTelegram(msg),
        "parse_mode": "MarkdownV2",
        "disable_web_page_preview": true,
    }
    body, _ := json.Marshal(payload)

    url := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", n.BotToken)
    req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
    if err != nil {
        return err
    }
    req.Header.Set("Content-Type", "application/json")

    resp, err := n.client.Do(req)
    if err != nil {
        return err
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
        return fmt.Errorf("telegram api returned %d: %s", resp.StatusCode, b)
    }
    return nil
}
```

**注意**：`MarkdownV2` 对特殊字符要求转义（`_ * [ ] ( ) ~ ` > # + - = | { } . !`）。需要转义函数：

```go
var telegramEscaper = strings.NewReplacer(
    "_", `\_`, "*", `\*`, "[", `\[`, "]", `\]`,
    "(", `\(`, ")", `\)`, "~", `\~`, "`", "\\`",
    ">", `\>`, "#", `\#`, "+", `\+`, "-", `\-`,
    "=", `\=`, "|", `\|`, "{", `\{`, "}", `\}`,
    ".", `\.`, "!", `\!`,
)
```

或者直接用 `parse_mode: "HTML"`，转义更简单（只需转 `<`、`>`、`&`）。

### 2.2 飞书（Lark）

```go
type FeishuNotifier struct {
    WebhookURL string
    Secret     string  // 可选，用于签名校验
    client     *http.Client
}

func (n *FeishuNotifier) Send(ctx context.Context, msg Message) error {
    payload := map[string]any{
        "msg_type": "interactive",
        "card": map[string]any{
            "header": map[string]any{
                "title": map[string]string{
                    "tag":    "plain_text",
                    "content": msg.Title,
                },
                "template": feishuTemplate(msg.Severity),
            },
            "elements": []map[string]any{
                {
                    "tag":  "markdown",
                    "content": msg.Markdown,
                },
            },
        },
    }

    // 如果配置了 secret，计算签名
    if n.Secret != "" {
        timestamp := strconv.FormatInt(time.Now().Unix(), 10)
        sign := feishuSign(timestamp, n.Secret)
        payload["timestamp"] = timestamp
        payload["sign"] = sign
    }

    // ... 发送
}

func feishuSign(timestamp, secret string) string {
    // 飞书签名算法：HmacSHA256(key=timestamp+"\n"+secret, msg="")
    // 具体见官方文档
}
```

**卡片模板颜色**：

| Severity | 飞书 template |
|---|---|
| `info` | `blue` |
| `warning` | `orange` |
| `critical` | `red` |

### 2.3 企业微信

```go
type WecomNotifier struct {
    WebhookURL string
    client     *http.Client
}

func (n *WecomNotifier) Send(ctx context.Context, msg Message) error {
    payload := map[string]any{
        "msgtype": "markdown",
        "markdown": map[string]string{
            "content": fmt.Sprintf("### %s\n%s", msg.Title, msg.Markdown),
        },
    }
    // ... 发送
}
```

**注意**：企微 markdown 不支持大部分 HTML，只支持有限的语法（`**bold**`、`[link](url)`、`> quote`、`<font color="info">`）。需要做格式转换。

### 2.4 Slack

```go
type SlackNotifier struct {
    WebhookURL string
    client     *http.Client
}

func (n *SlackNotifier) Send(ctx context.Context, msg Message) error {
    payload := map[string]any{
        "text": msg.Title,
        "blocks": []map[string]any{
            {
                "type": "header",
                "text": map[string]string{"type": "plain_text", "text": msg.Title},
            },
            {
                "type": "section",
                "text": map[string]string{"type": "mrkdwn", "text": msg.Markdown},
            },
        },
    }
    // ... 发送
}
```

## 3. 场景定义

| 场景 | 触发条件 | 内容 |
|---|---|---|
| `usage_hourly` | 每小时整点 | 上一小时的总请求、token、Top 模型、Top 渠道、错误率 |
| `usage_daily` | 每天 0 点 | 昨天的汇总 + 与前一天的对比 |
| `error_rate` | 5 分钟窗口错误率 > 阈值 | 错误率、Top 错误码、涉及渠道 |
| `channel_circuit` | `cooldown` 规则打开/半开/恢复 | 渠道名、触发条件（连续失败/失败率）、冷却时长 |
| `rule_trigger` | `time_window` / `usage_percent` / `reject` 等规则开始跳过或拒绝 | 渠道、规则类型、动作、生效时段 |

### 3.1 用量汇总消息

```markdown
**总请求**：15,234（+8.2% 环比）
**Token**：输入 8.12M / 输出 2.35M
**错误**：123（0.81%）
**平均延迟**：823ms（P95 1.8s）

**Top 模型**
1. gpt-4o — 8,901 次（58.4%）
2. claude-sonnet-4-6 — 6,333 次（41.6%）

**Top 渠道**
1. openai-primary — 8,901 次
2. claude-backup — 4,102 次
3. claude-primary — 2,231 次
```

### 3.2 错误率告警

```markdown
**错误率**：12.3%（阈值 10%）
**窗口**：14:25 – 14:30

**Top 错误**
- `upstream_timeout` — 89 次
- `channel_unavailable` — 34 次

**涉及渠道**
- openai-primary — 118 次失败
```

### 3.3 渠道熔断

```markdown
**渠道熔断**：openai-primary
**原因**：连续 5 次失败（cooldown 规则）
**首次失败**：14:22:01
**冷却时长**：300s
**当前状态**：打开（半开探测将在 14:27:01 进行）

**最近错误**
upstream returned 503: Service Unavailable
```

### 3.4 规则触发

```markdown
**规则触发**：openai-primary
**规则**：usage_percent（渠道日用量达到 80%）
**动作**：跳过该渠道
**生效时间**：2026-11-05 14:30
**当前用量**：8.12M / 10.00M tokens
```

> 规则触发类通知只发给 admin（影响面涉及共享池）。`cooldown` 同样只发 admin；用量汇总可配置发给全部或仅 admin。

### 3.5 通知权限

- `notify_settings` 的增删改**仅 admin**，变更写 `audit_logs`
- 汇总数据是全量的，不包含普通用户的私有请求内容
- 消息里只出现渠道名、模型名、聚合指标；不出现 `base_url`、`api_key`、用户邮箱

## 4. 配置

`notify_settings` 表（仅 admin 可读写，变更写 `audit_logs`）：

```sql
INSERT INTO notify_settings (scene, channel, enabled, config) VALUES
  ('usage_hourly', 'telegram', true, '{"chat_id": "-1001234567890"}'),
  ('error_rate',   'feishu',   true, '{"webhook_url": "https://open.feishu.cn/..."}');
```

**Bot Token / Webhook 的存储**：

- Bot Token 属于凭据 → 存环境变量（`TELEGRAM_BOT_TOKEN`）
- Webhook URL 也是凭据 → 建议也存环境变量，或加密存 `config`

**推荐**：所有凭据走环境变量，`config` 只存非敏感配置（如 `chat_id`、`threshold`）。

```yaml
# .env
TELEGRAM_BOT_TOKEN=123456:ABC...
FEISHU_WEBHOOK_SECRET=xxx
```

## 5. 发送策略

### 5.1 异步 + 重试

```go
type Dispatcher struct {
    notifiers map[string]Notifier
    queue     chan dispatchJob
}

type dispatchJob struct {
    Notifier string
    Message  Message
    Attempts int
}

func (d *Dispatcher) Send(ctx context.Context, notifierName string, msg Message) {
    select {
    case d.queue <- dispatchJob{Notifier: notifierName, Message: msg}:
    default:
        // 队列满，丢弃
    }
}

func (d *Dispatcher) Run(ctx context.Context) {
    for {
        select {
        case <-ctx.Done():
            return
        case job := <-d.queue:
            go d.process(ctx, job)
        }
    }
}

func (d *Dispatcher) process(ctx context.Context, job dispatchJob) {
    n, ok := d.notifiers[job.Notifier]
    if !ok {
        return
    }

    err := n.Send(ctx, job.Message)
    if err == nil {
        metrics.NotifySuccess.WithLabelValues(job.Notifier).Inc()
        return
    }

    metrics.NotifyFailure.WithLabelValues(job.Notifier).Inc()

    if job.Attempts < 3 {
        job.Attempts++
        backoff := time.Duration(1<<job.Attempts) * time.Second
        time.AfterFunc(backoff, func() {
            d.Send(ctx, job.Notifier, job.Message)
        })
        return
    }

    // 3 次都失败，记日志
    slog.Error("notify failed after retries",
        "notifier", job.Notifier,
        "title", job.Message.Title,
        "err", err)
}
```

**指数退避**：1s、2s、4s。IM 服务通常不会长时间故障，3 次重试足够。

### 5.2 去重与节流

同类告警短时间内重复触发会刷屏。用 Redis 做去重：

```go
func (d *Dispatcher) SendThrottled(
    ctx context.Context,
    scene string,
    notifierName string,
    msg Message,
    window time.Duration,
) {
    key := fmt.Sprintf("notify:throttle:%s:%s", scene, msg.Title)

    // SETNX + EXPIRE
    ok, err := d.redis.SetNX(ctx, key, "1", window).Result()
    if err != nil {
        slog.Warn("throttle check failed, sending anyway", "err", err)
        // Redis 故障时不节流，宁可多发也不漏发
    }
    if !ok {
        return  // 窗口内已发过
    }

    d.Send(ctx, notifierName, msg)
}
```

**建议窗口**：

| 场景 | 窗口 |
|---|---|
| `usage_hourly` | 不需要（每小时本来就一次） |
| `usage_daily` | 不需要（每天一次） |
| `error_rate` | 5 分钟 |
| `channel_circuit` | 10 分钟 |
| `rule_trigger` | 10 分钟 |

**Redis 故障时**：不节流，宁可多发。漏报告警比重复告警更危险。

## 6. 内容脱敏

推送内容会被多人看到，不能包含：

| 禁止 | 原因 |
|---|---|
| API Key / Token | 凭据泄露 |
| 完整请求体 | 可能含用户隐私 |
| 完整上游错误体 | 可能含上游内部信息 |
| 用户邮箱/手机 | 个人信息 |

**允许**：

- 用户名（内部标识，非敏感）
- 模型名、渠道名
- token 数、请求数、延迟
- 错误码、脱敏后的错误消息（≤ 200 字符）

**脱敏函数**：

```go
func sanitizeError(s string) string {
    // 1. 截断
    if len(s) > 200 {
        s = s[:200] + "..."
    }
    // 2. 移除可能的密钥模式
    s = apiKeyPattern.ReplaceAllString(s, "[REDACTED]")
    // 3. 移除 URL 里的 query（可能含 token）
    s = urlQueryPattern.ReplaceAllString(s, "?[REDACTED]")
    return s
}

var (
    apiKeyPattern   = regexp.MustCompile(`(sk-|key-)[A-Za-z0-9_-]{16,}`)
    urlQueryPattern = regexp.MustCompile(`\?[^\s"']+`)
)
```

## 7. 测试要点

| 场景 | 验证点 |
|---|---|
| 正常发送 | 请求体格式正确，各 IM 能收到 |
| 发送失败重试 | 3 次后放弃，记日志 |
| 节流生效 | 窗口内第二次不发送 |
| Redis 故障 | 不节流，仍然发送 |
| 内容脱敏 | 推送内容不含 key |
| 队列满 | 丢弃而不阻塞 |

**测试方式**：用 `httptest.Server` 模拟 IM 的 webhook，断言收到的 payload 结构。

## 8. 常见陷阱

| 陷阱 | 后果 | 避免方式 |
|---|---|---|
| 同步发送 | 阻塞定时任务 | 异步队列 |
| 无重试 | IM 偶发故障导致告警丢失 | 3 次指数退避 |
| 无节流 | 刷屏，团队屏蔽 Bot | Redis 去重 |
| Redis 故障时也不发 | 漏报告警 | 故障时跳过节流 |
| 推送含 API Key | 凭据泄露 | 脱敏函数 |
| Telegram MarkdownV2 不转义 | 消息发送失败（400） | 转义或改用 HTML |
| 队列满时阻塞 | 主流程卡住 | 丢弃 |

---

## 变更记录

| 日期 | 变更 |
|---|---|
| 2026-11-05 | 初稿（工程版） |
| 2026-11-05 | 收敛：接入规则引擎场景（cooldown / rule_trigger）、通知配置仅 admin、补充权限与脱敏边界 |
