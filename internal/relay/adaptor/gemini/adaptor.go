// Package gemini implements the Google Gemini upstream adaptor.
package gemini

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/convert"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

const (
	initialScanBuf = 64 * 1024
	maxScanBuf     = 4 * 1024 * 1024
)

// Adaptor implements ChatAdaptor and EmbeddingAdaptor for Google Gemini upstreams.
type Adaptor struct{}

func (a *Adaptor) Name() string { return "gemini" }

// ExpectsTerminal returns false because Gemini SSE streams terminate cleanly on
// HTTP EOF without sending [DONE] or message_stop.
func (a *Adaptor) ExpectsTerminal() bool { return false }

func (a *Adaptor) BuildURL(baseURL, upstreamModel string, stream bool) string {
	root := strings.TrimSuffix(baseURL, "/")
	escapedModel := url.PathEscape(upstreamModel)
	if stream {
		return root + "/models/" + escapedModel + ":streamGenerateContent?alt=sse"
	}
	return root + "/models/" + escapedModel + ":generateContent"
}

func (a *Adaptor) SetHeaders(h http.Header, apiKey string, stream bool) {
	h.Set("x-goog-api-key", apiKey)
	h.Set("Content-Type", "application/json")
	if stream {
		h.Set("Accept", "text/event-stream")
	} else {
		h.Set("Accept", "application/json")
	}
}

func (a *Adaptor) TransformRequest(req *canon.ChatRequest, defaultMaxTokens int) ([]byte, error) {
	// Gemini has no separate max_tokens field: the resolved budget must be
	// written into generationConfig.maxOutputTokens or the upstream falls back
	// to its own default and may generate more than admission reserved.
	cloned := *req
	if cloned.MaxTokens == nil && defaultMaxTokens > 0 {
		cloned.MaxTokens = &defaultMaxTokens
	}
	gemReq, err := convert.CanonToGeminiRequest(&cloned)
	if err != nil {
		return nil, err
	}
	return json.Marshal(gemReq)
}

func (a *Adaptor) ParseResponse(body []byte, fallbackModel string) (*canon.ChatResponse, error) {
	var gemResp dto.GeminiResponse
	if err := json.Unmarshal(body, &gemResp); err != nil {
		return nil, fmt.Errorf("decode gemini response: %w", err)
	}
	return convert.GeminiResponseToCanon(&gemResp, fallbackModel)
}

func (a *Adaptor) ParseStream(ctx context.Context, r io.Reader, fallbackModel string) (<-chan canon.StreamEvent, error) {
	ch := make(chan canon.StreamEvent, 16)
	go func() {
		defer close(ch)

		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 0, initialScanBuf), maxScanBuf)
		state := convert.NewGeminiStreamState(fallbackModel)

		send := func(ev canon.StreamEvent) bool {
			select {
			case <-ctx.Done():
				return false
			case ch <- ev:
				return true
			}
		}

		receivedAny := false
		for scanner.Scan() {
			line := strings.TrimRight(scanner.Text(), "\r")
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data == "" || data == "[DONE]" {
				continue
			}

			var chunk dto.GeminiResponse
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				send(canon.StreamEvent{Type: canon.EventError, Err: fmt.Errorf("parse gemini stream chunk: %w", err)})
				return
			}
			receivedAny = true
			evts, err := state.ChunkToCanon(&chunk)
			if err != nil {
				send(canon.StreamEvent{Type: canon.EventError, Err: err})
				return
			}
			for _, ev := range evts {
				if !send(ev) {
					return
				}
				if ev.Type == canon.EventError {
					return
				}
			}
		}

		if err := scanner.Err(); err != nil {
			if ctx.Err() == nil {
				send(canon.StreamEvent{Type: canon.EventError, Err: err})
			}
			return
		}

		if receivedAny && ctx.Err() == nil {
			for _, ev := range state.FinishToCanon() {
				if !send(ev) {
					return
				}
			}
		}
	}()
	return ch, nil
}

func (a *Adaptor) BuildEmbeddingURL(baseURL, upstreamModel string) string {
	return strings.TrimSuffix(baseURL, "/") + "/models/" + url.PathEscape(upstreamModel) + ":batchEmbedContents"
}

func (a *Adaptor) SetEmbeddingHeaders(h http.Header, apiKey string) {
	h.Set("x-goog-api-key", apiKey)
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json")
}

func (a *Adaptor) TransformEmbeddingRequest(req *canon.EmbeddingRequest, upstreamModel string) ([]byte, error) {
	gemReq, err := convert.CanonToGeminiEmbeddingRequest(req, upstreamModel)
	if err != nil {
		return nil, err
	}
	return json.Marshal(gemReq)
}

func (a *Adaptor) ParseEmbeddingResponse(body []byte, fallbackModel string) (*canon.EmbeddingResponse, error) {
	var gemResp dto.GeminiEmbedBatchResponse
	if err := json.Unmarshal(body, &gemResp); err != nil {
		return nil, fmt.Errorf("decode gemini embedding response: %w", err)
	}
	return convert.GeminiEmbeddingResponseToCanon(&gemResp, fallbackModel)
}
