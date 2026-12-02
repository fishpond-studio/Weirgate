package channelquota

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/fishpond-studio/Weirgate/internal/channel"
)

const (
	scriptExecutionLimit   = 5 * time.Second
	scriptMaxCallStackSize = 256
)

type scriptRequest struct {
	URL     string
	Method  string
	Headers map[string]string
	Body    []byte
}

type scriptResult struct {
	Valid     bool
	PlanName  string
	Label     string
	Unit      string
	Window    string
	Limit     *float64
	Used      *float64
	Remaining *float64
	ResetAt   string
	Unlimited bool
	Extra     string
}

func (p *prober) script() Snapshot {
	config := p.channel.QuotaConfig.Normalize()
	if err := config.Validate(); err != nil {
		return Failure("invalid_config", "脚本额度查询配置无效")
	}

	vm := goja.New()
	vm.SetMaxCallStackSize(scriptMaxCallStackSize)

	program, err := goja.Compile("quota-script.js", substituteQuotaVariables(config.Script, p.channel), false)
	if err != nil {
		return Failure("invalid_config", "额度查询脚本语法无效")
	}
	var value goja.Value
	if err := runScriptWithTimeout(vm, func() error {
		var err error
		value, err = vm.RunProgram(program)
		return err
	}); err != nil {
		return scriptFailure(err)
	}
	obj, ok := value.(*goja.Object)
	if !ok || obj.ClassName() != "Object" {
		return Failure("invalid_config", "额度查询脚本须返回包含 request 和 extractor 的对象")
	}
	var extractor goja.Callable
	var hasExtractor bool
	if err := runScriptWithTimeout(vm, func() error {
		return scriptTry(vm, func() { extractor, hasExtractor = goja.AssertFunction(obj.Get("extractor")) })
	}); err != nil {
		return scriptFailure(err)
	}
	if !hasExtractor {
		return Failure("invalid_config", "额度查询脚本缺少 extractor 函数")
	}
	var requestValue any
	if err := runScriptWithTimeout(vm, func() error {
		return scriptTry(vm, func() { requestValue = obj.Get("request").Export() })
	}); err != nil {
		return scriptFailure(err)
	}
	request, err := parseScriptRequest(requestValue)
	if err != nil {
		return Failure("invalid_config", "额度查询脚本的请求配置无效")
	}

	ctx, cancel := context.WithTimeout(p.ctx, time.Duration(config.TimeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, request.Method, request.URL, bytes.NewReader(request.Body))
	if err != nil {
		return Failure("invalid_config", "额度查询脚本的请求配置无效")
	}
	req.Header.Set("Accept", "application/json")
	if len(request.Body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, headerValue := range request.Headers {
		req.Header.Set(name, headerValue)
	}
	resp, err := p.do(req)
	if err != nil {
		return failureSnapshot(err)
	}
	response, err := scriptResponseObject(vm, resp)
	if err != nil {
		return Failure("invalid_response", "上游额度响应不是有效 JSON")
	}
	var extracted goja.Value
	if err := runScriptWithTimeout(vm, func() error {
		var err error
		extracted, err = extractor(goja.Undefined(), response)
		return err
	}); err != nil {
		return scriptFailure(err)
	}
	var resultValue any
	if err := runScriptWithTimeout(vm, func() error {
		return scriptTry(vm, func() { resultValue = extracted.Export() })
	}); err != nil {
		return scriptFailure(err)
	}
	results, unsupported, err := parseScriptResults(resultValue)
	if err != nil {
		return Failure("invalid_response", "额度查询脚本返回的结果无效")
	}
	if unsupported {
		return Unsupported()
	}
	items := make([]Item, 0, len(results))
	for i, result := range results {
		key := "quota_balance"
		if len(results) > 1 {
			key = fmt.Sprintf("quota_%d", i+1)
		}
		items = append(items, Item{
			Key:       key,
			Label:     result.Label,
			PlanName:  result.PlanName,
			Limit:     result.Limit,
			Used:      result.Used,
			Remaining: result.Remaining,
			Unit:      result.Unit,
			Window:    result.Window,
			ResetAt:   result.ResetAt,
			Unlimited: result.Unlimited,
			Extra:     result.Extra,
		})
	}
	return okSnapshot(SourceCustom, items)
}

func scriptFailure(err error) Snapshot {
	var interrupted *goja.InterruptedError
	if errors.As(err, &interrupted) {
		return Failure("script_timeout", "额度查询脚本执行超时")
	}
	return Failure("script_error", "额度查询脚本执行失败")
}

func runScriptWithTimeout(vm *goja.Runtime, fn func() error) error {
	timer := time.AfterFunc(scriptExecutionLimit, func() {
		vm.Interrupt("script execution timeout")
	})
	defer timer.Stop()
	return fn()
}

// Goja re-panics uncatchable timeout and stack-overflow errors instead of returning them from Try.
func scriptTry(vm *goja.Runtime, fn func()) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if recoveredErr, ok := recovered.(error); ok {
				err = recoveredErr
				return
			}
			err = errors.New("script execution failed")
		}
	}()
	if exception := vm.Try(fn); exception != nil {
		return exception
	}
	return nil
}

func substituteQuotaVariables(script string, ch *channel.Channel) string {
	values := map[string]string{
		"baseUrl":  ch.BaseURL,
		"apiKey":   ch.PrimaryKey(),
		"quotaKey": ch.QuotaKey,
	}
	var scriptBuilder strings.Builder
	for {
		start := strings.Index(script, "{{")
		if start < 0 {
			scriptBuilder.WriteString(script)
			break
		}
		scriptBuilder.WriteString(script[:start])
		script = script[start:]
		end := strings.Index(script, "}}")
		if end < 0 {
			scriptBuilder.WriteString(script)
			break
		}
		name := script[2:end]
		value, known := values[name]
		if !known {
			scriptBuilder.WriteString(script[:end+2])
		} else {
			encoded, _ := json.Marshal(value)
			scriptBuilder.WriteString(string(encoded[1 : len(encoded)-1]))
		}
		script = script[end+2:]
	}
	return scriptBuilder.String()
}

func parseScriptRequest(value any) (scriptRequest, error) {
	request := scriptRequest{Method: http.MethodGet, Headers: make(map[string]string)}
	object, ok := value.(map[string]any)
	if !ok {
		return request, errors.New("request must be an object")
	}
	rawURL, ok := object["url"].(string)
	if !ok || len(rawURL) == 0 || len(rawURL) > 2048 {
		return request, errors.New("invalid URL")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.Fragment != "" {
		return request, errors.New("invalid URL")
	}
	request.URL = rawURL
	if method, exists := object["method"]; exists {
		value, ok := method.(string)
		if !ok {
			return request, errors.New("invalid method")
		}
		request.Method = strings.ToUpper(strings.TrimSpace(value))
	}
	if request.Method != http.MethodGet && request.Method != http.MethodPost {
		return request, errors.New("invalid method")
	}
	if headers, exists := object["headers"]; exists && headers != nil {
		headerObject, ok := headers.(map[string]any)
		if !ok || len(headerObject) > 20 {
			return request, errors.New("invalid headers")
		}
		for name, rawValue := range headerObject {
			headerValue, ok := rawValue.(string)
			if !ok || !validScriptHeader(name, headerValue) {
				return request, errors.New("invalid header")
			}
			for existing := range request.Headers {
				if strings.EqualFold(existing, name) {
					return request, errors.New("duplicate header")
				}
			}
			switch strings.ToLower(name) {
			case "proxy-authorization", "cookie", "host", "content-length", "transfer-encoding", "connection":
				return request, errors.New("forbidden header")
			}
			request.Headers[name] = headerValue
		}
	}
	if body, exists := object["body"]; exists && body != nil {
		encoded, err := json.Marshal(body)
		if err != nil || len(encoded) > 16*1024 {
			return request, errors.New("invalid body")
		}
		request.Body = encoded
	}
	return request, nil
}

func validScriptHeader(name, value string) bool {
	if name == "" || len(name) > 128 || len(value) > 1024 || strings.ContainsAny(value, "\r\n") {
		return false
	}
	for _, char := range name {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') {
			continue
		}
		if !strings.ContainsRune("!#$%&'*+-.^_`|~", char) {
			return false
		}
	}
	return true
}

func scriptResponseObject(vm *goja.Runtime, resp *probeResponse) (*goja.Object, error) {
	var body any
	if len(resp.body) > 0 {
		parsed, err := vm.RunString("JSON.parse(" + strconvQuote(string(resp.body)) + ")")
		if err != nil {
			return nil, errors.New("invalid JSON")
		}
		body = parsed.Export()
	}
	headers := make(map[string]any, len(resp.header))
	for name, values := range resp.header {
		headers[name] = values
	}
	response := vm.NewObject()
	_ = response.Set("status", resp.status)
	_ = response.Set("ok", resp.status >= 200 && resp.status < 300)
	_ = response.Set("headers", headers)
	_ = response.Set("text", string(resp.body))
	_ = response.Set("body", body)
	return response, nil
}

func strconvQuote(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func parseScriptResults(value any) ([]scriptResult, bool, error) {
	if values, ok := value.([]any); ok {
		if len(values) == 0 || len(values) > 20 {
			return nil, false, errors.New("invalid result count")
		}
		results := make([]scriptResult, 0, len(values))
		for _, value := range values {
			result, err := parseScriptResult(value)
			if err != nil {
				return nil, false, err
			}
			if !result.Valid {
				return nil, true, nil
			}
			results = append(results, result)
		}
		return results, false, nil
	}
	result, err := parseScriptResult(value)
	if err != nil {
		return nil, false, err
	}
	return []scriptResult{result}, !result.Valid, nil
}

func parseScriptResult(value any) (scriptResult, error) {
	result := scriptResult{Unit: "requests", Label: "账户额度"}
	object, ok := value.(map[string]any)
	if !ok {
		return result, errors.New("result must be an object")
	}
	valid, ok := object["isValid"].(bool)
	if !ok {
		return result, errors.New("isValid must be a boolean")
	}
	result.Valid = valid
	if !valid {
		return result, nil
	}
	for name, target := range map[string]*string{
		"planName": &result.PlanName,
		"label":    &result.Label,
		"unit":     &result.Unit,
		"window":   &result.Window,
		"extra":    &result.Extra,
	} {
		if raw, exists := object[name]; exists && raw != nil {
			text, ok := raw.(string)
			if !ok || len(text) > scriptResultFieldLimit(name) {
				return result, errors.New("invalid text field")
			}
			*target = strings.TrimSpace(text)
		}
	}
	if result.PlanName != "" && result.Label == "账户额度" {
		result.Label = result.PlanName
	}
	if result.Label == "" || len(result.Label) > 80 {
		return result, errors.New("invalid label")
	}
	if result.Unit == "" || len(result.Unit) > 32 {
		return result, errors.New("invalid unit")
	}
	switch result.Window {
	case "", "minute", "hour", "day", "week", "month", "year":
	default:
		return result, errors.New("invalid window")
	}
	for name, target := range map[string]**float64{
		"total":     &result.Limit,
		"used":      &result.Used,
		"remaining": &result.Remaining,
	} {
		if raw, exists := object[name]; exists && raw != nil {
			number, ok := quotaNumber(raw)
			if !ok || math.IsNaN(number) || math.IsInf(number, 0) {
				return result, errors.New("invalid number")
			}
			*target = floatPointer(number)
		}
	}
	if raw, exists := object["unlimited"]; exists {
		unlimited, ok := raw.(bool)
		if !ok {
			return result, errors.New("invalid unlimited flag")
		}
		result.Unlimited = unlimited
	}
	if raw, exists := object["reset_at"]; exists && raw != nil {
		resetAt, err := parseCustomReset(raw)
		if err != nil {
			return result, err
		}
		result.ResetAt = resetAt
	}
	if !result.Unlimited && result.Limit == nil && result.Used == nil && result.Remaining == nil {
		return result, errors.New("result has no quota values")
	}
	return result, nil
}

func scriptResultFieldLimit(name string) int {
	switch name {
	case "extra":
		return 500
	case "planName", "label":
		return 80
	case "unit":
		return 32
	default:
		return 16
	}
}
