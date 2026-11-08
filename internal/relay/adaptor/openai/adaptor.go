// Package openai implements the OpenAI-compatible upstream adaptor.
package openai

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/fishpond-studio/Weirgate/protocol/canon"
	"github.com/fishpond-studio/Weirgate/protocol/convert"
	"github.com/fishpond-studio/Weirgate/protocol/dto"
)

const (
	initialScanBuf = 64 * 1024
	maxScanBuf     = 4 * 1024 * 1024 // 4 MiB to accommodate >2MB single-line chunks
)

// Adaptor implements ChatAdaptor and EmbeddingAdaptor for OpenAI-compatible upstreams.
type Adaptor struct{}

func (a *Adaptor) Name() string { return "openai" }

func (a *Adaptor) ExpectsTerminal() bool { return true }

func (a *Adaptor) BuildURL(baseURL, _ string, _ bool) string {
	return strings.TrimSuffix(baseURL, "/") + "/chat/completions"
}

func (a *Adaptor) SetHeaders(h http.Header, apiKey string, stream bool) {
	h.Set("Authorization", "Bearer "+apiKey)
	h.Set("Content-Type", "application/json")
	if stream {
		h.Set("Accept", "text/event-stream")
	} else {
		h.Set("Accept", "application/json")
	}
}

func (a *Adaptor) TransformRequest(req *canon.ChatRequest, defaultMaxTokens int) ([]byte, error) {
	cloned := *req
	if cloned.MaxTokens == nil && defaultMaxTokens > 0 {
		cloned.MaxTokens = &defaultMaxTokens
	}
	oaReq, err := convert.CanonToOpenAIChatRequest(&cloned)
	if err != nil {
		return nil, err
	}
	return json.Marshal(oaReq)
}

func (a *Adaptor) ParseResponse(body []byte, fallbackModel string) (*canon.ChatResponse, error) {
	var oaResp dto.ChatResponse
	if err := json.Unmarshal(body, &oaResp); err != nil {
		return nil, fmt.Errorf("decode openai response: %w", err)
	}
	if oaResp.Model == "" {
		oaResp.Model = fallbackModel
	}
	return convert.OpenAIChatResponseToCanon(&oaResp)
}

func (a *Adaptor) ParseStream(ctx context.Context, r io.Reader, _ string) (<-chan canon.StreamEvent, error) {
	ch := make(chan canon.StreamEvent, 16)
	go func() {
		defer close(ch)

		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 0, initialScanBuf), maxScanBuf)
		state := convert.NewOpenAIStreamState()

		send := func(ev canon.StreamEvent) bool {
			select {
			case <-ctx.Done():
				return false
			case ch <- ev:
				return true
			}
		}

		for scanner.Scan() {
			line := strings.TrimRight(scanner.Text(), "\r")
			var data string
			switch {
			case strings.HasPrefix(line, "data: "):
				data = strings.TrimPrefix(line, "data: ")
			case strings.HasPrefix(line, "data:"):
				data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			default:
				continue
			}

			if data == "[DONE]" {
				for _, ev := range state.DoneToCanon() {
					if !send(ev) {
						return
					}
				}
				return
			}

			var chunk dto.ChatStreamChunk
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				send(canon.StreamEvent{Type: canon.EventError, Err: fmt.Errorf("parse openai stream chunk: %w", err)})
				return
			}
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

		if err := scanner.Err(); err != nil && ctx.Err() == nil {
			send(canon.StreamEvent{Type: canon.EventError, Err: err})
		}
	}()
	return ch, nil
}

func (a *Adaptor) BuildEmbeddingURL(baseURL, _ string) string {
	return strings.TrimSuffix(baseURL, "/") + "/embeddings"
}

func (a *Adaptor) SetEmbeddingHeaders(h http.Header, apiKey string) {
	h.Set("Authorization", "Bearer "+apiKey)
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json")
}

func (a *Adaptor) TransformEmbeddingRequest(req *canon.EmbeddingRequest, upstreamModel string) ([]byte, error) {
	cloned := *req
	if upstreamModel != "" {
		cloned.Model = upstreamModel
	}
	oaReq, err := convert.CanonToOpenAIEmbeddingRequest(&cloned)
	if err != nil {
		return nil, err
	}
	return json.Marshal(oaReq)
}

func (a *Adaptor) ParseEmbeddingResponse(body []byte, fallbackModel string) (*canon.EmbeddingResponse, error) {
	var oaResp dto.EmbeddingResponse
	if err := json.Unmarshal(body, &oaResp); err != nil {
		return nil, fmt.Errorf("decode openai embedding response: %w", err)
	}
	if oaResp.Model == "" {
		oaResp.Model = fallbackModel
	}
	return convert.OpenAIEmbeddingResponseToCanon(&oaResp)
}
