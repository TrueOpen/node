// Package querysnapshot lets gRPC and REST queries at the same height share the
// opened store snapshot.
//
// BaseApp opens a fresh snapshot for every query: rootmulti's
// CacheMultiStoreWithVersion looks up the IAVL root of every mounted store in
// the database, even though one query usually reads one or two of them. On a
// node that serves many small queries this dominates: on testnet t04
// (2026-12-23) it was 43% of the process's CPU, and the node fell behind the
// chain head under load.
//
// A committed height never changes, so its snapshot can be reused. Store keeps
// the snapshots of the last few heights and gives every query its own branch of
// one, so a query cannot see another query's writes. Only queries read through
// it (baseapp.SetQueryMultiStore); block execution, CheckTx and Simulate do not,
// so it cannot affect state or the AppHash.
//
// It also answers LatestVersion from memory. rootmulti answers it through
// LastCommitID, which hashes the roots of all mounted stores twice, and BaseApp
// asks two or three times per query: on testnet t04 (2026-12-25) that was 46% of
// everything the process allocated. The application reports the start and the end
// of each commit (CommitStarted, CommitDone). The height is remembered only
// between an end and the next start; at any other time, including before the first
// commit of the process, the parent answers as without this package.
package querysnapshot

import (
	"errors"
	"sync"
	"sync/atomic"

	storetypes "cosmossdk.io/store/types"
)

// keepVersions is how many heights below the latest keep their snapshot, for
// queries that were pinned to a height just before the next block. Queries at
// older heights open their own snapshot, as without this package, so pruning
// never removes a version that is held here.
const keepVersions = 2

var _ storetypes.MultiStore = (*Store)(nil)

var errOpenPanicked = errors.New("opening the query snapshot panicked")

// Store is a query-only MultiStore that shares the snapshots of recent heights.
type Store struct {
	storetypes.MultiStore

	mu        sync.Mutex
	snapshots map[int64]*snapshot

	// latest is the parent's latest version between two commits, 0 when unknown.
	latest atomic.Int64
}

// snapshot is the opened state of one height. ready is closed once ms and err
// are set, so concurrent queries at a new height open it only once.
type snapshot struct {
	ready chan struct{}
	ms    storetypes.CacheMultiStore
	err   error
}

// New returns a Store that opens its snapshots from parent.
func New(parent storetypes.MultiStore) *Store {
	return &Store{MultiStore: parent, snapshots: make(map[int64]*snapshot)}
}

// LatestVersion returns the height of the last commit, as the parent does.
func (s *Store) LatestVersion() int64 {
	if v := s.latest.Load(); v != 0 {
		return v
	}
	return s.MultiStore.LatestVersion()
}

// CommitStarted must be called before the parent starts to commit: until
// CommitDone the parent answers LatestVersion, so a query sees the new height
// exactly when it would without this package. A commit that never ends (a panic)
// leaves it so.
func (s *Store) CommitStarted() { s.latest.Store(0) }

// CommitDone must be called once the commit and what BaseApp derives from it are
// complete. It reads the height from the parent.
func (s *Store) CommitDone() { s.latest.Store(s.MultiStore.LatestVersion()) }

// CacheMultiStoreWithVersion returns a private branch of the state at version.
func (s *Store) CacheMultiStoreWithVersion(version int64) (storetypes.CacheMultiStore, error) {
	oldest := s.LatestVersion() - keepVersions
	if version < oldest || s.TracingEnabled() {
		return s.MultiStore.CacheMultiStoreWithVersion(version)
	}

	s.mu.Lock()
	snap, found := s.snapshots[version]
	if !found {
		for v := range s.snapshots {
			if v < oldest {
				delete(s.snapshots, v)
			}
		}
		snap = &snapshot{ready: make(chan struct{})}
		s.snapshots[version] = snap
	}
	s.mu.Unlock()

	if found {
		<-snap.ready
	} else {
		s.open(version, snap)
	}
	if snap.err != nil {
		return nil, snap.err
	}
	return snap.ms.CacheMultiStore(), nil
}

// open fills snap from the parent. A failure is reported to the queries already
// waiting for it and then forgotten, so the next query tries again. The deferred
// call also covers a panic in the parent, which would otherwise leave every
// later query at this height waiting.
func (s *Store) open(version int64, snap *snapshot) {
	snap.err = errOpenPanicked
	defer func() {
		if snap.err != nil {
			s.mu.Lock()
			if s.snapshots[version] == snap {
				delete(s.snapshots, version)
			}
			s.mu.Unlock()
		}
		close(snap.ready)
	}()
	snap.ms, snap.err = s.MultiStore.CacheMultiStoreWithVersion(version)
}
