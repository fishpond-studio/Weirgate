// Package claude implements the Anthropic Messages API upstream adaptor.
package claude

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
	anthropicVersion = "2023-06-01"
	initialScanBuf   = 64 * 1024
	maxScanBuf       = 4 * 1024 * 1024
)

// Adaptor implements ChatAdaptor for Anthropic Claude upstreams.
type Adaptor struct{}

func (a *Adaptor) Name() string { return "claude" }

func (a *Adaptor) ExpectsTerminal() bool { return true }

func (a *Adaptor) BuildURL(baseURL, _ string, _ bool) string {
	return strings.TrimSuffix(baseURL, "/") + "/messages"
}

func (a *Adaptor) SetHeaders(h http.Header, apiKey string, stream bool) {
	h.Set("x-api-key", apiKey)
	h.Set("anthropic-version", anthropicVersion)
	h.Set("Content-Type", "application/json")
	if stream {
		h.Set("Accept", "text/event-stream")
	} else {
		h.Set("Accept", "application/json")
	}
}

func (a *Adaptor) TransformRequest(req *canon.ChatRequest, defaultMaxTokens int) ([]byte, error) {
	clReq, err := convert.CanonToClaudeRequest(req, defaultMaxTokens)
	if err != nil {
		return nil, err
	}
	return json.Marshal(clReq)
}

func (a *Adaptor) ParseResponse(body []byte, fallbackModel string) (*canon.ChatResponse, error) {
	var clResp dto.ClaudeResponse
	if err := json.Unmarshal(body, &clResp); err != nil {
		return nil, fmt.Errorf("decode claude response: %w", err)
	}
	if clResp.Model == "" {
		clResp.Model = fallbackModel
	}
	return convert.ClaudeResponseToCanon(&clResp)
}

func (a *Adaptor) ParseStream(ctx context.Context, r io.Reader, _ string) (<-chan canon.StreamEvent, error) {
	ch := make(chan canon.StreamEvent, 16)
	go func() {
		defer close(ch)

		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 0, initialScanBuf), maxScanBuf)
		state := convert.NewClaudeStreamState()

		send := func(ev canon.StreamEvent) bool {
			select {
			case <-ctx.Done():
				return false
			case ch <- ev:
				return true
			}
		}

		var eventType string
		for scanner.Scan() {
			line := strings.TrimRight(scanner.Text(), "\r")
			if line == "" {
				eventType = ""
				continue
			}
			if strings.HasPrefix(line, "event:") {
				eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
				continue
			}
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))

			var evt dto.ClaudeStreamEvent
			if err := json.Unmarshal([]byte(data), &evt); err != nil {
				send(canon.StreamEvent{Type: canon.EventError, Err: fmt.Errorf("parse claude stream event: %w", err)})
				return
			}
			if eventType != "" {
				evt.Type = eventType
			}

			evts, err := state.EventToCanon(&evt)
			if err != nil {
				send(canon.StreamEvent{Type: canon.EventError, Err: err})
				return
			}
			for _, ev := range evts {
				if !send(ev) {
					return
				}
				if ev.Type == canon.EventError || ev.Type == canon.EventMessageStop {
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
