package querysnapshot

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/stretchr/testify/require"

	"cosmossdk.io/log"
	"cosmossdk.io/store/metrics"
	"cosmossdk.io/store/rootmulti"
	storetypes "cosmossdk.io/store/types"
)

var testKey = storetypes.NewKVStoreKey("test")

// countingStore counts the snapshots opened from a real IAVL multistore.
type countingStore struct {
	*rootmulti.Store
	opened atomic.Int64
	fail   atomic.Bool
}

func (c *countingStore) CacheMultiStoreWithVersion(version int64) (storetypes.CacheMultiStore, error) {
	c.opened.Add(1)
	if c.fail.Load() {
		return nil, errors.New("open failed")
	}
	return c.Store.CacheMultiStoreWithVersion(version)
}

func newParent(t *testing.T) *countingStore {
	t.Helper()
	rs := rootmulti.NewStore(dbm.NewMemDB(), log.NewNopLogger(), metrics.NewNoOpMetrics())
	rs.MountStoreWithDB(testKey, storetypes.StoreTypeIAVL, nil)
	require.NoError(t, rs.LoadLatestVersion())
	return &countingStore{Store: rs}
}

// commit writes value under "k" and commits the next height.
func (c *countingStore) commit(value string) {
	c.GetCommitKVStore(testKey).Set([]byte("k"), []byte(value))
	c.Commit()
}

func read(t *testing.T, s *Store, version int64) string {
	t.Helper()
	ms, err := s.CacheMultiStoreWithVersion(version)
	require.NoError(t, err)
	return string(ms.GetKVStore(testKey).Get([]byte("k")))
}

func TestQueriesAtOneHeightShareOneSnapshot(t *testing.T) {
	parent := newParent(t)
	parent.commit("v1")
	s := New(parent)

	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ms, err := s.CacheMultiStoreWithVersion(1)
			if err != nil || string(ms.GetKVStore(testKey).Get([]byte("k"))) != "v1" {
				t.Errorf("wrong read: %v", err)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, int64(1), parent.opened.Load())
}

func TestEachHeightReadsItsOwnState(t *testing.T) {
	parent := newParent(t)
	s := New(parent)
	for h := int64(1); h <= 6; h++ {
		parent.commit(fmt.Sprintf("v%d", h))
		require.Equal(t, fmt.Sprintf("v%d", h), read(t, s, h))
		if h > 1 {
			require.Equal(t, fmt.Sprintf("v%d", h-1), read(t, s, h-1))
		}
	}
	require.Equal(t, "v1", read(t, s, 1), "an old height is opened directly")
	require.LessOrEqual(t, len(s.snapshots), keepVersions+1)
	require.NotContains(t, s.snapshots, int64(1))
}

func TestQueryWritesStayPrivate(t *testing.T) {
	parent := newParent(t)
	parent.commit("v1")
	s := New(parent)

	ms, err := s.CacheMultiStoreWithVersion(1)
	require.NoError(t, err)
	ms.GetKVStore(testKey).Set([]byte("k"), []byte("changed"))
	require.Equal(t, "v1", read(t, s, 1))
}

func TestFailedOpenIsRetried(t *testing.T) {
	parent := newParent(t)
	parent.commit("v1")
	s := New(parent)

	parent.fail.Store(true)
	_, err := s.CacheMultiStoreWithVersion(1)
	require.ErrorContains(t, err, "open failed")
	parent.fail.Store(false)
	require.Equal(t, "v1", read(t, s, 1))
}

func TestReadsDuringCommits(t *testing.T) {
	parent := newParent(t)
	parent.commit("v1")
	s := New(parent)

	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				h := s.LatestVersion()
				ms, err := s.CacheMultiStoreWithVersion(h)
				if err != nil {
					t.Errorf("height %d: %v", h, err)
					return
				}
				kv := ms.GetKVStore(testKey)
				if got, want := string(kv.Get([]byte("k"))), fmt.Sprintf("v%d", h); got != want {
					t.Errorf("height %d: got %s", h, got)
					return
				}
				it := kv.Iterator(nil, nil)
				for ; it.Valid(); it.Next() {
					_ = it.Value()
				}
				_ = it.Close()
			}
		}()
	}
	for h := 2; h <= 60; h++ {
		parent.commit(fmt.Sprintf("v%d", h))
	}
	close(done)
	wg.Wait()
}
