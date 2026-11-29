package channelquota

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/channel"
)

const (
	StateOK          = "ok"
	StateUnsupported = "unsupported"
	StateError       = "error"
	StateUnknown     = "unknown"

	SourceResponseHeaders   = "response_headers"
	SourceCustom            = "custom"
	SourceOpenRouterCredits = "openrouter_credits"
	SourceDeepSeekBalance   = "deepseek_balance"
	SourceMoonshotBalance   = "moonshot_balance"
	SourceNewAPIBalance     = "newapi_balance"
	SourceSub2APIBalance    = "sub2api_balance"

	successTTL     = 5 * time.Minute
	errorTTL       = time.Minute
	unsupportedTTL = time.Hour
)

type Snapshot struct {
	State         string      `json:"state"`
	Source        string      `json:"source,omitempty"`
	CheckedAt     string      `json:"checked_at,omitempty"`
	LastSuccessAt string      `json:"last_success_at,omitempty"`
	Stale         bool        `json:"stale"`
	Items         []Item      `json:"items"`
	Error         *QueryError `json:"error,omitempty"`
}

type Item struct {
	Key       string   `json:"key"`
	Label     string   `json:"label"`
	PlanName  string   `json:"plan_name,omitempty"`
	Scope     string   `json:"scope,omitempty"`
	Limit     *float64 `json:"limit,omitempty"`
	Used      *float64 `json:"used,omitempty"`
	Remaining *float64 `json:"remaining,omitempty"`
	Unit      string   `json:"unit"`
	Window    string   `json:"window,omitempty"`
	ResetAt   string   `json:"reset_at,omitempty"`
	Unlimited bool     `json:"unlimited,omitempty"`
	Extra     string   `json:"extra,omitempty"`
}

type QueryError struct {
	Code              string `json:"code"`
	Message           string `json:"message"`
	RetryAfterSeconds int    `json:"retry_after_seconds,omitempty"`
}

type cacheEntry struct {
	snapshot   Snapshot
	lastGood   Snapshot
	lastGoodAt time.Time
	expiresAt  time.Time
}

type refreshCall struct {
	done   chan struct{}
	cancel context.CancelFunc
	force  bool
	result Snapshot
}

type Service struct {
	mu       sync.Mutex
	entries  map[int64]cacheEntry
	versions map[int64]uint64
	calls    map[int64]*refreshCall
	now      func() time.Time
	client   func(*channel.Channel) (httpDoer, error)
}

type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

func NewService() *Service {
	return &Service{
		entries:  make(map[int64]cacheEntry),
		versions: make(map[int64]uint64),
		calls:    make(map[int64]*refreshCall),
		now:      time.Now,
		client:   newHTTPClient,
	}
}

func Unknown() Snapshot {
	return Snapshot{State: StateUnknown, Items: []Item{}}
}

func Unsupported() Snapshot {
	return Snapshot{State: StateUnsupported, Items: []Item{}}
}

func Failure(code, message string) Snapshot {
	now := time.Now().UTC().Format(time.RFC3339)
	return Snapshot{
		State:     StateError,
		CheckedAt: now,
		Items:     []Item{},
		Error:     &QueryError{Code: code, Message: message},
	}
}

func (s *Service) Snapshot(id int64) Snapshot {
	s.mu.Lock()
	entry, ok := s.entries[id]
	now := s.now()
	s.mu.Unlock()
	if !ok {
		return Unknown()
	}
	return entry.view(now)
}

func (s *Service) Invalidate(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.versions[id]++
	delete(s.entries, id)
	if call := s.calls[id]; call != nil {
		call.cancel()
		delete(s.calls, id)
	}
}

func (s *Service) Refresh(ctx context.Context, ch *channel.Channel) Snapshot {
	return s.refresh(ctx, ch, false)
}

func (s *Service) ForceRefresh(ctx context.Context, ch *channel.Channel) Snapshot {
	return s.refresh(ctx, ch, true)
}

func (s *Service) Probe(ctx context.Context, ch *channel.Channel) Snapshot {
	if ch == nil {
		return Failure("invalid_channel", "渠道配置无效")
	}
	return s.fetch(ctx, ch)
}

func (s *Service) refresh(ctx context.Context, ch *channel.Channel, force bool) Snapshot {
	if ch == nil || ch.ID <= 0 {
		return Failure("invalid_channel", "渠道配置无效")
	}

	s.mu.Lock()
	now := s.now()
	if entry, ok := s.entries[ch.ID]; ok && !force && now.Before(entry.expiresAt) {
		s.mu.Unlock()
		return entry.view(now)
	}
	if call, ok := s.calls[ch.ID]; ok {
		s.mu.Unlock()
		select {
		case <-call.done:
			if force && !call.force {
				// A force refresh must not inherit an ordinary refresh result.
				return s.refresh(ctx, ch, true)
			}
			return cloneSnapshot(call.result)
		case <-ctx.Done():
			return Failure("timeout", "查询上游额度超时")
		}
	}
	version := s.versions[ch.ID]
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	call := &refreshCall{done: make(chan struct{}), cancel: cancel, force: force}
	s.calls[ch.ID] = call
	s.mu.Unlock()

	go func() {
		defer cancel()
		snapshot := s.safeFetch(callCtx, ch)

		s.mu.Lock()
		if s.versions[ch.ID] == version {
			entry := s.entries[ch.ID]
			switch snapshot.State {
			case StateOK:
				entry.lastGood = cloneSnapshot(snapshot)
				entry.lastGoodAt = s.now()
				entry.expiresAt = entry.lastGoodAt.Add(successTTL)
			case StateUnsupported:
				entry.expiresAt = s.now().Add(unsupportedTTL)
			default:
				if !entry.lastGoodAt.IsZero() {
					snapshot.Source = entry.lastGood.Source
					snapshot.Items = cloneItems(entry.lastGood.Items)
					snapshot.LastSuccessAt = entry.lastGood.CheckedAt
				}
				entry.expiresAt = s.now().Add(errorTTL)
			}
			snapshot.Stale = !entry.lastGoodAt.IsZero() && s.now().Sub(entry.lastGoodAt) > successTTL
			entry.snapshot = cloneSnapshot(snapshot)
			s.entries[ch.ID] = entry
			call.result = cloneSnapshot(snapshot)
		} else {
			call.result = Unknown()
		}
		if s.calls[ch.ID] == call {
			delete(s.calls, ch.ID)
		}
		close(call.done)
		s.mu.Unlock()
	}()

	select {
	case <-call.done:
		return cloneSnapshot(call.result)
	case <-ctx.Done():
		return Failure("timeout", "查询上游额度超时")
	}
}

func (s *Service) safeFetch(ctx context.Context, ch *channel.Channel) (snapshot Snapshot) {
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Error("quota refresh panic", "channel_id", ch.ID, "panic_type", fmt.Sprintf("%T", recovered))
			snapshot = Failure("internal_error", "额度查询失败")
			snapshot.CheckedAt = s.now().UTC().Format(time.RFC3339)
			snapshot.Items = []Item{}
		}
	}()
	return s.fetch(ctx, ch)
}

func (s *Service) fetch(ctx context.Context, ch *channel.Channel) Snapshot {
	if !IsSupported(ch) {
		snapshot := Unsupported()
		snapshot.CheckedAt = s.now().UTC().Format(time.RFC3339)
		return snapshot
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	client, err := s.client(ch)
	if err != nil {
		return Failure("invalid_proxy", "渠道出站代理配置无效")
	}
	if closer, ok := client.(interface{ CloseIdleConnections() }); ok {
		defer closer.CloseIdleConnections()
	}
	p := prober{service: s, ctx: ctx, channel: ch, client: client}
	now := s.now().UTC().Format(time.RFC3339)

	var snapshot Snapshot
	if ch.QuotaConfig.Enabled {
		switch ch.QuotaConfig.Mode {
		case channel.QuotaModeScript:
			snapshot = p.script()
		default:
			snapshot = p.custom()
		}
	} else {
		switch ch.Type {
		case channel.ProtocolClaude:
			snapshot = Unsupported()
		case channel.ProtocolGemini:
			snapshot = p.headers()
		default:
			snapshot = p.compatible()
		}
	}
	snapshot.CheckedAt = now
	if snapshot.Items == nil {
		snapshot.Items = []Item{}
	}
	return snapshot
}

func (e cacheEntry) view(now time.Time) Snapshot {
	snapshot := cloneSnapshot(e.snapshot)
	snapshot.Stale = !e.lastGoodAt.IsZero() && now.Sub(e.lastGoodAt) > successTTL
	return snapshot
}

func cloneSnapshot(s Snapshot) Snapshot {
	s.Items = cloneItems(s.Items)
	if s.Error != nil {
		err := *s.Error
		s.Error = &err
	}
	return s
}

func cloneItems(items []Item) []Item {
	if items == nil {
		return []Item{}
	}
	out := make([]Item, len(items))
	copy(out, items)
	for i := range out {
		if out[i].Limit != nil {
			v := *out[i].Limit
			out[i].Limit = &v
		}
		if out[i].Used != nil {
			v := *out[i].Used
			out[i].Used = &v
		}
		if out[i].Remaining != nil {
			v := *out[i].Remaining
			out[i].Remaining = &v
		}
	}
	return out
}
