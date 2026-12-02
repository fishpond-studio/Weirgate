package channel

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeStore struct {
	channels  []*Channel
	abilities map[int64][]string
	rules     map[int64][]Rule
	err       error
	mu        sync.Mutex
	calls     int
}

func (f *fakeStore) ListChannels(context.Context) ([]*Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.channels, nil
}

func (f *fakeStore) ListEnabledAbilities(context.Context) (map[int64][]string, error) {
	return f.abilities, nil
}

func (f *fakeStore) ListEnabledRules(context.Context) (map[int64][]Rule, error) {
	return f.rules, nil
}

// callCount reads the call counter under the same lock the writer holds.
func (f *fakeStore) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type fakeCipher struct{ failFor int64 }

func (c fakeCipher) Decrypt(data []byte) (string, error) {
	if c.failFor != 0 {
		return "", errors.New("decrypt failed")
	}
	return "sk-decrypted", nil
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestManager_InitialSnapshotIsEmpty(t *testing.T) {
	m := NewManager(&fakeStore{}, fakeCipher{}, discardLogger())
	assert.Equal(t, 0, m.Get().Len())
	assert.True(t, m.Age() > time.Hour, "a zero builtAt should report a very old cache")
}

func TestManager_RebuildLoadsChannels(t *testing.T) {
	store := &fakeStore{
		channels: []*Channel{
			{ID: 1, Status: StatusEnabled, Models: []string{"m"}, Keys: []Key{{ID: 1, Status: StatusEnabled}}},
			{ID: 2, Status: StatusDisabled, Models: []string{"m"}, Keys: []Key{{ID: 2, Status: StatusEnabled}}},
		},
		abilities: map[int64][]string{1: {"m"}, 2: {"m"}},
		rules:     map[int64][]Rule{1: {{ID: 9, ChannelID: 1, Type: RuleReject}}},
	}
	m := NewManager(store, fakeCipher{}, discardLogger())

	require.NoError(t, m.Rebuild(context.Background()))

	cache := m.Get()
	got := cache.Candidates("m")
	require.Len(t, got, 1, "disabled channels must not be routable")
	assert.Equal(t, int64(1), got[0].ID)
	assert.Equal(t, "sk-decrypted", got[0].PrimaryKey())
	require.Len(t, got[0].Rules, 1)
	assert.Equal(t, RuleReject, got[0].Rules[0].Type)

	// Disabled channels are dropped from the snapshot entirely: they are not
	// routable and carry a decrypted key we do not want to hold in memory.
	_, ok := cache.Channel(2)
	assert.False(t, ok)
}

func TestManager_RebuildSkipsUndecryptableChannel(t *testing.T) {
	store := &fakeStore{
		channels:  []*Channel{{ID: 1, Status: StatusEnabled, Models: []string{"m"}, Keys: []Key{{ID: 1, Status: StatusEnabled}}}},
		abilities: map[int64][]string{1: {"m"}},
	}
	m := NewManager(store, fakeCipher{failFor: 1}, discardLogger())

	require.NoError(t, m.Rebuild(context.Background()))
	assert.Empty(t, m.Get().Candidates("m"), "a channel whose key cannot be decrypted must not be used")
}

func TestManager_RebuildFailureKeepsPrevious(t *testing.T) {
	store := &fakeStore{
		channels:  []*Channel{{ID: 1, Status: StatusEnabled, Models: []string{"m"}, Keys: []Key{{ID: 1, Status: StatusEnabled}}}},
		abilities: map[int64][]string{1: {"m"}},
	}
	m := NewManager(store, fakeCipher{}, discardLogger())
	require.NoError(t, m.Rebuild(context.Background()))
	require.Len(t, m.Get().Candidates("m"), 1)

	store.mu.Lock()
	store.err = errors.New("db down")
	store.mu.Unlock()

	err := m.Rebuild(context.Background())
	require.Error(t, err)
	assert.Len(t, m.Get().Candidates("m"), 1, "a failed rebuild must keep the previous snapshot")
	assert.EqualError(t, m.LastError(), "db down")
}

func TestManager_RebuildClearsLastErrorOnSuccess(t *testing.T) {
	store := &fakeStore{err: errors.New("db down")}
	m := NewManager(store, fakeCipher{}, discardLogger())

	require.Error(t, m.Rebuild(context.Background()))
	require.Error(t, m.LastError())

	store.mu.Lock()
	store.err = nil
	store.mu.Unlock()

	require.NoError(t, m.Rebuild(context.Background()))
	assert.NoError(t, m.LastError())
}

func TestManager_NotifyChangeIsNonBlocking(t *testing.T) {
	m := NewManager(&fakeStore{}, fakeCipher{}, discardLogger())
	// Many notifications in a row must not block or panic.
	for i := 0; i < 100; i++ {
		m.NotifyChange()
	}
}

func TestManager_RunRebuildsOnTrigger(t *testing.T) {
	store := &fakeStore{
		channels:  []*Channel{{ID: 1, Status: StatusEnabled, Models: []string{"m"}, Keys: []Key{{ID: 1, Status: StatusEnabled}}}},
		abilities: map[int64][]string{1: {"m"}},
	}
	m := NewManager(store, fakeCipher{}, discardLogger())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx, time.Hour) // long interval: only the trigger can fire
	}()

	require.Eventually(t, func() bool {
		return len(m.Get().Candidates("m")) == 1
	}, 2*time.Second, 10*time.Millisecond, "initial rebuild should populate the cache")

	m.NotifyChange()
	require.Eventually(t, func() bool {
		return store.callCount() >= 2
	}, 2*time.Second, 10*time.Millisecond)

	cancel()
	<-done
}

func TestManager_RunStopsOnContextCancel(t *testing.T) {
	m := NewManager(&fakeStore{}, fakeCipher{}, discardLogger())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx, 10*time.Millisecond)
	}()

	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop after context cancellation")
	}
}

func TestManager_ConcurrentReadsDuringRebuild(t *testing.T) {
	store := &fakeStore{
		channels:  []*Channel{{ID: 1, Status: StatusEnabled, Models: []string{"m"}, Keys: []Key{{ID: 1, Status: StatusEnabled}}}},
		abilities: map[int64][]string{1: {"m"}},
	}
	m := NewManager(store, fakeCipher{}, discardLogger())
	require.NoError(t, m.Rebuild(context.Background()))

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			_ = m.Rebuild(context.Background())
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 5000; i++ {
			cache := m.Get()
			// Every snapshot must be internally consistent.
			require.Len(t, cache.Candidates("m"), 1)
			_, ok := cache.Channel(1)
			assert.True(t, ok)
		}
	}()
	wg.Wait()
}

// ListChannelKeys mirrors what the real store returns for the fake channels:
// one stored ciphertext per key, so Rebuild can attach and decrypt them.
func (f *fakeStore) ListChannelKeys(context.Context) (map[int64][]KeyRecord, error) {
	out := make(map[int64][]KeyRecord, len(f.channels))
	for _, ch := range f.channels {
		for _, k := range ch.Keys {
			out[ch.ID] = append(out[ch.ID], KeyRecord{
				ID:           k.ID,
				Position:     0,
				Label:        k.Label,
				KeyEncrypted: []byte{byte(k.ID)},
				Weight:       k.Weight,
				Status:       k.Status,
			})
		}
	}
	return out, nil
}

func (f *fakeStore) ReapExpiredKeys(context.Context) (int64, error) { return 0, nil }
