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

// TestBranchSurvivesLaterCommits reads branches opened before later commits,
// concurrently with each other. Commits do not overlap the reads: rootmulti and
// iavl update their latest version without a lock that queries take, with or
// without this package, and the race detector reports it.
func TestBranchSurvivesLaterCommits(t *testing.T) {
	parent := newParent(t)
	parent.commit("v1")
	s := New(parent)

	for h := int64(1); h <= 20; h++ {
		var branches []storetypes.CacheMultiStore
		for range 8 {
			ms, err := s.CacheMultiStoreWithVersion(h)
			require.NoError(t, err)
			branches = append(branches, ms)
		}
		parent.commit(fmt.Sprintf("v%d", h+1))

		var wg sync.WaitGroup
		for _, ms := range branches {
			wg.Add(1)
			go func() {
				defer wg.Done()
				kv := ms.GetKVStore(testKey)
				want := fmt.Sprintf("v%d", h)
				if got := string(kv.Get([]byte("k"))); got != want {
					t.Errorf("height %d: got %s", h, got)
				}
				it := kv.Iterator(nil, nil)
				defer it.Close()
				if !it.Valid() || string(it.Value()) != want {
					t.Errorf("height %d: wrong iteration", h)
				}
			}()
		}
		wg.Wait()
	}
}
