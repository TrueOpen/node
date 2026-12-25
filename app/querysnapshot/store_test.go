package querysnapshot

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/stretchr/testify/require"

	"cosmossdk.io/log"
	"cosmossdk.io/store/metrics"
	"cosmossdk.io/store/rootmulti"
	"cosmossdk.io/store/snapshots"
	snapshottypes "cosmossdk.io/store/snapshots/types"
	storetypes "cosmossdk.io/store/types"
)

var testKey = storetypes.NewKVStoreKey("test")

// countingStore counts the snapshots opened from a real IAVL multistore.
type countingStore struct {
	*rootmulti.Store
	opened atomic.Int64
	latest atomic.Int64
	fail   atomic.Bool
}

func (c *countingStore) CacheMultiStoreWithVersion(version int64) (storetypes.CacheMultiStore, error) {
	c.opened.Add(1)
	if c.fail.Load() {
		return nil, errors.New("open failed")
	}
	return c.Store.CacheMultiStoreWithVersion(version)
}

func (c *countingStore) LatestVersion() int64 {
	c.latest.Add(1)
	return c.Store.LatestVersion()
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

// commitWith commits one block the way the application does.
func (c *countingStore) commitWith(s *Store, value string) {
	s.CommitStarted()
	c.commit(value)
	s.CommitDone()
}

// The parent answers until the first commit ends and while one is under way;
// between commits its answer is remembered.
func TestLatestVersionEqualsTheParents(t *testing.T) {
	parent := newParent(t)
	parent.commit("v1")
	s := New(parent)
	require.Equal(t, int64(1), s.LatestVersion(), "before the first commit seen here")

	for h := int64(2); h <= 5; h++ {
		s.CommitStarted()
		require.Equal(t, h-1, s.LatestVersion(), "the new height is not readable yet")
		parent.commit(fmt.Sprintf("v%d", h))
		require.Equal(t, h, s.LatestVersion(), "committed, the application not done yet")
		s.CommitDone()

		before := parent.latest.Load()
		for range 100 {
			require.Equal(t, h, s.LatestVersion())
		}
		require.Equal(t, fmt.Sprintf("v%d", h), read(t, s, h))
		require.Equal(t, before, parent.latest.Load(), "a query asked the parent between two commits")
		require.Equal(t, h, parent.Store.LatestVersion())
	}
	// A commit that does not end leaves the answer to the parent.
	s.CommitStarted()
	parent.commit("v6")
	require.Equal(t, int64(6), s.LatestVersion())
}

// A restart, a rollback and a state sync start from a new Store, which must not
// know a height of its own.
func TestLatestVersionAfterRestartRollbackAndRestore(t *testing.T) {
	db := dbm.NewMemDB()
	open := func() *countingStore {
		rs := rootmulti.NewStore(db, log.NewNopLogger(), metrics.NewNoOpMetrics())
		rs.MountStoreWithDB(testKey, storetypes.StoreTypeIAVL, nil)
		require.NoError(t, rs.LoadLatestVersion())
		return &countingStore{Store: rs}
	}
	parent := open()
	s := New(parent)
	for h := 1; h <= 4; h++ {
		parent.commitWith(s, fmt.Sprintf("v%d", h))
	}

	parent = open()
	s = New(parent)
	require.Equal(t, int64(4), s.LatestVersion())
	require.Equal(t, "v4", read(t, s, 4))

	require.NoError(t, parent.RollbackToVersion(2))
	parent = open()
	s = New(parent)
	require.Equal(t, int64(2), s.LatestVersion())
	require.Equal(t, "v2", read(t, s, 2))
	parent.commitWith(s, "w3")
	require.Equal(t, int64(3), s.LatestVersion())
	require.Equal(t, "w3", read(t, s, 3))

	chunks := make(chan io.ReadCloser, 100)
	go func() {
		w := snapshots.NewStreamWriter(chunks)
		defer w.Close()
		if err := parent.Snapshot(3, w); err != nil {
			t.Error(err)
		}
	}()
	synced := newParent(t)
	q := New(synced)
	require.Equal(t, int64(0), q.LatestVersion())
	r, err := snapshots.NewStreamReader(chunks)
	require.NoError(t, err)
	_, err = synced.Restore(3, snapshottypes.CurrentFormat, r)
	require.NoError(t, err)
	require.Equal(t, int64(3), q.LatestVersion())
	require.Equal(t, "w3", read(t, q, 3))
	synced.commitWith(q, "x4")
	require.Equal(t, int64(4), q.LatestVersion())
	require.Equal(t, "x4", read(t, q, 4))
}

// Whatever height a query is told, the state it opens is that height's.
func TestHeightAndStateBelongTogether(t *testing.T) {
	parent := newParent(t)
	parent.commit("v1")
	s := New(parent)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	// The parent's commit holds gate, since rootmulti and iavl themselves race
	// with queries (see TestBranchSurvivesLaterCommits); CommitStarted and
	// CommitDone run outside it, concurrently with the queries.
	var gate sync.RWMutex
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				gate.RLock()
				h := s.LatestVersion()
				ms, err := s.CacheMultiStoreWithVersion(h)
				var got string
				if err == nil {
					got = string(ms.GetKVStore(testKey).Get([]byte("k")))
				}
				gate.RUnlock()
				if err != nil {
					t.Error(err)
					return
				}
				if got != fmt.Sprintf("v%d", h) {
					t.Errorf("height %d reads %s", h, got)
					return
				}
			}
		}()
	}
	for h := 2; h <= 200; h++ {
		s.CommitStarted()
		gate.Lock()
		parent.commit(fmt.Sprintf("v%d", h))
		gate.Unlock()
		s.CommitDone()
	}
	close(stop)
	wg.Wait()
}
