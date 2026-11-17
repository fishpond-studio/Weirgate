// Package redisstore implements Redis-backed stores.
package redisstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/fishpond-studio/Weirgate/internal/auth"
	"github.com/fishpond-studio/Weirgate/internal/httpapi"
	"github.com/redis/go-redis/v9"
)

// Client wraps a Redis client with the operations Weirgate needs.
type Client struct {
	*redis.Client
}

// Open connects to Redis and verifies the connection.
func Open(ctx context.Context, addr, password string, db int) (*Client, error) {
	client := redis.NewClient(&redis.Options{
		Addr:     addr,
		Password: password,
		DB:       db,
	})

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := client.Ping(pingCtx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("ping redis: %w", err)
	}
	return &Client{Client: client}, nil
}

// Ping reports Redis availability as an error.
func (c *Client) Ping(ctx context.Context) error {
	return c.Client.Ping(ctx).Err()
}

// SessionStore stores auth sessions as JSON values.
type SessionStore struct {
	client *Client
}

// NewSessionStore builds a SessionStore.
func NewSessionStore(client *Client) *SessionStore {
	return &SessionStore{client: client}
}

// Get returns the session or nil when the key does not exist.
func (s *SessionStore) Get(ctx context.Context, key string) (*auth.Session, error) {
	raw, err := s.client.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get session: %w", err)
	}

	var sess auth.Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, fmt.Errorf("decode session: %w", err)
	}
	return &sess, nil
}

// Put writes the session with a TTL.
func (s *SessionStore) Put(ctx context.Context, key string, sess *auth.Session, ttl time.Duration) error {
	raw, err := json.Marshal(sess)
	if err != nil {
		return fmt.Errorf("encode session: %w", err)
	}
	if err := s.client.Set(ctx, key, raw, ttl).Err(); err != nil {
		return fmt.Errorf("set session: %w", err)
	}
	return nil
}

// Delete removes a session.
func (s *SessionStore) Delete(ctx context.Context, key string) error {
	return s.client.Del(ctx, key).Err()
}

// LoginStateStore persists OIDC login state between /login and /callback.
type LoginStateStore struct {
	client *Client
}

// NewLoginStateStore builds a LoginStateStore.
func NewLoginStateStore(client *Client) *LoginStateStore {
	return &LoginStateStore{client: client}
}

// Put stores login state with a TTL.
func (l *LoginStateStore) Put(ctx context.Context, state string, st *httpapi.LoginState, ttl time.Duration) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("encode login state: %w", err)
	}
	if err := l.client.Set(ctx, "oidc:state:"+state, raw, ttl).Err(); err != nil {
		return fmt.Errorf("set login state: %w", err)
	}
	return nil
}

// Take atomically reads and deletes login state.
func (l *LoginStateStore) Take(ctx context.Context, state string) (*httpapi.LoginState, error) {
	raw, err := l.client.GetDel(ctx, "oidc:state:"+state).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("take login state: %w", err)
	}

	var st httpapi.LoginState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("decode login state: %w", err)
	}
	return &st, nil
}

// Allow is a fixed-window rate limiter. It returns whether the request is
// allowed, the remaining budget, and an error when Redis is unavailable.
func (s *SessionStore) Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, int, error) {
	bucket := time.Now().UnixNano() / int64(window)
	redisKey := fmt.Sprintf("rate:%s:%d", key, bucket)

	count, err := s.client.Incr(ctx, redisKey).Result()
	if err != nil {
		return false, 0, err
	}
	if count == 1 {
		s.client.Expire(ctx, redisKey, window)
	}

	remaining := limit - int(count)
	if remaining < 0 {
		remaining = 0
	}
	return count <= int64(limit), remaining, nil
}
