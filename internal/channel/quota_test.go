package channel

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validQuotaConfig() QuotaConfig {
	return QuotaConfig{
		Enabled: true, URL: "https://quota.example.com/api/balance?tenant=acme", Method: "GET",
		AuthSource: QuotaAuthChannelKey, AuthHeader: "Authorization", AuthPrefix: "Bearer ",
		Headers: map[string]string{"X-Tenant": "acme"},
		Items: []QuotaConfigItem{{
			Key: "balance", Label: "账户余额", Unit: "USD", RemainingPath: "/data/balance",
			LimitPath: "/data/limit", ResetPath: "/data/reset_at", Window: "month", Divisor: 100,
		}},
	}
}

func TestQuotaConfigNormalize(t *testing.T) {
	config := QuotaConfig{Enabled: true, URL: " https://quota.example.com ", Items: []QuotaConfigItem{{Key: "balance", Label: "余额", Unit: "USD", RemainingPath: "/balance"}}}
	config = config.Normalize()
	assert.Equal(t, "https://quota.example.com", config.URL)
	assert.Equal(t, QuotaMethodGet, config.Method)
	assert.Equal(t, QuotaAuthNone, config.AuthSource)
	assert.Equal(t, "Authorization", config.AuthHeader)
	assert.Equal(t, 1.0, config.Items[0].Divisor)
	require.NoError(t, config.Validate())
	assert.Equal(t, QuotaConfig{}, (QuotaConfig{Enabled: false, URL: "ignored"}).Normalize())
}

func TestQuotaConfigValidate(t *testing.T) {
	config := validQuotaConfig().Normalize()
	require.NoError(t, config.Validate())

	tests := []struct {
		name   string
		mutate func(*QuotaConfig)
	}{
		{"scheme", func(c *QuotaConfig) { c.URL = "ftp://example.com" }},
		{"userinfo", func(c *QuotaConfig) { c.URL = "https://user:pass@example.com" }},
		{"fragment", func(c *QuotaConfig) { c.URL = "https://example.com/#secret" }},
		{"method", func(c *QuotaConfig) { c.Method = "PATCH" }},
		{"body on get", func(c *QuotaConfig) { c.Body = `{}` }},
		{"invalid body", func(c *QuotaConfig) { c.Method = QuotaMethodPost; c.Body = `{` }},
		{"auth source", func(c *QuotaConfig) { c.AuthSource = "magic" }},
		{"auth header", func(c *QuotaConfig) { c.AuthHeader = "Bad Header" }},
		{"forbidden header", func(c *QuotaConfig) { c.Headers["Authorization"] = "secret" }},
		{"duplicate header ignoring case", func(c *QuotaConfig) { c.Headers["x-tenant"] = "other" }},
		{"no items", func(c *QuotaConfig) { c.Items = nil }},
		{"duplicate key", func(c *QuotaConfig) { c.Items = append(c.Items, c.Items[0]) }},
		{"invalid pointer", func(c *QuotaConfig) { c.Items[0].RemainingPath = "data.balance" }},
		{"invalid escape", func(c *QuotaConfig) { c.Items[0].RemainingPath = "/data~2balance" }},
		{"no value path", func(c *QuotaConfig) { c.Items[0].RemainingPath = ""; c.Items[0].LimitPath = "" }},
		{"divisor", func(c *QuotaConfig) { c.Items[0].Divisor = -1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidate := validQuotaConfig().Normalize()
			tt.mutate(&candidate)
			require.Error(t, candidate.Validate())
		})
	}
}

func TestRecordAsChannelCopiesQuotaConfig(t *testing.T) {
	config := validQuotaConfig().Normalize()
	record := &Record{QuotaConfig: config, QuotaKeyEnc: []byte("encrypted")}
	resolved := record.AsChannel()
	assert.Equal(t, config, resolved.QuotaConfig)
	assert.Equal(t, []byte("encrypted"), resolved.QuotaKeyEnc)
	assert.Empty(t, resolved.QuotaKey)
}

func TestQuotaScriptConfig(t *testing.T) {
	config := QuotaConfig{
		Enabled: true, Mode: QuotaModeScript, Script: `({
			request: {url: "{{baseUrl}}/quota", headers: {Authorization: "Bearer {{apiKey}}"}},
			extractor: function(response) { return {isValid: true, remaining: response.body.balance}; }
		})`,
		AuthSource: QuotaAuthChannelKey, TimeoutSeconds: 20, RefreshIntervalMinutes: 5,
		URL: "https://ignored.example.com", Headers: map[string]string{"X-Ignored": "yes"},
	}.Normalize()
	require.NoError(t, config.Validate())
	assert.Empty(t, config.URL)
	assert.Nil(t, config.Headers)
	assert.Equal(t, 20, config.TimeoutSeconds)
	assert.Equal(t, 5, config.RefreshIntervalMinutes)

	tests := []struct {
		name   string
		mutate func(*QuotaConfig)
	}{
		{"empty script", func(c *QuotaConfig) { c.Script = "" }},
		{"unknown variable", func(c *QuotaConfig) { c.Script = `({request:{url:"{{secret}}"},extractor:function(){}})` }},
		{"api key source", func(c *QuotaConfig) {
			c.Script = `({request:{url:"{{baseUrl}}/quota",headers:{Authorization:"Bearer {{apiKey}}"}},extractor:function(){}})`
			c.AuthSource = QuotaAuthNone
		}},
		{"quota key source", func(c *QuotaConfig) {
			c.Script = `({request:{url:"{{baseUrl}}/quota",headers:{"X-Key":"{{quotaKey}}"}},extractor:function(){}})`
			c.AuthSource = QuotaAuthChannelKey
		}},
		{"timeout", func(c *QuotaConfig) { c.TimeoutSeconds = 31 }},
		{"refresh interval", func(c *QuotaConfig) { c.RefreshIntervalMinutes = -1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidate := config
			candidate.Script = `({request:{url:"{{baseUrl}}/quota"},extractor:function(){}})`
			candidate.AuthSource = QuotaAuthChannelKey
			tt.mutate(&candidate)
			require.Error(t, candidate.Validate())
		})
	}
}
