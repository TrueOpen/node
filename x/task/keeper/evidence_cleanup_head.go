package keeper

import (
	"bytes"
	"context"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/TrueOpen/node/x/task/types"
)

// evidenceCleanupHeadBound is a read-path accelerator for the head lookup of
// EvidenceCleanupIndex during one run of the EndBlock deadline schedule. It is
// never persisted, never leaves the call that created it, and changes neither
// the rows the schedule visits nor what it writes.
//
// Why it exists. A task whose cleanup is blocked (for example a member of a
// Worker batch that is not paid yet) is rescheduled to current_height+1 on
// every block. The fair-share schedule visits one row at a time and re-reads the
// queue head before and after each visit, so a block with N blocked rows opens
// about 2N iterators at the start of the index prefix. Each of those iterators
// has to step over every deleted (height, task) key of the recent blocks that
// the backing database has not compacted away yet, and that grows with N as
// well. On the testnet this was 93% of the task EndBlock CPU time.
//
// What it does. `lower` is a key that is known to sort at or before every key
// currently stored in the index, as seen from the schedule's own context. The
// head lookup then starts its iterator at `lower` instead of at the start of
// the prefix. The first key at or after a lower bound of a set is the first key
// of the set, so the lookup returns exactly what the unbounded one returns.
//
// Why `lower` stays a lower bound:
//
//   - observeHead sets it to the first key the schedule itself just read from
//     the index. Nothing sorts before the first key. It is called only with the
//     schedule's own context, never from a cache context that could still be
//     discarded: a row deleted in a discarded cache context would come back
//     below the bound.
//   - noteInsert lowers it to any key inserted while the schedule runs, from any
//     context derived from the schedule's, written or discarded. Every insert
//     into EvidenceCleanupIndex goes through addDeadlineIndex, which calls it.
//   - Deleting a key cannot invalidate a lower bound.
//
// The bound is dropped (the next lookup scans from the start of the prefix
// again, exactly as before) whenever anything about it is in doubt.
type evidenceCleanupHeadBound struct {
	name       string
	known      bool
	lower      types.DeadlineIndexKey
	lowerBytes []byte
}

type evidenceCleanupHeadBoundContextKey struct{}

// evidenceCleanupFullScanContextKey forces the unbounded head lookup. Only the
// differential tests set it, to run the previous read path side by side.
type evidenceCleanupFullScanContextKey struct{}

func deadlineIndexName(set collections.KeySet[types.DeadlineIndexKey]) string {
	return collections.Map[types.DeadlineIndexKey, collections.NoValue](set).GetName()
}

func encodeDeadlineIndexKey(set collections.KeySet[types.DeadlineIndexKey], key types.DeadlineIndexKey) ([]byte, error) {
	keyCodec := set.KeyCodec()
	buffer := make([]byte, keyCodec.Size(key))
	if _, err := keyCodec.Encode(buffer, key); err != nil {
		return nil, err
	}
	return buffer, nil
}

// withEvidenceCleanupHeadBound attaches a fresh bound to the schedule context.
// The value must survive sdk.UnwrapSDKContext, which handlers call before they
// open a cache context, so it is stored inside the sdk.Context itself. If the
// caller did not pass an sdk.Context there is no safe place to put it and the
// schedule keeps the unbounded lookup.
func (k Keeper) withEvidenceCleanupHeadBound(ctx context.Context) (context.Context, *evidenceCleanupHeadBound) {
	sdkCtx, ok := ctx.(sdk.Context)
	if !ok || ctx.Value(evidenceCleanupFullScanContextKey{}) != nil {
		return ctx, nil
	}
	bound := &evidenceCleanupHeadBound{name: deadlineIndexName(k.EvidenceCleanupIndex)}
	return sdkCtx.WithValue(evidenceCleanupHeadBoundContextKey{}, bound), bound
}

func (b *evidenceCleanupHeadBound) observeHead(set collections.KeySet[types.DeadlineIndexKey], key types.DeadlineIndexKey) {
	encoded, err := encodeDeadlineIndexKey(set, key)
	if err != nil {
		b.known = false
		return
	}
	b.known, b.lower, b.lowerBytes = true, key, encoded
}

// noteDeadlineIndexInsert must be called for every key added to a deadline
// index. It is a no-op outside the EndBlock schedule and for every index other
// than EvidenceCleanupIndex.
func noteDeadlineIndexInsert(ctx context.Context, set collections.KeySet[types.DeadlineIndexKey], key types.DeadlineIndexKey) {
	bound, ok := ctx.Value(evidenceCleanupHeadBoundContextKey{}).(*evidenceCleanupHeadBound)
	if !ok || bound == nil || !bound.known || deadlineIndexName(set) != bound.name {
		return
	}
	encoded, err := encodeDeadlineIndexKey(set, key)
	if err != nil {
		bound.known = false
		return
	}
	if bytes.Compare(encoded, bound.lowerBytes) < 0 {
		bound.lower, bound.lowerBytes = key, encoded
	}
}

// firstDueEvidenceCleanup is firstDueTaskDeadline for EvidenceCleanupIndex. With
// a nil bound it is that function. With a bound it must be called with the
// context of the schedule that owns the bound (see observeHead).
func (k Keeper) firstDueEvidenceCleanup(ctx context.Context, bound *evidenceCleanupHeadBound, currentHeight uint64) (deadlineQueueHead, bool, error) {
	if bound == nil {
		return firstDueTaskDeadline(ctx, k.EvidenceCleanupIndex, currentHeight)
	}
	var ranger collections.Ranger[types.DeadlineIndexKey]
	if bound.known {
		ranger = new(collections.Range[types.DeadlineIndexKey]).StartInclusive(bound.lower)
	}
	iter, err := k.EvidenceCleanupIndex.Iterate(ctx, ranger)
	if err != nil {
		return deadlineQueueHead{}, false, err
	}
	defer iter.Close()
	if !iter.Valid() {
		return deadlineQueueHead{}, false, nil
	}
	key, err := iter.Key()
	if err != nil {
		return deadlineQueueHead{}, false, err
	}
	bound.observeHead(k.EvidenceCleanupIndex, key)
	if key.K1() > currentHeight {
		return deadlineQueueHead{}, false, nil
	}
	return deadlineQueueHead{deadline: key.K1(), primaryID: key.K2()}, true, nil
}
