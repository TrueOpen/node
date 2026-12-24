// Package interblockcache is a drop-in replacement for the SDK inter-block
// cache (cosmossdk.io/store/cache) that cannot be left holding a stale value.
//
// The SDK cache is shared by FinalizeBlock, which writes through it when the
// block's state is flushed, and by the gRPC/REST Simulate service, which reads
// through it on checkState outside the ABCI lock. Its Get fills the cache after
// reading the underlying store without any ordering against Set, so a Simulate
// that reads a key just before FinalizeBlock writes it can put the pre-block
// value back after Set has stored the new one. Later blocks on that node then
// read the stale value and compute a different AppHash (testnet t04, height
// 462353, 2026-12-22).
//
// Here a cache miss holds a per-store mutex across "read the store, fill the
// cache", and Set/Delete hold the same mutex across "update the cache, update
// the store". A fill can therefore never interleave with a write. Cache hits
// stay lock-free. Only the write-through path is affected; the cached values
// are exactly what the store holds, so state and AppHash are unchanged.
package interblockcache

import (
	"fmt"
	"sync"

	lru "github.com/hashicorp/golang-lru"

	"cosmossdk.io/store/cachekv"
	storetypes "cosmossdk.io/store/types"
)

// DefaultSize matches cosmossdk.io/store/cache.DefaultCommitKVStoreCacheSize.
const DefaultSize uint = 1000

var (
	_ storetypes.CommitKVStore             = (*Store)(nil)
	_ storetypes.MultiStorePersistentCache = (*Manager)(nil)
)

// Store wraps a CommitKVStore with an ARC cache whose fills and writes are
// ordered by mu.
type Store struct {
	storetypes.CommitKVStore
	cache *lru.ARCCache
	mu    sync.Mutex
}

// NewStore wraps store with a cache of size entries.
func NewStore(store storetypes.CommitKVStore, size uint) *Store {
	cache, err := lru.NewARC(int(size))
	if err != nil {
		panic(fmt.Errorf("failed to create KVStore cache: %w", err))
	}
	return &Store{CommitKVStore: store, cache: cache}
}

// CacheWrap implements CacheWrapper, as the SDK cache does.
func (s *Store) CacheWrap() storetypes.CacheWrap {
	return cachekv.NewStore(s)
}

// Get returns the cached value, or reads the store and caches the result.
func (s *Store) Get(key []byte) []byte {
	storetypes.AssertValidKey(key)
	keyStr := string(key)
	if v, ok := s.cache.Get(keyStr); ok {
		return v.([]byte)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A writer may have filled the key while we waited for the lock.
	if v, ok := s.cache.Get(keyStr); ok {
		return v.([]byte)
	}
	value := s.CommitKVStore.Get(key)
	s.cache.Add(keyStr, value)
	return value
}

// Set writes the cache and the store as one step with respect to fills.
func (s *Store) Set(key, value []byte) {
	storetypes.AssertValidKey(key)
	storetypes.AssertValidValue(value)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cache.Add(string(key), value)
	s.CommitKVStore.Set(key, value)
}

// Delete removes the key from the cache and the store as one step with
// respect to fills.
func (s *Store) Delete(key []byte) {
	storetypes.AssertValidKey(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cache.Remove(string(key))
	s.CommitKVStore.Delete(key)
}

// Manager implements MultiStorePersistentCache with Store.
type Manager struct {
	size   uint
	mu     sync.Mutex
	caches map[string]storetypes.CommitKVStore
}

// NewManager returns a manager whose stores cache size entries each.
func NewManager(size uint) *Manager {
	return &Manager{size: size, caches: make(map[string]storetypes.CommitKVStore)}
}

// GetStoreCache returns the cache for key, creating it around store.
func (m *Manager) GetStoreCache(key storetypes.StoreKey, store storetypes.CommitKVStore) storetypes.CommitKVStore {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.caches[key.Name()] == nil {
		m.caches[key.Name()] = NewStore(store, m.size)
	}
	return m.caches[key.Name()]
}

// Unwrap returns the underlying store for key, or nil.
func (m *Manager) Unwrap(key storetypes.StoreKey) storetypes.CommitKVStore {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ckv, ok := m.caches[key.Name()]; ok {
		return ckv.(*Store).CommitKVStore
	}
	return nil
}

// Reset drops every cache.
func (m *Manager) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.caches {
		delete(m.caches, k)
	}
}
