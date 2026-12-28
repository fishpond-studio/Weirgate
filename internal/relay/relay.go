package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/fishpond-studio/Weirgate/internal/channel"
	"github.com/fishpond-studio/Weirgate/internal/config"
	"github.com/fishpond-studio/Weirgate/internal/relay/adaptor"
	"github.com/fishpond-studio/Weirgate/internal/rules"
	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/convert"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

var prngSeedCounter atomic.Uint64

// CallerMeta carries identity and request metadata supplied by the HTTP layer
// so relay does not import auth or httpapi.
type CallerMeta struct {
	RequestID       string
	UserID          int64
	TokenID         int64
	DailyTokenLimit int64
	ClientIP        string
}

// Config wires dependencies into Relay.
type Config struct {
	Cache      func() *channel.Cache
	Settings   func() *config.Settings
	Adaptors   *adaptor.Registry
	Rules      RuleEngine
	Recorder   UsageRecorder
	HTTPClient *http.Client
	Logger     *slog.Logger
	// Keys spreads attempts over a channel's key pool. Nil means a fresh
	// picker, so rotation starts empty rather than being disabled.
	Keys *channel.KeyPicker
	// Disabler and NotifyCache enable the per-channel auto-disable policy;
	// leaving Disabler nil turns the feature off.
	Disabler    ChannelDisabler
	NotifyCache func()
}

// Relay orchestrates AI protocol requests across candidate channels.
type Relay struct {
	cache        func() *channel.Cache
	settings     func() *config.Settings
	adaptors     *adaptor.Registry
	rules        RuleEngine
	recorder     UsageRecorder
	httpClient   *http.Client
	logger       *slog.Logger
	keys         *channel.KeyPicker
	disabler     ChannelDisabler
	notifyCache  func()
	autoDisable  autoDisableTracker
	keyDisable   keyDisableTracker
	proxyMu      sync.Mutex
	proxyClients map[string]*http.Client
}

type runtimeOptions struct {
	maxRetries             int
	defaultMaxOutputTokens int
	connectTimeout         time.Duration
	firstByteTimeout       time.Duration
	nonStreamTimeout       time.Duration
	streamIdleTimeout      time.Duration
	maxRequestBodyBytes    int64
	// modelAllowlist, when non-empty, is the set of requestable model names.
	// Membership is checked on the requested name resolved through model
	// mappings, so an alias exposed in the allowlist works even when the
	// public name differs from the upstream one.
	modelAllowlist []string
}

// New constructs a Relay with sensible defaults for optional dependencies.
func New(cfg Config) *Relay {
	adaptors := cfg.Adaptors
	if adaptors == nil {
		adaptors = adaptor.NewRegistry()
	}
	rules := cfg.Rules
	if rules == nil {
		rules = NoopRuleEngine{}
	}
	recorder := cfg.Recorder
	if recorder == nil {
		recorder = NoopUsageRecorder{}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	settingsFn := cfg.Settings
	if settingsFn == nil {
		def := config.DefaultSettings()
		settingsFn = func() *config.Settings { return &def }
	}

	keys := cfg.Keys
	if keys == nil {
		keys = channel.NewKeyPicker()
	}

	r := &Relay{
		cache:       cfg.Cache,
		settings:    settingsFn,
		adaptors:    adaptors,
		rules:       rules,
		recorder:    recorder,
		logger:      logger,
		keys:        keys,
		disabler:    cfg.Disabler,
		notifyCache: cfg.NotifyCache,
	}

	if cfg.HTTPClient != nil {
		// The upstream request carries channel credentials in custom headers
		// (x-api-key / x-goog-api-key) that net/http does not strip on a
		// cross-host redirect, so an injected client must not be allowed to
		// follow one either. Clone rather than mutate the caller's client, and
		// only fill CheckRedirect when the caller left it unset — a caller that
		// set its own redirect policy keeps it.
		injected := *cfg.HTTPClient
		if injected.CheckRedirect == nil {
			injected.CheckRedirect = noRedirect
		}
		r.httpClient = &injected
	} else {
		r.httpClient = &http.Client{
			// Never follow redirects: the request carries channel credentials
			// (x-api-key / x-goog-api-key), which net/http does not strip on a
			// cross-host redirect, so a malicious or compromised upstream could
			// redirect to an attacker host and harvest the key. A redirect is
			// surfaced as the upstream response instead. Mirrors the probe
			// clients (channel_probe.go, channelquota/client.go).
			CheckRedirect: noRedirect,
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment,
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					d := net.Dialer{
						Timeout:   r.options().connectTimeout,
						KeepAlive: 30 * time.Second,
					}
					return d.DialContext(ctx, network, addr)
				},
				ForceAttemptHTTP2:   true,
				MaxIdleConns:        256,
				MaxIdleConnsPerHost: 64,
				IdleConnTimeout:     90 * time.Second,
				TLSHandshakeTimeout: 10 * time.Second,
			},
		}
	}
	return r
}

func (r *Relay) options() runtimeOptions {
	s := r.settings()
	if s == nil {
		def := config.DefaultSettings()
		s = &def
	}
	nonStreamTimeout := s.Relay.NonStreamTimeout.Std()
	if nonStreamTimeout <= 0 {
		nonStreamTimeout = 5 * time.Minute
	}
	return runtimeOptions{
		maxRetries:             s.Relay.MaxRetries,
		defaultMaxOutputTokens: s.Relay.DefaultMaxOutputTokens,
		connectTimeout:         s.Relay.UpstreamConnectTimeout.Std(),
		firstByteTimeout:       s.Relay.UpstreamFirstByteTimeout.Std(),
		nonStreamTimeout:       nonStreamTimeout,
		streamIdleTimeout:      s.Relay.StreamIdleTimeout.Std(),
		maxRequestBodyBytes:    s.Relay.MaxRequestBodyBytes,
		modelAllowlist:         s.Relay.ModelAllowlist,
	}
}

// ResolveModel resolves a client-requested model identifier against cache:
//  1. Exact match in cache.Candidates(requestedModel)
//  2. Normalized fallback match via dto.NormalizeModelName
func ResolveModel(cache *channel.Cache, requestedModel string) (string, bool) {
	if cache == nil {
		return "", false
	}
	trimmed := strings.TrimSpace(requestedModel)
	if trimmed == "" {
		return "", false
	}
	if len(cache.Candidates(trimmed)) > 0 {
		return trimmed, true
	}

	norm := dto.NormalizeModelName(trimmed)
	if norm == "" {
		return "", false
	}
	models := cache.Models()
	sort.Strings(models)
	for _, m := range models {
		if len(cache.Candidates(m)) > 0 && dto.NormalizeModelName(m) == norm {
			return m, true
		}
	}
	return "", false
}

// ensureRequestID guarantees every routed request carries a unique id.
//
// usage_logs is idempotent on (request_id, created_at). An empty id turns
// that key into a timestamp alone, so two requests finishing in the same
// microsecond silently collapse into one row — losing billing data. Empty
// ids are also skipped outright by fallback replay (see Recorder.recoverFile),
// so a crash before the flush would drop them permanently.
//
// The HTTP layer normally supplies the id via the RequestID middleware, but
// relay must not depend on that wiring to keep its writes correct. A minted
// id is echoed on the response so the id stored in usage_logs is one the
// caller can actually quote when reporting a problem.
func ensureRequestID(w http.ResponseWriter, meta CallerMeta) CallerMeta {
	if meta.RequestID == "" {
		meta.RequestID = uuid.NewString()
		w.Header().Set("X-Request-Id", meta.RequestID)
	}
	return meta
}

// ServeOpenAIChat handles POST /v1/chat/completions.
func (r *Relay) ServeOpenAIChat(w http.ResponseWriter, req *http.Request, meta CallerMeta) {
	meta = ensureRequestID(w, meta)
	opts := r.options()
	raw, gwErr := readRequestBody(w, req, opts.maxRequestBodyBytes)
	if gwErr != nil {
		WriteProtocolError(w, EntryOpenAI, gwErr)
		return
	}

	parsed, err := convert.ParseOpenAIChatRequest(raw)
	if err != nil {
		WriteProtocolError(w, EntryOpenAI, &GatewayError{
			Code:    "invalid_request",
			Status:  http.StatusBadRequest,
			Message: err.Error(),
			Cause:   err,
		})
		return
	}
	canonReq, err := convert.OpenAIChatRequestToCanon(parsed)
	if err != nil {
		WriteProtocolError(w, EntryOpenAI, &GatewayError{
			Code:    "invalid_request",
			Status:  http.StatusBadRequest,
			Message: err.Error(),
			Cause:   err,
		})
		return
	}

	reqCtx := &RequestContext{
		RequestID:       meta.RequestID,
		EntryProtocol:   EntryOpenAI,
		Capability:      CapabilityChat,
		RawBody:         raw,
		Parsed:          parsed,
		CanonChat:       canonReq,
		RequestedModel:  canonReq.Model,
		IsStream:        canonReq.Stream,
		UserID:          meta.UserID,
		TokenID:         meta.TokenID,
		DailyTokenLimit: meta.DailyTokenLimit,
		ClientIP:        meta.ClientIP,
		StartedAt:       time.Now(),
	}
	r.dispatch(req.Context(), w, reqCtx, opts)
}

// ServeClaudeMessages handles POST /v1/messages.
func (r *Relay) ServeClaudeMessages(w http.ResponseWriter, req *http.Request, meta CallerMeta) {
	meta = ensureRequestID(w, meta)
	opts := r.options()
	raw, gwErr := readRequestBody(w, req, opts.maxRequestBodyBytes)
	if gwErr != nil {
		WriteProtocolError(w, EntryAnthropic, gwErr)
		return
	}

	parsed, err := convert.ParseClaudeRequest(raw)
	if err != nil {
		WriteProtocolError(w, EntryAnthropic, &GatewayError{
			Code:    "invalid_request",
			Status:  http.StatusBadRequest,
			Message: err.Error(),
			Cause:   err,
		})
		return
	}
	canonReq, err := convert.ClaudeRequestToCanon(parsed)
	if err != nil {
		WriteProtocolError(w, EntryAnthropic, &GatewayError{
			Code:    "invalid_request",
			Status:  http.StatusBadRequest,
			Message: err.Error(),
			Cause:   err,
		})
		return
	}

	reqCtx := &RequestContext{
		RequestID:       meta.RequestID,
		EntryProtocol:   EntryAnthropic,
		Capability:      CapabilityChat,
		RawBody:         raw,
		Parsed:          parsed,
		CanonChat:       canonReq,
		RequestedModel:  canonReq.Model,
		IsStream:        canonReq.Stream,
		UserID:          meta.UserID,
		TokenID:         meta.TokenID,
		DailyTokenLimit: meta.DailyTokenLimit,
		ClientIP:        meta.ClientIP,
		StartedAt:       time.Now(),
	}
	r.dispatch(req.Context(), w, reqCtx, opts)
}

// ServeOpenAIResponses handles POST /v1/responses.
//
// The Responses API is stateless here: it is translated into canonical form and
// relayed through the same chat adaptors as /v1/chat/completions, so any
// already-configured upstream can serve it. Response retention features
// (store, previous_response_id) are therefore unavailable.
func (r *Relay) ServeOpenAIResponses(w http.ResponseWriter, req *http.Request, meta CallerMeta) {
	meta = ensureRequestID(w, meta)
	opts := r.options()
	raw, gwErr := readRequestBody(w, req, opts.maxRequestBodyBytes)
	if gwErr != nil {
		WriteProtocolError(w, EntryOpenAIResponses, gwErr)
		return
	}

	parsed, err := convert.ParseOpenAIResponsesRequest(raw)
	if err != nil {
		WriteProtocolError(w, EntryOpenAIResponses, &GatewayError{
			Code:    "invalid_request",
			Status:  http.StatusBadRequest,
			Message: err.Error(),
			Cause:   err,
		})
		return
	}
	canonReq, err := convert.OpenAIResponsesRequestToCanon(parsed)
	if err != nil {
		WriteProtocolError(w, EntryOpenAIResponses, &GatewayError{
			Code:    "invalid_request",
			Status:  http.StatusBadRequest,
			Message: err.Error(),
			Cause:   err,
		})
		return
	}

	reqCtx := &RequestContext{
		RequestID:       meta.RequestID,
		EntryProtocol:   EntryOpenAIResponses,
		Capability:      CapabilityChat,
		RawBody:         raw,
		Parsed:          parsed,
		CanonChat:       canonReq,
		RequestedModel:  canonReq.Model,
		IsStream:        canonReq.Stream,
		UserID:          meta.UserID,
		TokenID:         meta.TokenID,
		DailyTokenLimit: meta.DailyTokenLimit,
		ClientIP:        meta.ClientIP,
		StartedAt:       time.Now(),
	}
	r.dispatch(req.Context(), w, reqCtx, opts)
}

// ServeOpenAIEmbeddings handles POST /v1/embeddings.
func (r *Relay) ServeOpenAIEmbeddings(w http.ResponseWriter, req *http.Request, meta CallerMeta) {
	meta = ensureRequestID(w, meta)
	opts := r.options()
	raw, gwErr := readRequestBody(w, req, opts.maxRequestBodyBytes)
	if gwErr != nil {
		WriteProtocolError(w, EntryOpenAI, gwErr)
		return
	}

	parsed, err := convert.ParseOpenAIEmbeddingRequest(raw)
	if err != nil {
		WriteProtocolError(w, EntryOpenAI, &GatewayError{
			Code:    "invalid_request",
			Status:  http.StatusBadRequest,
			Message: err.Error(),
			Cause:   err,
		})
		return
	}
	canonEmb, err := convert.OpenAIEmbeddingRequestToCanon(parsed)
	if err != nil {
		WriteProtocolError(w, EntryOpenAI, &GatewayError{
			Code:    "invalid_request",
			Status:  http.StatusBadRequest,
			Message: err.Error(),
			Cause:   err,
		})
		return
	}

	reqCtx := &RequestContext{
		RequestID:       meta.RequestID,
		EntryProtocol:   EntryOpenAI,
		Capability:      CapabilityEmbeddings,
		RawBody:         raw,
		Parsed:          parsed,
		CanonEmbed:      canonEmb,
		RequestedModel:  canonEmb.Model,
		IsStream:        false,
		UserID:          meta.UserID,
		TokenID:         meta.TokenID,
		DailyTokenLimit: meta.DailyTokenLimit,
		ClientIP:        meta.ClientIP,
		StartedAt:       time.Now(),
	}
	r.dispatch(req.Context(), w, reqCtx, opts)
}

func readRequestBody(w http.ResponseWriter, req *http.Request, maxBytes int64) ([]byte, *GatewayError) {
	if maxBytes <= 0 {
		maxBytes = 10 << 20
	}
	limited := http.MaxBytesReader(w, req.Body, maxBytes)
	raw, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, &GatewayError{
				Code:    "invalid_request",
				Status:  http.StatusRequestEntityTooLarge,
				Message: fmt.Sprintf("request body exceeds %d bytes limit", maxBytes),
				Cause:   err,
			}
		}
		return nil, &GatewayError{
			Code:    "invalid_request",
			Status:  http.StatusBadRequest,
			Message: "failed to read request body",
			Cause:   err,
		}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, &GatewayError{
			Code:    "invalid_request",
			Status:  http.StatusBadRequest,
			Message: "request body must not be empty",
		}
	}
	return raw, nil
}

func (r *Relay) dispatch(clientCtx context.Context, w http.ResponseWriter, reqCtx *RequestContext, opts runtimeOptions) {
	var cache *channel.Cache
	if r.cache != nil {
		cache = r.cache()
	}
	resolvedModel, ok := ResolveModel(cache, reqCtx.RequestedModel)
	if !ok {
		WriteProtocolError(w, reqCtx.EntryProtocol, &GatewayError{
			Code:    "model_not_found",
			Status:  http.StatusNotFound,
			Message: fmt.Sprintf("model %q is not available", reqCtx.RequestedModel),
		})
		return
	}
	if !modelAllowed(opts.modelAllowlist, resolvedModel) {
		// An allowlisted gateway must not reveal that the model exists
		// upstream, so the response matches "unknown model" exactly.
		WriteProtocolError(w, reqCtx.EntryProtocol, &GatewayError{
			Code:    "model_not_found",
			Status:  http.StatusNotFound,
			Message: fmt.Sprintf("model %q is not available", reqCtx.RequestedModel),
		})
		return
	}
	reqCtx.Model = resolvedModel

	numTiers := channel.Tiers(cache, resolvedModel)
	if numTiers == 0 {
		WriteProtocolError(w, reqCtx.EntryProtocol, &GatewayError{
			Code:    "model_not_found",
			Status:  http.StatusNotFound,
			Message: fmt.Sprintf("model %q is not available", reqCtx.RequestedModel),
		})
		return
	}

	ruleMeta := buildRuleMeta(reqCtx, opts.defaultMaxOutputTokens)
	seed := time.Now().UnixNano() ^ int64(prngSeedCounter.Add(1))
	rng := rand.New(rand.NewSource(seed))

	var (
		upstreamAttempts int
		retryCount       int
		lastAttempt      *AttemptState
		lastResult       attemptResult
		lastRejectErr    *GatewayError
		sawCapable       bool
	)

	for tier := 0; tier < numTiers; tier++ {
		pick := r.pickFromTier(clientCtx, cache, resolvedModel, tier, reqCtx.Capability, ruleMeta, rng)
		if pick.Capable {
			sawCapable = true
		}
		if pick.RejectErr != nil {
			lastRejectErr = pick.RejectErr
		}
		if pick.HardErr != nil {
			WriteProtocolError(w, reqCtx.EntryProtocol, pick.HardErr)
			return
		}
		if pick.Channel == nil {
			// Entire tier was skipped by capability or rules: degrade to next tier
			// WITHOUT burning an upstream attempt or retry budget.
			continue
		}

		attempt := &AttemptState{
			Index:         upstreamAttempts,
			Channel:       pick.Channel,
			KeyID:         pick.Key.ID,
			APIKey:        pick.Key.Secret,
			Priority:      pick.Channel.Priority,
			UpstreamModel: pick.Channel.UpstreamModel(resolvedModel),
			StartedAt:     time.Now(),
			RuleLeases:    pick.Leases,
			ProbeID:       pick.ProbeID,
			OutputBudget:  pick.Output,
		}
		upstreamAttempts++
		r.keys.Acquire(pick.Channel.ID, pick.Key.ID)

		var res attemptResult
		if reqCtx.Capability == CapabilityEmbeddings {
			res = r.executeEmbeddingAttempt(clientCtx, w, reqCtx, attempt, opts)
		} else {
			res = r.executeChatAttempt(clientCtx, w, reqCtx, attempt, opts)
		}
		attempt.Err = res.err
		attempt.ReleaseLeases()
		r.keys.Release(pick.Channel.ID, pick.Key.ID)

		if !reqCtx.IsTest {
			var cause error
			var upstreamSummary string
			if res.err != nil {
				cause = res.err.Cause
				upstreamSummary = res.err.UpstreamSummary
			}
			latency := time.Since(attempt.StartedAt)
			r.reportOutcome(pick.Channel.ID, AttemptOutcome{
				StatusCode: res.statusCode,
				EndReason:  res.endReason,
				Latency:    latency,
				Err:        cause,
			}, pick.ProbeID)
			r.noteAutoDisable(pick.Channel, res.statusCode, res.endReason, latency, upstreamSummary)
			r.noteKeyAutoDisable(pick.Channel, pick.Key, res.statusCode, res.endReason, upstreamSummary)
		}

		lastAttempt = attempt
		lastResult = res

		if res.err == nil || res.wroteResponse || !shouldRetry(res.err, res.wroteResponse) {
			break
		}

		if retryCount >= opts.maxRetries || tier == numTiers-1 {
			break
		}
		retryCount++
	}

	// No channel could even be attempted.
	if lastAttempt == nil {
		if !sawCapable {
			WriteProtocolError(w, reqCtx.EntryProtocol, &GatewayError{
				Code:    "model_not_found",
				Status:  http.StatusNotFound,
				Message: fmt.Sprintf("no channel supports %s for model %q", reqCtx.Capability, reqCtx.RequestedModel),
			})
			return
		}
		if lastRejectErr != nil {
			WriteProtocolError(w, reqCtx.EntryProtocol, lastRejectErr)
			return
		}
		WriteProtocolError(w, reqCtx.EntryProtocol, &GatewayError{
			Code:    "channel_unavailable",
			Status:  http.StatusServiceUnavailable,
			Message: Safe5xxMessage,
		})
		return
	}

	// Write final error response if nothing has been written to w yet.
	finalStatus := lastResult.statusCode
	var finalErrCode string
	var finalUpstreamErr string

	if !lastResult.wroteResponse && lastAttempt.Err != nil {
		gwErr := lastAttempt.Err
		// When all candidate tiers failed with retryable upstream errors, report
		// channel_unavailable / upstream_error with headers identifying the last attempt.
		w.Header().Set("X-Weirgate-Channel", strconv.FormatInt(lastAttempt.Channel.ID, 10))
		w.Header().Set("X-Weirgate-Attempts", strconv.Itoa(upstreamAttempts))
		if gwErr.Code != "client_gone" {
			WriteProtocolError(w, reqCtx.EntryProtocol, gwErr)
		}
		finalStatus = gwErr.Status
		finalErrCode = gwErr.Code
		finalUpstreamErr = gwErr.UpstreamSummary
	} else if lastAttempt.Err != nil {
		finalErrCode = lastAttempt.Err.Code
		finalUpstreamErr = lastAttempt.Err.UpstreamSummary
	}

	if !reqCtx.IsTest {
		r.recordUsage(reqCtx, lastAttempt, lastResult, retryCount, finalStatus, finalErrCode, finalUpstreamErr)
	}
}

// tierPick is the outcome of admitting a channel within one priority tier.
type tierPick struct {
	Channel   *channel.Channel
	Key       channel.Key
	Leases    []RuleLease
	IsProbe   bool
	ProbeID   uint64
	Output    int
	Capable   bool
	HardErr   *GatewayError
	RejectErr *GatewayError
}

func (r *Relay) pickFromTier(
	ctx context.Context,
	cache *channel.Cache,
	model string,
	tier int,
	cap Capability,
	meta RuleRequestMeta,
	rng *rand.Rand,
) tierPick {
	skipped := make(map[int64]bool)
	sawCapable := false
	sel := channel.NewSelector(rng)
	sel.Skip = func(ch *channel.Channel) bool {
		if skipped[ch.ID] {
			return true
		}
		if cap == CapabilityEmbeddings {
			if _, ok := r.adaptors.Embedding(string(ch.Type)); !ok {
				return true
			}
		} else {
			if _, ok := r.adaptors.Chat(string(ch.Type)); !ok {
				return true
			}
		}
		sawCapable = true
		// A channel whose keys are all disabled or undecryptable cannot serve,
		// but it is still protocol-capable: skipping it here keeps the tier
		// moving without burning an upstream attempt.
		return !ch.HasUsableKey()
	}

	rejectErr := (*GatewayError)(nil)
	for {
		ch, err := sel.Select(cache, model, tier)
		if err != nil {
			return tierPick{Capable: sawCapable, RejectErr: rejectErr}
		}
		decision := r.rules.Check(ctx, ch, meta)
		if decision.Allowed {
			// The snapshot is immutable, so a key the Skip check accepted is
			// still there; the guard only covers a channel built by a test
			// without keys.
			key, ok := r.keys.Pick(ch, rng)
			if !ok {
				// Admission may already hold concurrency leases; this branch
				// gives the channel back, so it must give them back too.
				for _, l := range decision.Leases {
					if l != nil {
						l.Release()
					}
				}
				skipped[ch.ID] = true
				continue
			}
			return tierPick{
				Channel: ch,
				Key:     key,
				Leases:  decision.Leases,
				IsProbe: decision.IsProbe,
				ProbeID: decision.ProbeID,
				Output:  decision.OutputBudget,
				Capable: sawCapable,
			}
		}
		// Ensure any acquired leases on a rejected check are not leaked.
		for _, l := range decision.Leases {
			if l != nil {
				l.Release()
			}
		}
		if decision.HardReject && decision.Error != nil {
			return tierPick{Capable: sawCapable, HardErr: decision.Error, RejectErr: rejectErr}
		}
		if decision.Error != nil && decision.Error.Code == "rule_rejected" {
			rejectErr = decision.Error
		}
		skipped[ch.ID] = true
	}
}

func buildRuleMeta(reqCtx *RequestContext, defaultMaxTokens int) RuleRequestMeta {
	meta := RuleRequestMeta{
		Model:        reqCtx.Model,
		IsStream:     reqCtx.IsStream,
		RawBodyBytes: len(reqCtx.RawBody),
	}

	switch reqCtx.Capability {
	case CapabilityEmbeddings:
		meta.Capability = rules.CapabilityEmbeddings
		// Embeddings generate no output, so no output budget applies.
		if reqCtx.CanonEmbed != nil {
			meta.EstimatedPromptTokens = estimateEmbeddingPromptTokens(reqCtx.CanonEmbed.Inputs)
		}
	default:
		meta.Capability = rules.CapabilityChat
		if reqCtx.CanonChat != nil {
			meta.EstimatedPromptTokens = estimateChatPromptTokens(reqCtx.CanonChat)
			// Only forward the output budget when the caller actually asked for
			// one; otherwise the channel rule's default must apply.
			if reqCtx.CanonChat.MaxTokens != nil {
				meta.MaxOutputTokens = *reqCtx.CanonChat.MaxTokens
				meta.MaxOutputTokensSet = true
			}
		}
	}
	meta.GlobalDefaultMaxOutputTokens = defaultMaxTokens
	return meta
}

// estimateChatPromptTokens approximates the prompt size from parsed content.
//
// Text is counted with a conservative bytes-per-token ratio; images count as a
// fixed block rather than their encoded length, so a base64 payload cannot
// inflate the estimate.
func estimateChatPromptTokens(req *canon.ChatRequest) int {
	if req == nil {
		return 0
	}
	tokens := 0
	tokens += estimateBlocks(req.System)
	for _, m := range req.Messages {
		tokens += 4 // per-message overhead
		tokens += estimateBlocks(m.Content)
	}
	// Tool definitions are part of the model input: names, descriptions and
	// input schemas all consume context.
	for _, t := range req.Tools {
		tokens += 8 // per-tool overhead
		tokens += estimateTextTokens(t.Name)
		tokens += estimateTextTokens(t.Description)
		tokens += estimateTextTokens(string(t.InputSchema))
	}
	if tokens == 0 {
		tokens = 1
	}
	return tokens
}

func estimateBlocks(blocks []canon.ContentBlock) int {
	tokens := 0
	for _, b := range blocks {
		switch b.Type {
		case canon.BlockText:
			tokens += estimateTextTokens(b.Text)
		case canon.BlockImage:
			// A vision input costs a roughly constant number of tokens regardless
			// of the encoded payload size.
			tokens += 256
		case canon.BlockToolUse:
			if b.ToolUse != nil {
				tokens += estimateTextTokens(b.ToolUse.Name)
				tokens += estimateTextTokens(string(b.ToolUse.Input))
			}
		case canon.BlockToolResult:
			if b.ToolResult != nil {
				tokens += estimateBlocks(b.ToolResult.Content)
			}
		case canon.BlockThinking:
			if b.Thinking != nil {
				tokens += estimateTextTokens(b.Thinking.Text)
			}
		}
	}
	return tokens
}

// estimateTextTokens uses the documented heuristic: roughly 4 ASCII bytes or 1
// CJK character per token. Mixing both, a 2-byte average is a safe middle.
func estimateTextTokens(s string) int {
	if s == "" {
		return 0
	}
	tokens := len(s) / 2
	if tokens == 0 {
		tokens = 1
	}
	return tokens
}

func estimateEmbeddingPromptTokens(inputs []string) int {
	tokens := 0
	for _, in := range inputs {
		tokens += estimateTextTokens(in)
	}
	if tokens == 0 {
		tokens = 1
	}
	return tokens
}

// reportOutcome forwards an attempt outcome to the rule engine, carrying the
// probe identity so only the owning request can release a half-open probe.
func (r *Relay) reportOutcome(channelID int64, o AttemptOutcome, probeID uint64) {
	if reporter, ok := r.rules.(interface {
		ReportForProbe(int64, AttemptOutcome, uint64)
	}); ok && probeID != 0 {
		reporter.ReportForProbe(channelID, o, probeID)
		return
	}
	r.rules.Report(channelID, o)
}

func (r *Relay) recordUsage(
	reqCtx *RequestContext,
	attempt *AttemptState,
	res attemptResult,
	retryCount int,
	statusCode int,
	errorCode string,
	upstreamError string,
) {
	latencyMs := int(time.Since(reqCtx.StartedAt).Milliseconds())
	if latencyMs < 0 {
		latencyMs = 0
	}
	endReason := string(res.endReason)
	if endReason == "" {
		endReason = string(EndReasonDone)
	}

	rec := UsageRecord{
		RequestID:        reqCtx.RequestID,
		UserID:           reqCtx.UserID,
		TokenID:          reqCtx.TokenID,
		DailyTokenLimit:  reqCtx.DailyTokenLimit,
		ChannelID:        attempt.Channel.ID,
		EntryProtocol:    string(reqCtx.EntryProtocol),
		Kind:             string(reqCtx.Capability),
		Model:            reqCtx.Model,
		UpstreamModel:    attempt.UpstreamModel,
		IsStream:         reqCtx.IsStream,
		PromptTokens:     res.usage.InputTokens,
		CompletionTokens: res.usage.OutputTokens,
		CacheReadTokens:  res.usage.CacheReadInputTokens,
		CacheWriteTokens: res.usage.CacheCreationInputTokens,
		StatusCode:       statusCode,
		ErrorCode:        errorCode,
		EndReason:        endReason,
		LatencyMs:        latencyMs,
		FirstTokenMs:     res.firstTokenMs,
		RetryCount:       retryCount,
		UpstreamError:    upstreamError,
		CreatedAt:        time.Now().UTC(),
	}
	r.recorder.Enqueue(rec)
}

// ChannelTestResult is the payload returned by POST /api/channels/{id}/test.
type ChannelTestResult struct {
	OK            bool    `json:"ok"`
	LatencyMs     int     `json:"latency_ms"`
	Model         string  `json:"model"`
	UpstreamModel string  `json:"upstream_model"`
	Error         *string `json:"error"`
}

// TestChannel exercises ch with a minimal non-streaming chat request through the
// full relay conversion + adaptor pipeline without recording usage_logs or
// reporting to the rule engine.
func (r *Relay) TestChannel(ctx context.Context, ch *channel.Channel, publicModel, prompt string) ChannelTestResult {
	start := time.Now()
	if strings.TrimSpace(publicModel) == "" && len(ch.Models) > 0 {
		publicModel = ch.Models[0]
	}
	if strings.TrimSpace(prompt) == "" {
		prompt = "Say hello"
	}
	upstreamModel := ch.UpstreamModel(publicModel)

	maxTok := 32
	canonReq := &canon.ChatRequest{
		Model:     publicModel,
		MaxTokens: &maxTok,
		Messages: []canon.Message{{
			Role:    canon.RoleUser,
			Content: []canon.ContentBlock{canon.TextBlock(prompt)},
		}},
	}
	reqCtx := &RequestContext{
		RequestID:      "channel-test",
		EntryProtocol:  EntryOpenAI,
		Capability:     CapabilityChat,
		CanonChat:      canonReq,
		RequestedModel: publicModel,
		Model:          publicModel,
		IsStream:       false,
		IsTest:         true,
		StartedAt:      start,
	}
	attempt := &AttemptState{
		Index:   0,
		Channel: ch,
		// A connectivity test speaks to the upstream account, not to a routed
		// request, so it uses the channel's primary key. The handler narrows
		// ch.Keys to one entry when a specific key was requested.
		APIKey:        ch.PrimaryKey(),
		Priority:      ch.Priority,
		UpstreamModel: upstreamModel,
		StartedAt:     start,
	}

	rec := httptest.NewRecorder()
	res := r.executeChatAttempt(ctx, rec, reqCtx, attempt, r.options())
	latencyMs := int(time.Since(start).Milliseconds())
	if latencyMs < 0 {
		latencyMs = 0
	}

	if res.err != nil {
		msg := Sanitize(res.err.Message)
		if res.err.UpstreamSummary != "" {
			msg = res.err.UpstreamSummary
		}
		return ChannelTestResult{
			OK:            false,
			LatencyMs:     latencyMs,
			Model:         publicModel,
			UpstreamModel: upstreamModel,
			Error:         &msg,
		}
	}
	return ChannelTestResult{
		OK:            true,
		LatencyMs:     latencyMs,
		Model:         publicModel,
		UpstreamModel: upstreamModel,
		Error:         nil,
	}
}

// modelAllowed reports whether model may be served. An empty allowlist allows
// everything (the default). Membership is exact: aliases go through
// ResolveModel first, so the allowlist names the public model a client asks
// for rather than the upstream name it routes to.
func modelAllowed(allowlist []string, model string) bool {
	if len(allowlist) == 0 {
		return true
	}
	for _, allowed := range allowlist {
		if allowed == model {
			return true
		}
	}
	return false
}
