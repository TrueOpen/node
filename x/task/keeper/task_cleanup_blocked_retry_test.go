package keeper

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/task/types"
)

// A task whose evidence still has a consumer is looked at again
// cleanupBlockedRetryBlocksV1 blocks later, not in every block: between two
// looks EndBlock neither reads nor writes its cleanup row.
func TestBlockedEvidenceCleanupIsRefiledAtTheRetryDistance(t *testing.T) {
	arm := newCleanupDiffArm(t, false, nil)
	k := arm.f.keeper
	task := cleanupDiffTaskID(7, 1)
	const start = uint64(50)
	has := func(ctx context.Context, height uint64) bool {
		found, err := k.EvidenceCleanupIndex.Has(ctx, types.NewDeadlineIndexKey(height, task))
		require.NoError(t, err)
		return found
	}

	first := arm.runBlock(t, start, func(ctx context.Context) { arm.addBlocked(t, ctx, task, start) })
	require.Empty(t, first.err)
	require.Equal(t, 1, first.rows)
	require.False(t, has(arm.f.ctx, start))
	require.True(t, has(arm.f.ctx, start+cleanupBlockedRetryBlocksV1), "a blocked row moves one retry distance ahead")
	require.Equal(t, 2, cleanupIndexWrites(t, first.writes)+0, "the fixture write of the row is outside the trace; the move is one delete and one set")

	// Until the retry height the row is not touched again.
	for height := start + 1; height < start+5; height++ {
		block := arm.runBlock(t, height, nil)
		require.Empty(t, block.err)
		require.Zero(t, cleanupIndexWrites(t, block.writes), "height %d", height)
		require.True(t, has(arm.f.ctx, start+cleanupBlockedRetryBlocksV1))
	}

	// Still blocked at the retry height: one more distance.
	retry := start + cleanupBlockedRetryBlocksV1
	block := arm.runBlock(t, retry, nil)
	require.Empty(t, block.err)
	require.False(t, has(arm.f.ctx, retry))
	require.True(t, has(arm.f.ctx, retry+cleanupBlockedRetryBlocksV1))

	// The batch ends and the task is compacted: the next look retires the row.
	next := retry + cleanupBlockedRetryBlocksV1
	block = arm.runBlock(t, next, func(ctx context.Context) {
		batch, err := k.WorkerBatch.Get(ctx, arm.blockedBatchKey(t))
		require.NoError(t, err)
		batch.Status = batchSettled
		require.NoError(t, k.WorkerBatch.Set(ctx, arm.blockedBatchKey(t), batch))
		arm.compact(t, ctx, task, next)
	})
	require.Empty(t, block.err)
	require.Equal(t, 0, block.rows)
}

// cleanupIndexWrites counts the traced store writes and deletes whose key is
// in EvidenceCleanupIndex.
func cleanupIndexWrites(t *testing.T, trace string) int {
	t.Helper()
	count := 0
	scanner := bufio.NewScanner(strings.NewReader(trace))
	scanner.Buffer(make([]byte, 1<<20), 16<<20)
	for scanner.Scan() {
		var line struct {
			Key []byte `json:"key"`
		}
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &line))
		if bytes.HasPrefix(line.Key, types.EvidenceCleanupIndexKey.Bytes()) {
			count++
		}
	}
	return count
}
