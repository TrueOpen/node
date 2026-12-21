package keeper

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
	storetypes "cosmossdk.io/store/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// ---- unit tests of the bounded head lookup ---------------------------------

func cleanupHeadKeys(t *testing.T, ctx context.Context, k Keeper) []types.DeadlineIndexKey {
	t.Helper()
	iter, err := k.EvidenceCleanupIndex.Iterate(ctx, nil)
	require.NoError(t, err)
	defer iter.Close()
	keys, err := iter.Keys()
	require.NoError(t, err)
	return keys
}

// requireSameHead compares the bounded lookup with the unbounded one at several
// heights, in the given context.
func requireSameHead(t *testing.T, ctx context.Context, k Keeper, bound *evidenceCleanupHeadBound, heights ...uint64) {
	t.Helper()
	for _, height := range heights {
		wantHead, wantFound, wantErr := firstDueTaskDeadline(ctx, k.EvidenceCleanupIndex, height)
		gotHead, gotFound, gotErr := k.firstDueEvidenceCleanup(ctx, bound, height)
		require.Equal(t, wantErr, gotErr)
		require.Equal(t, wantFound, gotFound, "height %d", height)
		require.True(t, sameDeadlineQueueHead(wantHead, gotHead), "height %d: want %d/%x got %d/%x",
			height, wantHead.deadline, wantHead.primaryID, gotHead.deadline, gotHead.primaryID)
	}
}

func TestEvidenceCleanupHeadBoundNeedsAnSDKContext(t *testing.T) {
	f := initInternalFixture(t)
	wrapped := context.WithValue(f.ctx, struct{ name string }{"outer"}, 1)
	ctx, bound := f.keeper.withEvidenceCleanupHeadBound(wrapped)
	require.Nil(t, bound, "a value stored outside the sdk.Context is lost on unwrap, so no bound is attached")
	require.Equal(t, wrapped, ctx)

	ctx, bound = f.keeper.withEvidenceCleanupHeadBound(sdk.UnwrapSDKContext(f.ctx))
	require.NotNil(t, bound)
	_, ok := ctx.(sdk.Context)
	require.True(t, ok)

	forced := sdk.UnwrapSDKContext(f.ctx).WithValue(evidenceCleanupFullScanContextKey{}, true)
	_, bound = f.keeper.withEvidenceCleanupHeadBound(forced)
	require.Nil(t, bound)
}

// The insert hook has to see the bound from every context shape a handler
// builds: a cache context opened after UnwrapSDKContext, and a context wrapped
// with another value on top.
func TestEvidenceCleanupHeadBoundSeesInsertsFromDerivedContexts(t *testing.T) {
	f := initInternalFixture(t)
	k := f.keeper
	task := func(b byte) types.TaskKey { return taskKeyFromByte(b) }
	require.NoError(t, addDeadlineIndex(f.ctx, k.EvidenceCleanupIndex, task(0x50), 100))

	ctx, bound := k.withEvidenceCleanupHeadBound(f.ctx)
	require.NotNil(t, bound)
	head, found, err := k.firstDueEvidenceCleanup(ctx, bound, 100)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint64(100), head.deadline)
	require.True(t, bound.known)
	require.Equal(t, uint64(100), bound.lower.K1())

	// A cache context that is discarded: the bound still drops.
	cacheCtx, _ := sdk.UnwrapSDKContext(ctx).CacheContext()
	require.NoError(t, addDeadlineIndex(sdk.WrapSDKContext(cacheCtx), k.EvidenceCleanupIndex, task(0x10), 90))
	require.Equal(t, uint64(90), bound.lower.K1())
	requireSameHead(t, ctx, k, bound, 80, 90, 100, 200)

	// A stdlib wrapper around the schedule context, then unwrap + cache, written.
	wrapped := context.WithValue(ctx, struct{ name string }{"recorder"}, 1)
	cacheCtx, write := sdk.UnwrapSDKContext(wrapped).CacheContext()
	require.NoError(t, addDeadlineIndex(sdk.WrapSDKContext(cacheCtx), k.EvidenceCleanupIndex, task(0x05), 70))
	write()
	require.Equal(t, uint64(70), bound.lower.K1())
	requireSameHead(t, ctx, k, bound, 60, 70, 100)

	// Same height, smaller task id.
	require.NoError(t, addDeadlineIndex(ctx, k.EvidenceCleanupIndex, task(0x01), 70))
	require.Equal(t, task(0x01), types.TaskKey(bound.lower.K2()))
	requireSameHead(t, ctx, k, bound, 70)

	// Inserts into other deadline indexes do not move it.
	require.NoError(t, addDeadlineIndex(ctx, k.InferDeadlineIndex, task(0x01), 1))
	require.Equal(t, uint64(70), bound.lower.K1())
}

// Random inserts and removals through every context shape, with the bounded
// lookup compared against the unbounded one after every step.
func TestEvidenceCleanupHeadBoundMatchesFullScanUnderRandomWrites(t *testing.T) {
	for seed := int64(1); seed <= 20; seed++ {
		rng := rand.New(rand.NewSource(seed))
		f := initInternalFixture(t)
		k := f.keeper
		ctx, bound := k.withEvidenceCleanupHeadBound(f.ctx)
		require.NotNil(t, bound)
		randomKey := func() (types.TaskKey, uint64) {
			return taskKeyFromByte(byte(1 + rng.Intn(12))), uint64(1 + rng.Intn(12))
		}
		for step := 0; step < 400; step++ {
			task, height := randomKey()
			target := ctx
			var write func()
			discard := false
			switch rng.Intn(4) {
			case 1: // cache context, written
				cacheCtx, w := sdk.UnwrapSDKContext(ctx).CacheContext()
				target, write = sdk.WrapSDKContext(cacheCtx), w
			case 2: // cache context, discarded
				cacheCtx, _ := sdk.UnwrapSDKContext(ctx).CacheContext()
				target, discard = sdk.WrapSDKContext(cacheCtx), true
			case 3: // wrapped, then nested cache contexts, written
				outer, w1 := sdk.UnwrapSDKContext(context.WithValue(ctx, struct{ n int }{step}, 1)).CacheContext()
				inner, w2 := outer.CacheContext()
				target, write = sdk.WrapSDKContext(inner), func() { w2(); w1() }
			}
			if rng.Intn(3) == 0 {
				require.NoError(t, removeDeadlineIndex(target, k.EvidenceCleanupIndex, task, height))
			} else {
				require.NoError(t, addDeadlineIndex(target, k.EvidenceCleanupIndex, task, height))
			}
			if write != nil {
				write()
			}
			_ = discard
			// The schedule only ever looks the head up with its own context.
			requireSameHead(t, ctx, k, bound, uint64(rng.Intn(14)))
			if rng.Intn(5) == 0 {
				if keys := cleanupHeadKeys(t, ctx, k); len(keys) > 0 {
					// Drain the head the way the schedule does.
					require.NoError(t, k.EvidenceCleanupIndex.Remove(ctx, keys[0]))
					requireSameHead(t, ctx, k, bound, 0, 6, 13)
				}
			}
		}
	}
}

// Every insert into EvidenceCleanupIndex must pass through addDeadlineIndex (or
// the dispatch reschedule helper), because that is where the bound learns about
// it. A direct Set on the index, or a new helper that takes a deadline index
// and calls Set without the hook, would silently break the bounded lookup.
func TestEvidenceCleanupIndexInsertsGoThroughTheHook(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	direct := regexp.MustCompile(`EvidenceCleanupIndex\.Set\(`)
	genericSet := regexp.MustCompile(`\b(set|q\.set)\.Set\(`)
	exemptFiles := map[string]string{
		"genesis.go":       "genesis import runs before any block, never under the EndBlock schedule",
		"v1_quarantine.go": "the set comes from v1TaskQueue, a closed switch over the three V1 queues",
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		body, err := os.ReadFile(name)
		require.NoError(t, err)
		require.False(t, direct.Match(body), "%s writes EvidenceCleanupIndex directly; use addDeadlineIndex", name)
		if !bytes.Contains(body, []byte("collections.KeySet[types.DeadlineIndexKey]")) {
			continue
		}
		scanner := bufio.NewScanner(bytes.NewReader(body))
		scanner.Buffer(make([]byte, 1<<20), 1<<20)
		previous := ""
		for line := 1; scanner.Scan(); line++ {
			text := scanner.Text()
			if genericSet.MatchString(text) && !strings.Contains(text, "VerifyRoundIndexKey") {
				_, exempt := exemptFiles[name]
				hooked := strings.Contains(previous, "noteDeadlineIndexInsert(") || exempt
				require.True(t, hooked, "%s:%d sets a deadline index row without noteDeadlineIndexInsert on the line before; "+
					"add the hook, or list the file as exempt with the reason the set can never be EvidenceCleanupIndex", name, line)
			}
			if strings.TrimSpace(text) != "" {
				previous = text
			}
		}
	}
}

// ---- differential test: previous read path vs bounded read path -------------

// cleanupDiffArm is one of the two chains of the differential test. Both are
// built by the same deterministic script; one runs EndBlock with the unbounded
// head lookup (the previous code path), the other with the bound.
type cleanupDiffArm struct {
	f        *anchorOnlyFixture
	cms      storetypes.CommitMultiStore
	trace    *bytes.Buffer
	fullScan bool
	worker   string
	blocked  []types.TaskKey
}

type cleanupDiffBlock struct {
	err     string
	appHash []byte
	events  string
	gas     uint64
	writes  string
	rows    int
	// rowsBefore counts the cleanup rows EndBlock started from.
	rowsBefore int
}

func cleanupDiffTaskID(seed int64, n int) types.TaskKey {
	var raw [16]byte
	binary.BigEndian.PutUint64(raw[:8], uint64(seed))
	binary.BigEndian.PutUint64(raw[8:], uint64(n))
	sum := sha256.Sum256(raw[:])
	// Sort after the fixture's own task so that a row the schedule inserts for
	// it lands *before* rows the bound has already seen.
	sum[0] |= 0xF0
	return types.TaskKey(sum[:])
}

func newCleanupDiffArm(t *testing.T, fullScan bool, tune func(*types.TaskParamsV1)) *cleanupDiffArm {
	t.Helper()
	f := newAnchorOnlyFixture(t, 1_000_000_000, true)
	f.params.Verification.AnchorAuditMinRateBps = 0
	f.params.Verification.AnchorAuditRiskMarginBps = 0
	if tune != nil {
		tune(&f.params)
	}
	require.NoError(t, f.keeper.Params.Set(f.ctx, f.params))
	cms, ok := sdk.UnwrapSDKContext(f.ctx).MultiStore().(storetypes.CommitMultiStore)
	require.True(t, ok)
	return &cleanupDiffArm{f: f, cms: cms, fullScan: fullScan, worker: f.worker}
}

func (a *cleanupDiffArm) blockedBatchKey(t *testing.T) collections.Pair[types.AddrKey, uint64] {
	t.Helper()
	raw, err := a.f.keeper.sessionAddressToStore("worker_operator_address", a.worker)
	require.NoError(t, err)
	return collections.Join(types.AddrKey(raw), uint64(7))
}

// addBlocked schedules cleanup for a task that is a member of an open Worker
// batch: runTaskCleanup reschedules it to current_height+1 on every visit.
func (a *cleanupDiffArm) addBlocked(t *testing.T, ctx context.Context, task types.TaskKey, height uint64) {
	t.Helper()
	k := a.f.keeper
	require.NoError(t, k.WorkerBatch.Set(ctx, a.blockedBatchKey(t), types.WorkerBatchState{
		OperatorAddress: a.worker, Period: 7, Status: batchOpen,
		WorkerDue: shared.NewAmount(0),
	}))
	require.NoError(t, k.WorkerBatchTask.Set(ctx, task, types.WorkerBatchTaskState{
		OperatorAddress: a.worker, Period: 7, TaskId: task, WorkerNet: shared.NewAmount(0),
	}))
	require.NoError(t, addDeadlineIndex(ctx, k.EvidenceCleanupIndex, task, height))
	a.blocked = append(a.blocked, task)
}

// compact gives a task a terminal summary: its cleanup row is retired on the
// next visit.
func (a *cleanupDiffArm) compact(t *testing.T, ctx context.Context, task types.TaskKey, height uint64) {
	t.Helper()
	require.NoError(t, a.f.keeper.WriteTaskTerminalSummary(ctx, task,
		types.TaskTerminalSummaryState{TaskId: task, SettlementHeight: height, SummaryHash: bytes32(0x5a)}))
}

func (a *cleanupDiffArm) cleanupRows(t *testing.T, ctx context.Context) int {
	t.Helper()
	rows := 0
	iter, err := a.f.keeper.EvidenceCleanupIndex.Iterate(ctx, nil)
	require.NoError(t, err)
	for ; iter.Valid(); iter.Next() {
		rows++
	}
	require.NoError(t, iter.Close())
	return rows
}

func (a *cleanupDiffArm) runBlock(t *testing.T, height uint64, mutate func(ctx context.Context)) cleanupDiffBlock {
	t.Helper()
	a.trace = &bytes.Buffer{}
	a.cms.SetTracer(a.trace)
	blockStore := a.cms.CacheMultiStore()
	sdkCtx := sdk.UnwrapSDKContext(a.f.ctx).
		WithMultiStore(blockStore).
		WithBlockHeight(int64(height)).
		WithBlockTime(time.Unix(1_700_000_000+int64(height), 0).UTC()).
		WithEventManager(sdk.NewEventManager()).
		WithGasMeter(storetypes.NewGasMeter(1 << 62))
	if a.fullScan {
		sdkCtx = sdkCtx.WithValue(evidenceCleanupFullScanContextKey{}, true)
	}
	if mutate != nil {
		mutate(sdkCtx)
	}
	out := cleanupDiffBlock{rowsBefore: a.cleanupRows(t, sdkCtx)}
	gasBefore := sdkCtx.GasMeter().GasConsumed()
	if err := a.f.keeper.EndBlocker(sdkCtx); err != nil {
		out.err = err.Error()
	}
	out.gas = sdkCtx.GasMeter().GasConsumed() - gasBefore
	out.events = fmt.Sprintf("%v", sdkCtx.EventManager().ABCIEvents())
	out.rows = a.cleanupRows(t, sdkCtx)

	// Everything the block wrote reaches the committed store here; the tracer
	// records it. Reads are traced too and may legitimately differ.
	a.trace.Reset()
	blockStore.Write()
	var writes strings.Builder
	scanner := bufio.NewScanner(bytes.NewReader(a.trace.Bytes()))
	scanner.Buffer(make([]byte, 1<<20), 16<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, `"operation":"write"`) || strings.Contains(line, `"operation":"delete"`) {
			writes.WriteString(line)
			writes.WriteByte('\n')
		}
	}
	out.writes = writes.String()
	a.cms.SetTracer(nil)
	out.appHash = a.cms.Commit().Hash
	return out
}

type cleanupDiffScenario struct {
	name string
	tune func(*types.TaskParamsV1)
	// prepare stages the fixture's own task and returns the first block height.
	prepare func(t *testing.T, a *cleanupDiffArm) uint64
	blocks  int
}

func cleanupDiffScenarios() []cleanupDiffScenario {
	// The fixture's task settles, and its real cleanup (every phase of
	// runTaskCleanupStep) comes due in the middle of the run.
	settled := func(t *testing.T, a *cleanupDiffArm) uint64 {
		a.f.submitReceipt(t)
		a.f.sampleRound(t)
		_, err := a.f.settleNow(t, a.f.window.SelectionRandomnessHeight+2)
		require.NoError(t, err)
		core := mustCore(t, a.f)
		return core.GetTaskFinalityHeight() + core.EvidenceRetentionBlocksSnapshot - 8
	}
	// The fixture's task times out *inside* EndBlock (infer deadline queue) with
	// a zero retention snapshot, so the schedule itself inserts a cleanup row at
	// the current height, below rows the bound has already seen.
	timesOut := func(t *testing.T, a *cleanupDiffArm) uint64 {
		core := mustCore(t, a.f)
		core.EvidenceRetentionBlocksSnapshot = 0
		require.NoError(t, a.f.keeper.TaskCore.Set(a.f.ctx, a.f.taskKey, core))
		assignment, err := a.f.keeper.ReadTaskAssignment(a.f.ctx, a.f.taskKey)
		require.NoError(t, err)
		require.NoError(t, addDeadlineIndex(a.f.ctx, a.f.keeper.InferDeadlineIndex, a.f.taskKey, assignment.InferDeadlineHeight))
		return assignment.InferDeadlineHeight - 6
	}
	return []cleanupDiffScenario{
		{name: "settled/default-limits", prepare: settled, blocks: 40},
		{name: "settled/cleanup-cap-3", prepare: settled, blocks: 40, tune: func(p *types.TaskParamsV1) {
			p.Cleanup.MaxTaskCleanupItemsPerBlock = 3
		}},
		{name: "settled/queue-cap-2", prepare: settled, blocks: 40, tune: func(p *types.TaskParamsV1) {
			p.Deadlines.MaxDeadlineSweepPerBlock = 2
		}},
		{name: "times-out-in-endblock/default-limits", prepare: timesOut, blocks: 30},
		{name: "times-out-in-endblock/queue-cap-5", prepare: timesOut, blocks: 30, tune: func(p *types.TaskParamsV1) {
			p.Deadlines.MaxDeadlineSweepPerBlock = 5
		}},
	}
}

// TestEvidenceCleanupHeadBoundIsStateMachineEquivalent runs the same randomly
// generated chain twice, once with the previous unbounded head lookup and once
// with the bounded one, and requires after every block: the same EndBlock
// error, the same store writes, the same events, the same gas, and the same
// commit hash.
func TestEvidenceCleanupHeadBoundIsStateMachineEquivalent(t *testing.T) {
	seeds := []int64{1, 2, 3, 4, 5, 6}
	for _, scenario := range cleanupDiffScenarios() {
		for _, seed := range seeds {
			scenario, seed := scenario, seed
			t.Run(fmt.Sprintf("%s/seed-%d", scenario.name, seed), func(t *testing.T) {
				oldArm := newCleanupDiffArm(t, true, scenario.tune)
				newArm := newCleanupDiffArm(t, false, scenario.tune)
				start := scenario.prepare(t, oldArm)
				require.Equal(t, start, scenario.prepare(t, newArm))
				require.Equal(t, oldArm.cms.Commit().Hash, newArm.cms.Commit().Hash, "the two arms must start from the same state")

				sawRetire, nextID, blocksWithWrites := false, 0, 0
				for i := 0; i < scenario.blocks; i++ {
					height := start + uint64(i)
					// One op list per block, replayed on both arms.
					rng := rand.New(rand.NewSource(seed*1_000_003 + int64(i)))
					type op struct {
						kind   int
						task   types.TaskKey
						height uint64
					}
					var ops []op
					add := 0
					if i == 0 {
						add = 25
					} else if rng.Intn(10) < 6 {
						add = 1 + rng.Intn(3)
					}
					for j := 0; j < add; j++ {
						// Past, present and future cleanup heights.
						h := height + uint64(rng.Intn(9)) - 5
						ops = append(ops, op{kind: 0, task: cleanupDiffTaskID(seed, nextID), height: h})
						nextID++
					}
					if nextID > 0 && rng.Intn(10) < 4 {
						ops = append(ops, op{kind: 1, task: cleanupDiffTaskID(seed, rng.Intn(nextID)), height: height})
					}
					if rng.Intn(10) < 2 {
						// A compacted task whose cleanup row is still scheduled.
						task := cleanupDiffTaskID(seed, 1_000_000+nextID)
						nextID++
						ops = append(ops, op{kind: 2, task: task, height: height + uint64(rng.Intn(4)) - 2})
					}
					apply := func(a *cleanupDiffArm) func(ctx context.Context) {
						return func(ctx context.Context) {
							for _, o := range ops {
								switch o.kind {
								case 0:
									a.addBlocked(t, ctx, o.task, o.height)
								case 1:
									a.compact(t, ctx, o.task, o.height)
								case 2:
									a.compact(t, ctx, o.task, o.height)
									require.NoError(t, addDeadlineIndex(ctx, a.f.keeper.EvidenceCleanupIndex, o.task, o.height))
								}
							}
						}
					}
					want := oldArm.runBlock(t, height, apply(oldArm))
					got := newArm.runBlock(t, height, apply(newArm))
					require.Equal(t, want.err, got.err, "block %d: EndBlock error", height)
					require.Equal(t, want.writes, got.writes, "block %d: store writes", height)
					require.Equal(t, want.events, got.events, "block %d: events", height)
					require.Equal(t, want.gas, got.gas, "block %d: gas", height)
					require.Equal(t, want.rows, got.rows, "block %d: cleanup rows", height)
					require.Equal(t, want.appHash, got.appHash, "block %d: commit hash", height)
					require.Empty(t, want.err, "block %d: the scenario must not halt EndBlock", height)
					if want.writes != "" {
						blocksWithWrites++
					}
					if want.rows < want.rowsBefore {
						sawRetire = true
					}
				}
				require.True(t, sawRetire, "the scenario must retire cleanup rows, not only reschedule them")
				require.Greater(t, blocksWithWrites, scenario.blocks/4, "the tracer must see the blocks' writes")
				// The fixture's own task went through the whole cleanup executor.
				for _, arm := range []*cleanupDiffArm{oldArm, newArm} {
					_, err := arm.f.keeper.TaskCore.Get(arm.f.ctx, arm.f.taskKey)
					require.True(t, errIsNotFound(err), "the fixture task must be compacted by the end of the run")
					_, err = arm.f.keeper.ReadTaskTerminalSummary(arm.f.ctx, arm.f.taskKey)
					require.NoError(t, err)
				}
			})
		}
	}
}
