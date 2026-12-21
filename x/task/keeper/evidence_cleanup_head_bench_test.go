package keeper

import (
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"cosmossdk.io/collections"
	"cosmossdk.io/log"
	"cosmossdk.io/store"
	"cosmossdk.io/store/metrics"
	storetypes "cosmossdk.io/store/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// cleanupBenchChain is a task keeper over an IAVL store backed by goleveldb on
// disk, the same stack a node runs, driven one committed block at a time.
type cleanupBenchChain struct {
	keeper Keeper
	cms    storetypes.CommitMultiStore
	base   sdk.Context
	height uint64
}

func newCleanupBenchChain(tb testing.TB, disableFastNode bool) *cleanupBenchChain {
	tb.Helper()
	db, err := dbm.NewGoLevelDB("application", tb.TempDir(), nil)
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = db.Close() })
	storeKey := storetypes.NewKVStoreKey(types.StoreKey)
	transientKey := storetypes.NewTransientStoreKey("transient_cleanup_bench")
	cms := store.NewCommitMultiStore(db, log.NewNopLogger(), metrics.NewNoOpMetrics())
	cms.SetIAVLDisableFastNode(disableFastNode)
	cms.MountStoreWithDB(storeKey, storetypes.StoreTypeIAVL, db)
	cms.MountStoreWithDB(transientKey, storetypes.StoreTypeTransient, db)
	require.NoError(tb, cms.LoadLatestVersion())
	base := sdk.NewContext(cms, cmtproto.Header{}, false, log.NewNopLogger())

	encCfg := moduletestutil.MakeTestEncodingConfig()
	addressCodec := addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix())
	k := NewKeeper(runtime.NewKVStoreService(storeKey), runtime.NewTransientStoreService(transientKey), encCfg.Codec,
		addressCodec, authtypes.NewModuleAddress(types.GovModuleName), taskInternalAuthKeeper{}, taskInternalBankKeeper{}, internalStubHubKeeper{})
	require.NoError(tb, k.Params.Set(base, types.DefaultGenesis().Params))
	cms.Commit()
	return &cleanupBenchChain{keeper: k, cms: cms, base: base, height: 1}
}

// seedBlocked files `count` tasks that are members of one open Worker batch and
// whose cleanup is due: the state the testnet is in for every task between the
// end of its evidence retention and the payment of its batch.
func (c *cleanupBenchChain) seedBlocked(tb testing.TB, count int) {
	tb.Helper()
	worker := sdk.AccAddress(make([]byte, 20)).String()
	raw, err := c.keeper.sessionAddressToStore("worker_operator_address", worker)
	require.NoError(tb, err)
	require.NoError(tb, c.keeper.WorkerBatch.Set(c.base, collections.Join(types.AddrKey(raw), uint64(7)),
		types.WorkerBatchState{OperatorAddress: worker, Period: 7, Status: batchOpen, WorkerDue: shared.NewAmount(0)}))
	for i := 0; i < count; i++ {
		task := cleanupDiffTaskID(42, i)
		require.NoError(tb, c.keeper.WorkerBatchTask.Set(c.base, task,
			types.WorkerBatchTaskState{OperatorAddress: worker, Period: 7, TaskId: task, WorkerNet: shared.NewAmount(0)}))
		require.NoError(tb, addDeadlineIndex(c.base, c.keeper.EvidenceCleanupIndex, task, c.height))
	}
	c.cms.Commit()
}

// block runs one EndBlock the way FinalizeBlock does (on a cache of the
// committed store), writes it and commits. It returns the EndBlock and the
// write+commit wall time.
func (c *cleanupBenchChain) block(tb testing.TB, fullScan bool) (time.Duration, time.Duration) {
	tb.Helper()
	blockStore := c.cms.CacheMultiStore()
	ctx := c.base.WithMultiStore(blockStore).WithBlockHeight(int64(c.height)).WithEventManager(sdk.NewEventManager())
	if fullScan {
		ctx = ctx.WithValue(evidenceCleanupFullScanContextKey{}, true)
	}
	start := time.Now()
	if err := c.keeper.EndBlocker(ctx); err != nil {
		tb.Fatal(err)
	}
	endBlock := time.Since(start)
	start = time.Now()
	blockStore.Write()
	c.cms.Commit()
	c.height++
	return endBlock, time.Since(start)
}

func cleanupBenchEnvInt(name string, fallback int) int {
	if value, err := strconv.Atoi(os.Getenv(name)); err == nil && value > 0 {
		return value
	}
	return fallback
}

// BenchmarkEndBlockBlockedEvidenceCleanup measures task EndBlock with N tasks
// whose cleanup is blocked, after a warm-up long enough for the database to
// hold the deleted index keys of many blocks. Run it with a fixed count, e.g.
//
//	go test ./x/task/keeper -run '^$' -bench EndBlockBlockedEvidenceCleanup -benchtime 200x
//
// CLEANUP_BENCH_WARMUP overrides the warm-up length in blocks.
func BenchmarkEndBlockBlockedEvidenceCleanup(b *testing.B) {
	warmup := cleanupBenchEnvInt("CLEANUP_BENCH_WARMUP", 400)
	for _, blocked := range []int{119, 1024} {
		for _, mode := range []struct {
			name            string
			fullScan        bool
			disableFastNode bool
		}{
			{name: "full-scan", fullScan: true},
			{name: "bounded"},
			{name: "full-scan-iavl-fastnode-off", fullScan: true, disableFastNode: true},
		} {
			b.Run(fmt.Sprintf("blocked=%d/%s", blocked, mode.name), func(b *testing.B) {
				chain := newCleanupBenchChain(b, mode.disableFastNode)
				chain.seedBlocked(b, blocked)
				// The read path does not change what a block writes, so the warm-up
				// can use the fast one in every mode and still leave the same data.
				for i := 0; i < warmup; i++ {
					chain.block(b, false)
				}
				var endBlock, commit, slowest time.Duration
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					e, c := chain.block(b, mode.fullScan)
					endBlock += e
					slowest = max(slowest, e)
					commit += c
				}
				b.StopTimer()
				b.ReportMetric(float64(endBlock.Microseconds())/1000/float64(b.N), "endblock-ms/block")
				b.ReportMetric(float64(commit.Microseconds())/1000/float64(b.N), "commit-ms/block")
				b.ReportMetric(float64(slowest.Microseconds())/1000, "endblock-ms/slowest-block")
				b.ReportMetric(0, "ns/op")
			})
		}
	}
}
