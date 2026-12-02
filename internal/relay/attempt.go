package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/convert"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

const maxNonStreamResponseBytes = 32 << 20 // 32 MiB safety cap

type attemptResult struct {
	wroteResponse bool
	statusCode    int
	endReason     StreamEndReason
	usage         canon.Usage
	firstTokenMs  int
	err           *GatewayError
}

func (r *Relay) executeChatAttempt(
	clientCtx context.Context,
	w http.ResponseWriter,
	reqCtx *RequestContext,
	attempt *AttemptState,
	opts runtimeOptions,
) attemptResult {
	ch := attempt.Channel
	chatAdaptor, ok := r.adaptors.Chat(string(ch.Type))
	if !ok {
		return attemptResult{
			err: &GatewayError{
				Code:      "channel_unavailable",
				Status:    http.StatusServiceUnavailable,
				Message:   Safe5xxMessage,
				Retryable: true,
				Cause:     fmt.Errorf("no chat adaptor registered for %q", ch.Type),
			},
		}
	}

	budget := attempt.OutputBudget
	if budget <= 0 {
		budget = opts.defaultMaxOutputTokens
	}

	passthrough := canPassthroughChat(reqCtx, ch)
	var bodyBytes []byte
	var err error
	if passthrough {
		bodyBytes, err = buildPassthroughChatBody(reqCtx, attempt.UpstreamModel, budget)
	} else {
		cloned := *reqCtx.CanonChat
		cloned.Model = attempt.UpstreamModel
		// Reuse the budget resolved at admission so the request the upstream
		// receives matches what the context limit was checked against.
		bodyBytes, err = chatAdaptor.TransformRequest(&cloned, budget)
	}
	if err != nil {
		if convert.IsClientError(err) {
			return attemptResult{
				statusCode: http.StatusBadRequest,
				endReason:  EndReasonError,
				err: &GatewayError{
					Code:      "invalid_request",
					Status:    http.StatusBadRequest,
					Message:   err.Error(),
					Retryable: false,
					Cause:     err,
				},
			}
		}
		return attemptResult{
			statusCode: http.StatusInternalServerError,
			endReason:  EndReasonError,
			err: &GatewayError{
				Code:      "conversion_error",
				Status:    http.StatusInternalServerError,
				Message:   "failed to convert request for upstream protocol",
				Retryable: false,
				Cause:     err,
			},
		}
	}

	attempt.UpstreamURL = chatAdaptor.BuildURL(ch.BaseURL, attempt.UpstreamModel, reqCtx.IsStream)

	upstreamCtx, cancelUpstream := context.WithCancel(clientCtx)
	defer cancelUpstream()

	upReq, err := http.NewRequestWithContext(upstreamCtx, http.MethodPost, attempt.UpstreamURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return attemptResult{
			err: &GatewayError{
				Code:            "upstream_error",
				Status:          http.StatusBadGateway,
				Message:         Safe5xxMessage,
				Retryable:       true,
				Cause:           err,
				UpstreamSummary: SanitizeUpstreamError(err.Error()),
			},
		}
	}
	chatAdaptor.SetHeaders(upReq.Header, attempt.APIKey, reqCtx.IsStream)

	var timedOut atomic.Bool
	fbTimer := time.AfterFunc(opts.firstByteTimeout, func() {
		timedOut.Store(true)
		cancelUpstream()
	})
	resp, err := r.clientFor(ch).Do(upReq)
	fbTimer.Stop()
	if err != nil {
		gwErr := classifyTransportError(err, clientCtx.Err() != nil, timedOut.Load())
		reason := EndReasonError
		if gwErr.Code == "client_gone" {
			reason = EndReasonClientGone
		}
		return attemptResult{
			statusCode: gwErr.Status,
			endReason:  reason,
			err:        gwErr,
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		gwErr := parseUpstreamError(ch.Type, resp.StatusCode, resp.Body)
		return attemptResult{
			statusCode: gwErr.Status,
			endReason:  EndReasonError,
			err:        gwErr,
		}
	}

	if !reqCtx.IsStream {
		respBody, readErr := readResponseBodyWithTimeout(resp.Body, maxNonStreamResponseBytes, opts.nonStreamTimeout, func() {
			timedOut.Store(true)
			cancelUpstream()
		})
		if readErr != nil {
			gwErr := classifyTransportError(readErr, clientCtx.Err() != nil, timedOut.Load())
			reason := EndReasonError
			if gwErr.Code == "client_gone" {
				reason = EndReasonClientGone
			}
			return attemptResult{
				statusCode: gwErr.Status,
				endReason:  reason,
				err:        gwErr,
			}
		}

		if passthrough {
			usage := extractPassthroughChatUsage(reqCtx.EntryProtocol, respBody)
			writeRawJSONResponse(w, ch.ID, attempt.Index+1, respBody)
			return attemptResult{
				wroteResponse: true,
				statusCode:    http.StatusOK,
				endReason:     EndReasonDone,
				usage:         usage,
			}
		}

		canonResp, parseErr := chatAdaptor.ParseResponse(respBody, attempt.UpstreamModel)
		if parseErr != nil {
			return attemptResult{
				statusCode: http.StatusBadGateway,
				endReason:  EndReasonError,
				err: &GatewayError{
					Code:            "upstream_error",
					Status:          http.StatusBadGateway,
					Message:         Safe5xxMessage,
					Retryable:       true,
					Cause:           parseErr,
					UpstreamSummary: SanitizeUpstreamError(parseErr.Error()),
				},
			}
		}

		rendered, renderErr := renderNonStreamChatResponse(reqCtx, canonResp)
		if renderErr != nil {
			return attemptResult{
				statusCode: http.StatusInternalServerError,
				endReason:  EndReasonError,
				err: &GatewayError{
					Code:      "conversion_error",
					Status:    http.StatusInternalServerError,
					Message:   "failed to render response",
					Retryable: false,
					Cause:     renderErr,
				},
			}
		}

		writeRawJSONResponse(w, ch.ID, attempt.Index+1, rendered)
		return attemptResult{
			wroteResponse: true,
			statusCode:    http.StatusOK,
			endReason:     EndReasonDone,
			usage:         canonResp.Usage,
		}
	}

	// Streaming path
	status := NewStreamStatus(chatAdaptor.ExpectsTerminal())
	var usage canon.Usage
	if passthrough {
		usage = relayPassthroughStream(
			clientCtx,
			upstreamCtx,
			cancelUpstream,
			w,
			reqCtx.EntryProtocol,
			resp.Body,
			status,
			opts.streamIdleTimeout,
			ch.ID,
			attempt.Index+1,
		)
	} else {
		events, streamErr := chatAdaptor.ParseStream(upstreamCtx, resp.Body, attempt.UpstreamModel)
		if streamErr != nil {
			return attemptResult{
				statusCode: http.StatusBadGateway,
				endReason:  EndReasonError,
				err: &GatewayError{
					Code:            "upstream_error",
					Status:          http.StatusBadGateway,
					Message:         Safe5xxMessage,
					Retryable:       true,
					Cause:           streamErr,
					UpstreamSummary: SanitizeUpstreamError(streamErr.Error()),
				},
			}
		}
		var renderer convert.StreamRenderer
		switch reqCtx.EntryProtocol {
		case EntryAnthropic:
			renderer = convert.NewClaudeStreamRenderer(reqCtx.RequestedModel)
		case EntryOpenAIResponses:
			responsesReq, _ := reqCtx.Parsed.(*dto.ResponsesRequest)
			renderer = convert.NewOpenAIResponsesStreamRenderer(reqCtx.RequestedModel, responsesReq)
		default:
			renderer = convert.NewOpenAIStreamRenderer(reqCtx.RequestedModel)
		}
		usage = relayCanonStream(
			clientCtx,
			cancelUpstream,
			w,
			events,
			renderer,
			status,
			opts.streamIdleTimeout,
			ch.ID,
			attempt.Index+1,
		)
	}

	snap := status.Snapshot()
	firstTokenMs := 0
	if !snap.FirstTokenAt.IsZero() {
		ms := int(snap.FirstTokenAt.Sub(reqCtx.StartedAt).Milliseconds())
		if ms < 0 {
			ms = 0
		}
		firstTokenMs = ms
	}

	var gwErr *GatewayError
	if snap.EndReason == EndReasonError {
		summary := "stream interrupted"
		if snap.EndError != nil {
			summary = SanitizeUpstreamError(snap.EndError.Error())
		}
		gwErr = &GatewayError{
			Code:            "stream_interrupted",
			Status:          http.StatusOK,
			Message:         "stream interrupted",
			Retryable:       false,
			Cause:           snap.EndError,
			UpstreamSummary: summary,
		}
	}

	return attemptResult{
		wroteResponse: snap.StartedWriting,
		statusCode:    http.StatusOK,
		endReason:     snap.EndReason,
		usage:         usage,
		firstTokenMs:  firstTokenMs,
		err:           gwErr,
	}
}

func (r *Relay) executeEmbeddingAttempt(
	clientCtx context.Context,
	w http.ResponseWriter,
	reqCtx *RequestContext,
	attempt *AttemptState,
	opts runtimeOptions,
) attemptResult {
	ch := attempt.Channel
	embAdaptor, ok := r.adaptors.Embedding(string(ch.Type))
	if !ok {
		return attemptResult{
			err: &GatewayError{
				Code:      "channel_unavailable",
				Status:    http.StatusServiceUnavailable,
				Message:   Safe5xxMessage,
				Retryable: true,
				Cause:     fmt.Errorf("no embedding adaptor registered for %q", ch.Type),
			},
		}
	}

	bodyBytes, err := embAdaptor.TransformEmbeddingRequest(reqCtx.CanonEmbed, attempt.UpstreamModel)
	if err != nil {
		return attemptResult{
			statusCode: http.StatusBadRequest,
			endReason:  EndReasonError,
			err: &GatewayError{
				Code:      "invalid_request",
				Status:    http.StatusBadRequest,
				Message:   err.Error(),
				Retryable: false,
				Cause:     err,
			},
		}
	}

	attempt.UpstreamURL = embAdaptor.BuildEmbeddingURL(ch.BaseURL, attempt.UpstreamModel)

	upstreamCtx, cancelUpstream := context.WithCancel(clientCtx)
	defer cancelUpstream()

	upReq, err := http.NewRequestWithContext(upstreamCtx, http.MethodPost, attempt.UpstreamURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return attemptResult{
			err: &GatewayError{
				Code:            "upstream_error",
				Status:          http.StatusBadGateway,
				Message:         Safe5xxMessage,
				Retryable:       true,
				Cause:           err,
				UpstreamSummary: SanitizeUpstreamError(err.Error()),
			},
		}
	}
	embAdaptor.SetEmbeddingHeaders(upReq.Header, attempt.APIKey)

	var timedOut atomic.Bool
	fbTimer := time.AfterFunc(opts.firstByteTimeout, func() {
		timedOut.Store(true)
		cancelUpstream()
	})
	resp, err := r.clientFor(ch).Do(upReq)
	fbTimer.Stop()
	if err != nil {
		gwErr := classifyTransportError(err, clientCtx.Err() != nil, timedOut.Load())
		reason := EndReasonError
		if gwErr.Code == "client_gone" {
			reason = EndReasonClientGone
		}
		return attemptResult{
			statusCode: gwErr.Status,
			endReason:  reason,
			err:        gwErr,
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		gwErr := parseUpstreamError(ch.Type, resp.StatusCode, resp.Body)
		return attemptResult{
			statusCode: gwErr.Status,
			endReason:  EndReasonError,
			err:        gwErr,
		}
	}

	respBody, readErr := readResponseBodyWithTimeout(resp.Body, maxNonStreamResponseBytes, opts.nonStreamTimeout, func() {
		timedOut.Store(true)
		cancelUpstream()
	})
	if readErr != nil {
		gwErr := classifyTransportError(readErr, clientCtx.Err() != nil, timedOut.Load())
		reason := EndReasonError
		if gwErr.Code == "client_gone" {
			reason = EndReasonClientGone
		}
		return attemptResult{
			statusCode: gwErr.Status,
			endReason:  reason,
			err:        gwErr,
		}
	}

	canonEmb, parseErr := embAdaptor.ParseEmbeddingResponse(respBody, attempt.UpstreamModel)
	if parseErr != nil {
		return attemptResult{
			statusCode: http.StatusBadGateway,
			endReason:  EndReasonError,
			err: &GatewayError{
				Code:            "upstream_error",
				Status:          http.StatusBadGateway,
				Message:         Safe5xxMessage,
				Retryable:       true,
				Cause:           parseErr,
				UpstreamSummary: SanitizeUpstreamError(parseErr.Error()),
			},
		}
	}

	oaEmb, renderErr := convert.CanonToOpenAIEmbeddingResponse(canonEmb, reqCtx.RequestedModel, reqCtx.CanonEmbed.EncodingFormat)
	if renderErr != nil {
		return attemptResult{
			statusCode: http.StatusInternalServerError,
			endReason:  EndReasonError,
			err: &GatewayError{
				Code:      "conversion_error",
				Status:    http.StatusInternalServerError,
				Message:   "failed to render embedding response",
				Retryable: false,
				Cause:     renderErr,
			},
		}
	}
	rendered, err := json.Marshal(oaEmb)
	if err != nil {
		return attemptResult{
			statusCode: http.StatusInternalServerError,
			endReason:  EndReasonError,
			err: &GatewayError{
				Code:      "conversion_error",
				Status:    http.StatusInternalServerError,
				Message:   "failed to encode embedding response",
				Retryable: false,
				Cause:     err,
			},
		}
	}

	writeRawJSONResponse(w, ch.ID, attempt.Index+1, rendered)
	return attemptResult{
		wroteResponse: true,
		statusCode:    http.StatusOK,
		endReason:     EndReasonDone,
		usage:         canonEmb.Usage,
	}
}

func renderNonStreamChatResponse(reqCtx *RequestContext, canonResp *canon.ChatResponse) ([]byte, error) {
	switch reqCtx.EntryProtocol {
	case EntryAnthropic:
		cl, err := convert.CanonToClaudeResponse(canonResp, reqCtx.RequestedModel)
		if err != nil {
			return nil, err
		}
		return json.Marshal(cl)
	case EntryOpenAIResponses:
		responsesReq, _ := reqCtx.Parsed.(*dto.ResponsesRequest)
		oa, err := convert.CanonToOpenAIResponsesResponse(canonResp, reqCtx.RequestedModel, responsesReq)
		if err != nil {
			return nil, err
		}
		return json.Marshal(oa)
	default:
		oa, err := convert.CanonToOpenAIChatResponse(canonResp, reqCtx.RequestedModel)
		if err != nil {
			return nil, err
		}
		return json.Marshal(oa)
	}
}

func writeRawJSONResponse(w http.ResponseWriter, channelID int64, attempts int, body []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("X-Weirgate-Channel", strconv.FormatInt(channelID, 10))
	h.Set("X-Weirgate-Attempts", strconv.Itoa(attempts))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

type progressTimeoutReader struct {
	r       io.Reader
	timer   *time.Timer
	timeout time.Duration
}

func (p *progressTimeoutReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		resetTimer(p.timer, p.timeout)
	}
	return n, err
}

func readResponseBodyWithTimeout(body io.Reader, maxBytes int64, timeout time.Duration, onTimeout func()) ([]byte, error) {
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	timer := time.AfterFunc(timeout, onTimeout)
	defer timer.Stop()

	pr := &progressTimeoutReader{
		r:       io.LimitReader(body, maxBytes),
		timer:   timer,
		timeout: timeout,
	}
	return io.ReadAll(pr)
}
