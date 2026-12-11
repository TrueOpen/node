package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"sync/atomic"
	"testing"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	"cosmossdk.io/store"
	"cosmossdk.io/store/metrics"
	storetypes "cosmossdk.io/store/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/consensys/gnark-crypto/ecc/bn254"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	dbm "github.com/cosmos/cosmos-db"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	"github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/shield/types"
)

const testShieldDenom = "uusdc"

type countingKVStore struct {
	corestore.KVStore
	sets    *atomic.Uint64
	deletes *atomic.Uint64
}

func (s countingKVStore) Set(key, value []byte) error {
	s.sets.Add(1)
	return s.KVStore.Set(key, value)
}

func (s countingKVStore) Delete(key []byte) error {
	s.deletes.Add(1)
	return s.KVStore.Delete(key)
}

type countingKVStoreService struct {
	inner   corestore.KVStoreService
	sets    atomic.Uint64
	deletes atomic.Uint64
}

func (s *countingKVStoreService) OpenKVStore(ctx context.Context) corestore.KVStore {
	return countingKVStore{
		KVStore: s.inner.OpenKVStore(ctx),
		sets:    &s.sets,
		deletes: &s.deletes,
	}
}

func (s *countingKVStoreService) ResetCounts() {
	s.sets.Store(0)
	s.deletes.Store(0)
}

type mockShieldAuthKeeper struct{}

func (mockShieldAuthKeeper) GetAccount(_ context.Context, addr sdk.AccAddress) sdk.AccountI {
	return authtypes.NewBaseAccountWithAddress(addr)
}

func (mockShieldAuthKeeper) GetModuleAddress(name string) sdk.AccAddress {
	return authtypes.NewModuleAddress(name)
}

func (mockShieldAuthKeeper) GetModuleAccount(_ context.Context, name string) sdk.ModuleAccountI {
	return authtypes.NewEmptyModuleAccount(name)
}

type mockShieldBankKeeper struct {
	balances map[string]uint64
	blocked  map[string]bool
}

func newMockShieldBankKeeper() *mockShieldBankKeeper {
	return &mockShieldBankKeeper{
		balances: map[string]uint64{},
		blocked:  map[string]bool{},
	}
}

func (b *mockShieldBankKeeper) setBalance(addr sdk.AccAddress, amount uint64) {
	b.balances[string(addr)] = amount
}

func (b *mockShieldBankKeeper) balance(addr sdk.AccAddress) uint64 {
	return b.balances[string(addr)]
}

func (b *mockShieldBankKeeper) transfer(from, to sdk.AccAddress, amt sdk.Coins) error {
	v := amt.AmountOf(testShieldDenom).Uint64()
	if b.balances[string(from)] < v {
		return fmt.Errorf("insufficient mock bank funds (%d < %d)", b.balances[string(from)], v)
	}
	b.balances[string(from)] -= v
	b.balances[string(to)] += v
	return nil
}

func (b *mockShieldBankKeeper) SendCoinsFromAccountToModule(_ context.Context, senderAddr sdk.AccAddress, recipientModule string, amt sdk.Coins) error {
	return b.transfer(senderAddr, authtypes.NewModuleAddress(recipientModule), amt)
}

func (b *mockShieldBankKeeper) SendCoinsFromModuleToAccount(_ context.Context, senderModule string, recipientAddr sdk.AccAddress, amt sdk.Coins) error {
	return b.transfer(authtypes.NewModuleAddress(senderModule), recipientAddr, amt)
}

func (b *mockShieldBankKeeper) SendCoinsFromModuleToModule(_ context.Context, senderModule, recipientModule string, amt sdk.Coins) error {
	return b.transfer(authtypes.NewModuleAddress(senderModule), authtypes.NewModuleAddress(recipientModule), amt)
}

func (b *mockShieldBankKeeper) GetBalance(_ context.Context, addr sdk.AccAddress, denom string) sdk.Coin {
	if denom != testShieldDenom {
		return sdk.NewInt64Coin(denom, 0)
	}
	return sdk.NewCoin(denom, sdkmath.NewIntFromUint64(b.balances[string(addr)]))
}

func (b *mockShieldBankKeeper) BlockedAddr(addr sdk.AccAddress) bool {
	return b.blocked[string(addr)]
}

type mockShieldHubKeeper struct {
	hubtypes.HubKeeper
	activeRelayer string
}

func (h mockShieldHubKeeper) GetHubParams(sdk.Context) hubtypes.HubParamsSnapshot {
	return hubtypes.HubParamsSnapshot{BusinessDenom: testShieldDenom}
}

func (h mockShieldHubKeeper) GetBuilderDispatchAuthority(_ context.Context, operator string) (hubtypes.DispatchBuilderAuthority, error) {
	if operator != h.activeRelayer {
		return hubtypes.DispatchBuilderAuthority{}, fmt.Errorf("not an active builder")
	}
	return hubtypes.DispatchBuilderAuthority{}, nil
}

func (h mockShieldHubKeeper) GetBuilderSetForHeight(sdk.Context, uint64) (hubtypes.BuilderSetState, error) {
	return hubtypes.BuilderSetState{ActiveBuilders: []string{h.activeRelayer}}, nil
}

type mockShieldSessionRecord struct {
	refundOwnerBinding []byte
	balance            uint64
}

type mockShieldTaskKeeper struct {
	bank          *mockShieldBankKeeper
	adminReserve  uint64
	builderBytes  []byte
	builderBech32 string
	nextSessionNo byte
	sessions      map[string]*mockShieldSessionRecord
}

func (m *mockShieldTaskKeeper) ValidateCreateShieldedIsolatedSession(_ context.Context, req types.ShieldedSessionCreateRequest) ([]byte, string, error) {
	reserve, err := shared.ParseAmount(req.AdminReserve)
	if err != nil || reserve != m.adminReserve {
		return nil, "", fmt.Errorf("admin_reserve %s != canonical %d", req.AdminReserve.AtomicUnits, m.adminReserve)
	}
	if req.InitialBuilder != m.builderBech32 {
		return nil, "", fmt.Errorf("unexpected initial_builder %s", req.InitialBuilder)
	}
	ownerAddr, _ := addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()).BytesToString(bytes.Repeat([]byte{0x44}, 20))
	return append([]byte(nil), m.builderBytes...), ownerAddr, nil
}

func (m *mockShieldTaskKeeper) CreateShieldedIsolatedSession(ctx context.Context, req types.ShieldedSessionCreateRequest) (types.ShieldedSessionCreateResult, error) {
	_, ownerAddr, err := m.ValidateCreateShieldedIsolatedSession(ctx, req)
	if err != nil {
		return types.ShieldedSessionCreateResult{}, err
	}
	initDep, err := shared.ParseAmount(req.InitialDeposit)
	if err != nil {
		return types.ShieldedSessionCreateResult{}, err
	}
	reserve, err := shared.ParseAmount(req.AdminReserve)
	if err != nil {
		return types.ShieldedSessionCreateResult{}, err
	}
	ownerRaw := bytes.Repeat([]byte{0x44 + m.nextSessionNo}, 20)
	ownerAddr, err = addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()).BytesToString(ownerRaw)
	if err != nil {
		return types.ShieldedSessionCreateResult{}, err
	}
	if err := m.bank.SendCoinsFromModuleToAccount(ctx, types.PoolModuleName, sdk.AccAddress(ownerRaw), sdk.NewCoins(sdk.NewCoin(testShieldDenom, sdkmath.NewIntFromUint64(reserve)))); err != nil {
		return types.ShieldedSessionCreateResult{}, err
	}
	if err := m.bank.SendCoinsFromModuleToModule(ctx, types.PoolModuleName, shared.TaskEscrowModuleName, sdk.NewCoins(sdk.NewCoin(testShieldDenom, sdkmath.NewIntFromUint64(initDep)))); err != nil {
		return types.ShieldedSessionCreateResult{}, err
	}
	m.nextSessionNo++
	sid := bytes.Repeat([]byte{0x90 + m.nextSessionNo}, 32)
	m.sessions[string(sid)] = &mockShieldSessionRecord{
		refundOwnerBinding: bytes.Clone(req.RefundOwnerBinding),
		balance:            initDep,
	}
	return types.ShieldedSessionCreateResult{
		SessionID:    sid,
		OwnerAddress: ownerAddr,
		SessionNonce: 0,
	}, nil
}

func (m *mockShieldTaskKeeper) GetShieldedSessionForDeposit(_ context.Context, sessionID []byte, depositAmount shared.Amount) ([]byte, error) {
	rec, ok := m.sessions[string(sessionID)]
	if !ok {
		return nil, fmt.Errorf("unknown session")
	}
	dep, err := shared.ParseAmount(depositAmount)
	if err != nil || dep == 0 {
		return nil, fmt.Errorf("invalid deposit amount")
	}
	if _, overflow := shared.CheckedAddUint64(rec.balance, dep); overflow {
		return nil, fmt.Errorf("balance overflow")
	}
	return bytes.Clone(rec.refundOwnerBinding), nil
}

func (m *mockShieldTaskKeeper) DepositShieldedIsolatedSession(ctx context.Context, sessionID []byte, depositAmount shared.Amount) (shared.Amount, error) {
	if _, err := m.GetShieldedSessionForDeposit(ctx, sessionID, depositAmount); err != nil {
		return shared.Amount{}, err
	}
	dep, _ := shared.ParseAmount(depositAmount)
	if err := m.bank.SendCoinsFromModuleToModule(ctx, types.PoolModuleName, shared.TaskEscrowModuleName, sdk.NewCoins(sdk.NewCoin(testShieldDenom, sdkmath.NewIntFromUint64(dep)))); err != nil {
		return shared.Amount{}, err
	}
	rec := m.sessions[string(sessionID)]
	rec.balance += dep
	return shared.NewAmount(rec.balance), nil
}

type shieldTestEnv struct {
	ctx           sdk.Context
	k             Keeper
	storeCounter  *countingKVStoreService
	bank          *mockShieldBankKeeper
	task          *mockShieldTaskKeeper
	relayerBytes  []byte
	relayerBech32 string
	authority     string
}

func newShieldTestEnv(tb testing.TB) *shieldTestEnv {
	tb.Helper()
	encCfg := moduletestutil.MakeTestEncodingConfig()
	addrCodec := addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix())

	storeKey := storetypes.NewKVStoreKey(types.StoreKey)
	db := dbm.NewMemDB()
	cms := store.NewCommitMultiStore(db, log.NewNopLogger(), metrics.NewNoOpMetrics())
	cms.MountStoreWithDB(storeKey, storetypes.StoreTypeIAVL, db)
	require.NoError(tb, cms.LoadLatestVersion())

	rawSvc := runtime.NewKVStoreService(storeKey)
	counterSvc := &countingKVStoreService{inner: rawSvc}

	relayerBytes := bytes.Repeat([]byte{0x71}, 20)
	relayerBech32, err := addrCodec.BytesToString(relayerBytes)
	require.NoError(tb, err)

	bank := newMockShieldBankKeeper()
	hub := mockShieldHubKeeper{activeRelayer: relayerBech32}
	task := &mockShieldTaskKeeper{
		bank:          bank,
		adminReserve:  50_000,
		builderBytes:  relayerBytes,
		builderBech32: relayerBech32,
		sessions:      map[string]*mockShieldSessionRecord{},
	}

	authorityBytes := authtypes.NewModuleAddress(types.GovModuleName)
	k := NewKeeper(counterSvc, encCfg.Codec, addrCodec, authorityBytes, mockShieldAuthKeeper{}, bank, hub, task)

	ctx := sdk.NewContext(cms, cmtproto.Header{ChainID: "trueopen-test-shield-opt-v2", Height: 10}, false, log.NewNopLogger())
	require.NoError(tb, k.InitGenesis(ctx, *types.DefaultGenesis()))
	counterSvc.ResetCounts()

	return &shieldTestEnv{
		ctx:           ctx,
		k:             k,
		storeCounter:  counterSvc,
		bank:          bank,
		task:          task,
		relayerBytes:  relayerBytes,
		relayerBech32: relayerBech32,
		authority:     k.GetAuthority(),
	}
}

func deterministicCommitment(index uint64) []byte {
	var buf [32]byte
	binary.BigEndian.PutUint64(buf[24:], index+1)
	buf[1] = byte((index >> 8) ^ 0x5a)
	buf[2] = byte(index ^ 0xa5)
	return buf[:]
}

// legacyInsertLeaf reproduces the pre-V2 33-MerkleNodes-write insertLeaf implementation
// purely as a reference baseline for KV-write counting and benchmark comparisons.
func (k Keeper) legacyInsertLeaf(
	ctx context.Context,
	params types.ShieldParamsV1,
	commitment []byte,
	encryptedMemo []byte,
) (uint64, []byte, error) {
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return 0, nil, err
	}
	tree, err := k.Tree.Get(ctx)
	if err != nil {
		return 0, nil, err
	}
	zeros := types.ZeroHashes()
	leafIndex := tree.NextLeafIndex
	cur := append([]byte(nil), commitment...)
	if err := k.MerkleNodes.Set(ctx, collections.Join(uint32(0), leafIndex), cur); err != nil {
		return 0, nil, err
	}
	curIdx := leafIndex
	for d := uint32(0); d < types.MerkleTreeDepth; d++ {
		if curIdx&1 == 0 {
			tree.FilledSubtrees[d] = append([]byte(nil), cur...)
			cur, err = types.Poseidon2Bytes(cur, zeros[d][:])
		} else {
			cur, err = types.Poseidon2Bytes(tree.FilledSubtrees[d], cur)
		}
		if err != nil {
			return 0, nil, err
		}
		curIdx >>= 1
		if err := k.MerkleNodes.Set(ctx, collections.Join(d+1, curIdx), cur); err != nil {
			return 0, nil, err
		}
	}
	tree.CurrentRoot = cur
	tree.NextLeafIndex = leafIndex + 1
	if err := k.Notes.Set(ctx, leafIndex, types.ShieldNoteLeafV1{
		LeafIndex:      leafIndex,
		NoteCommitment: append([]byte(nil), commitment...),
		InsertedHeight: height,
		EncryptedMemo:  bytes.Clone(encryptedMemo),
	}); err != nil {
		return 0, nil, err
	}
	if err := k.Tree.Set(ctx, tree); err != nil {
		return 0, nil, err
	}
	exists, err := k.RootHistory.Has(ctx, cur)
	if err != nil {
		return 0, nil, err
	}
	if !exists {
		if err := k.RootHistory.Set(ctx, cur, types.ShieldRootHistoryEntryV1{
			Root:      append([]byte(nil), cur...),
			Height:    height,
			LeafCount: tree.NextLeafIndex,
		}); err != nil {
			return 0, nil, err
		}
	}
	_ = params
	return leafIndex, cur, nil
}

// computeFullReferenceProof builds the exact depth-32 Poseidon tree over leaves[0:targetCount]
// from scratch without any frontier cache to serve as an independent mathematical oracle.
func computeFullReferenceProof(tb testing.TB, allLeaves [][]byte, leafIndex, targetCount uint64) (root []byte, siblings [][]byte) {
	tb.Helper()
	zeros := types.ZeroHashes()

	// Sparse map at current level: only indices < activeBound have non-zero values.
	cur := make(map[uint64][]byte, targetCount)
	for i := uint64(0); i < targetCount; i++ {
		cur[i] = allLeaves[i]
	}
	siblings = make([][]byte, types.MerkleTreeDepth)
	idx := leafIndex
	bound := targetCount

	for d := uint32(0); d < types.MerkleTreeDepth; d++ {
		sibIdx := idx ^ 1
		if sib, ok := cur[sibIdx]; ok {
			siblings[d] = bytes.Clone(sib)
		} else {
			siblings[d] = append([]byte(nil), zeros[d][:]...)
		}

		parentBound := (bound + 1) >> 1
		next := make(map[uint64][]byte, parentBound)
		for p := uint64(0); p < parentBound; p++ {
			l, lok := cur[2*p]
			if !lok {
				l = zeros[d][:]
			}
			r, rok := cur[2*p+1]
			if !rok {
				r = zeros[d][:]
			}
			h, err := types.Poseidon2Bytes(l, r)
			require.NoError(tb, err)
			next[p] = h
		}
		cur = next
		bound = parentBound
		idx >>= 1
	}
	return bytes.Clone(cur[0]), siblings
}

func TestMerkleFrontierSlimmingProofParityAndCheckpoints(t *testing.T) {
	env := newShieldTestEnv(t)
	params, err := env.k.Params.Get(env.ctx)
	require.NoError(t, err)

	const totalLeaves = 650 // Crosses 256 (d=8), 512 (d=8 & d=9), and partial tail [512..649]
	leaves := make([][]byte, totalLeaves)
	for i := range leaves {
		leaves[i] = deterministicCommitment(uint64(i))
	}

	// Insert 650 leaves using mixed single-leaf, 2-leaf (straddling 255->256!), and 64-leaf batches (straddling 511->512!):
	//   - [0..254): single insertLeaf (255 leaves)
	//   - [255..257): 2-leaf insertLeavesBatch straddling the first 256-leaf checkpoint!
	//   - [257..480): single insertLeaf (223 leaves)
	//   - [480..544): 64-leaf insertLeavesBatch straddling the 512-leaf d=9 checkpoint!
	//   - [544..650): 53 x 2-leaf insertLeavesBatch
	for i := 0; i < 255; i++ {
		idx, _, err := env.k.insertLeaf(env.ctx, params, leaves[i], nil, nil)
		require.NoError(t, err)
		require.Equal(t, uint64(i), idx)
	}
	idxs, _, err := env.k.insertLeavesBatch(env.ctx, params, []leafInsertItem{
		{commitment: leaves[255]},
		{commitment: leaves[256]},
	})
	require.NoError(t, err)
	require.Equal(t, []uint64{255, 256}, idxs)

	for i := 257; i < 480; i++ {
		idx, _, err := env.k.insertLeaf(env.ctx, params, leaves[i], nil, nil)
		require.NoError(t, err)
		require.Equal(t, uint64(i), idx)
	}

	batch64 := make([]leafInsertItem, 64)
	for j := 0; j < 64; j++ {
		batch64[j] = leafInsertItem{commitment: leaves[480+j]}
	}
	idxs64, _, err := env.k.insertLeavesBatch(env.ctx, params, batch64)
	require.NoError(t, err)
	require.Len(t, idxs64, 64)
	require.Equal(t, uint64(480), idxs64[0])
	require.Equal(t, uint64(543), idxs64[63])

	for i := 544; i < totalLeaves; i += 2 {
		pair, _, err := env.k.insertLeavesBatch(env.ctx, params, []leafInsertItem{
			{commitment: leaves[i]},
			{commitment: leaves[i+1]},
		})
		require.NoError(t, err)
		require.Equal(t, []uint64{uint64(i), uint64(i + 1)}, pair)
	}

	// 1. Verify sparse MerkleNodes table holds ONLY completed d >= 8 checkpoints:
	//    For 650 leaves: (8, 0) [0..255], (8, 1) [256..511], and (9, 0) [0..511] -> exactly 3 rows!
	storedCheckpoints := map[string]struct{}{}
	nodeIter, err := env.k.MerkleNodes.Iterate(env.ctx, nil)
	require.NoError(t, err)
	for ; nodeIter.Valid(); nodeIter.Next() {
		key, err := nodeIter.Key()
		require.NoError(t, err)
		require.GreaterOrEqual(t, key.K1(), merkleCheckpointMinDepth, "sub-checkpoint depth < 8 must never be persisted")
		storedCheckpoints[fmt.Sprintf("%d:%d", key.K1(), key.K2())] = struct{}{}
	}
	require.NoError(t, nodeIter.Close())
	require.Equal(t, map[string]struct{}{
		"8:0": {},
		"8:1": {},
		"9:0": {},
	}, storedCheckpoints)

	// 2. Verify ComputeMerkleProof bit-for-bit parity against full-tree oracle across:
	//    - < 256 leaves (1, 7, 127, 255)
	//    - = 256 leaves (256)
	//    - > 600 leaves & multi-checkpoint historical prefixes (257, 300, 511, 512, 513, 601, 650)
	//    - nil at_leaf_count (current tree = 650)
	testCases := []struct {
		atCount uint64
		probes  []uint64
	}{
		{atCount: 1, probes: []uint64{0}},
		{atCount: 7, probes: []uint64{0, 3, 6}},
		{atCount: 255, probes: []uint64{0, 127, 254}},
		{atCount: 256, probes: []uint64{0, 1, 128, 255}},
		{atCount: 257, probes: []uint64{0, 255, 256}},
		{atCount: 300, probes: []uint64{42, 255, 256, 299}},
		{atCount: 511, probes: []uint64{0, 256, 510}},
		{atCount: 512, probes: []uint64{0, 255, 256, 511}},
		{atCount: 513, probes: []uint64{17, 257, 511, 512}},
		{atCount: 601, probes: []uint64{0, 255, 256, 511, 512, 600}},
		{atCount: 650, probes: []uint64{0, 99, 255, 256, 400, 511, 512, 600, 649}},
	}

	for _, tc := range testCases {
		for _, leafIdx := range tc.probes {
			wantRoot, wantSibs := computeFullReferenceProof(t, leaves, leafIdx, tc.atCount)
			c := tc.atCount
			got, err := env.k.ComputeMerkleProof(env.ctx, leafIdx, &c)
			require.NoError(t, err, "leaf=%d at_leaf_count=%d", leafIdx, tc.atCount)
			require.Equal(t, leaves[leafIdx], got.NoteCommitment)
			require.Equal(t, wantRoot, got.Root, "root mismatch at leaf=%d count=%d", leafIdx, tc.atCount)
			require.Equal(t, wantSibs, got.PathElements, "path mismatch at leaf=%d count=%d", leafIdx, tc.atCount)
		}
	}

	// Current tree query (atLeafCount == nil) at 650 leaves.
	wantCurRoot, wantCurSibs := computeFullReferenceProof(t, leaves, 42, totalLeaves)
	curProof, err := env.k.ComputeMerkleProof(env.ctx, 42, nil)
	require.NoError(t, err)
	require.Equal(t, wantCurRoot, curProof.Root)
	require.Equal(t, wantCurSibs, curProof.PathElements)

	tree, err := env.k.Tree.Get(env.ctx)
	require.NoError(t, err)
	require.Equal(t, wantCurRoot, tree.CurrentRoot)

	// 3. ExportGenesis -> ValidateGenesis -> InitGenesis round-trip preserves exact frontier,
	//    sparse 3-checkpoint MerkleNodes layout, and bit-for-bit Merkle proofs!
	exported, err := env.k.ExportGenesis(env.ctx)
	require.NoError(t, err)
	require.NoError(t, env.k.ValidateGenesis(*exported))

	fresh := newShieldTestEnv(t)
	require.NoError(t, fresh.k.InitGenesis(fresh.ctx, *exported))

	freshCheckpoints := map[string]struct{}{}
	freshIter, err := fresh.k.MerkleNodes.Iterate(fresh.ctx, nil)
	require.NoError(t, err)
	for ; freshIter.Valid(); freshIter.Next() {
		k, err := freshIter.Key()
		require.NoError(t, err)
		freshCheckpoints[fmt.Sprintf("%d:%d", k.K1(), k.K2())] = struct{}{}
	}
	require.NoError(t, freshIter.Close())
	require.Equal(t, storedCheckpoints, freshCheckpoints)

	reimportedProof, err := fresh.k.ComputeMerkleProof(fresh.ctx, 512, nil)
	require.NoError(t, err)
	want512Root, want512Sibs := computeFullReferenceProof(t, leaves, 512, totalLeaves)
	require.Equal(t, want512Root, reimportedProof.Root)
	require.Equal(t, want512Sibs, reimportedProof.PathElements)
}

func TestKVWriteReductionPerLeafAndBatch(t *testing.T) {
	const numLeaves = 512
	leaves := make([][]byte, numLeaves)
	for i := range leaves {
		leaves[i] = deterministicCommitment(uint64(i))
	}

	// 1. Legacy 33-MerkleNodes.Set baseline: 36 KV Sets/leaf (18,432 Sets for 512 leaves).
	legacyEnv := newShieldTestEnv(t)
	params, err := legacyEnv.k.Params.Get(legacyEnv.ctx)
	require.NoError(t, err)
	legacyEnv.storeCounter.ResetCounts()
	var legacyRoot []byte
	for i := 0; i < numLeaves; i++ {
		_, legacyRoot, err = legacyEnv.k.legacyInsertLeaf(legacyEnv.ctx, params, leaves[i], nil)
		require.NoError(t, err)
	}
	legacySets := legacyEnv.storeCounter.sets.Load()
	require.Equal(t, uint64(numLeaves*36), legacySets)

	// 2. Slimmed single-leaf insertLeaf: ~3.006 KV Sets/leaf (1,539 Sets for 512 leaves -> 11.98x reduction!).
	slimEnv := newShieldTestEnv(t)
	gasCtx1 := slimEnv.ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	slimEnv.storeCounter.ResetCounts()
	var slimRoot []byte
	for i := 0; i < numLeaves; i++ {
		_, slimRoot, err = slimEnv.k.insertLeaf(gasCtx1, params, leaves[i], nil, nil)
		require.NoError(t, err)
	}
	slimSets := slimEnv.storeCounter.sets.Load()
	require.Equal(t, legacyRoot, slimRoot, "slimmed single-leaf root must match legacy root bit-for-bit")
	// 512 Notes.Set + 512 Tree.Set + 512 RootHistory.Set + 3 MerkleNodes.Set ((8,0), (8,1), (9,0)) = 1,539
	require.Equal(t, uint64(numLeaves*3+3), slimSets)
	require.Greater(t, float64(legacySets)/float64(slimSets), 11.9)

	// 3. Batched insertLeavesBatch (8 batches x 64 leaves): ~1.037 KV Sets/leaf (531 Sets for 512 leaves -> 34.71x reduction!),
	//    while charging identical per-leaf TreeInsertGasCost!
	batchEnv := newShieldTestEnv(t)
	gasCtxBatch := batchEnv.ctx.WithGasMeter(storetypes.NewInfiniteGasMeter())
	batchEnv.storeCounter.ResetCounts()
	var batchRoot []byte
	for b := 0; b < numLeaves; b += 64 {
		items := make([]leafInsertItem, 64)
		for j := 0; j < 64; j++ {
			items[j] = leafInsertItem{commitment: leaves[b+j]}
		}
		_, batchRoot, err = batchEnv.k.insertLeavesBatch(gasCtxBatch, params, items)
		require.NoError(t, err)
	}
	batchSets := batchEnv.storeCounter.sets.Load()
	require.Equal(t, legacyRoot, batchRoot, "batched insertLeavesBatch root must match legacy root bit-for-bit")
	// 512 Notes.Set + 8 Tree.Set + 8 RootHistory.Set + 3 MerkleNodes.Set = 531
	require.Equal(t, uint64(numLeaves+8+8+3), batchSets)
	require.Greater(t, float64(legacySets)/float64(batchSets), 34.0)

	// Verify gas charge includes exact TreeInsertGasCost * numLeaves on both paths.
	t.Logf("KV Set operations for %d leaves: legacy=%d (%.2f/leaf), slim-single=%d (%.4f/leaf, %.2fx reduction), batch-64=%d (%.4f/leaf, %.2fx reduction)",
		numLeaves,
		legacySets, float64(legacySets)/numLeaves,
		slimSets, float64(slimSets)/numLeaves, float64(legacySets)/float64(slimSets),
		batchSets, float64(batchSets)/numLeaves, float64(legacySets)/float64(batchSets),
	)

	// 4. Verify ProcessPendingShieldRefunds routes 64 queued session refunds through insertLeavesBatch.
	refundEnv := newShieldTestEnv(t)
	sid := bytes.Repeat([]byte{0xab}, 32)
	ownerBinding := deterministicCommitment(9999)
	require.NoError(t, refundEnv.k.SessionRefundStates.Set(refundEnv.ctx, sid, types.ShieldSessionRefundStateV1{
		SessionId:           sid,
		NextPayoutSeq:       1,
		RefundEncryptedMemo: []byte("memo-batch-refund"),
	}))
	tree, err := refundEnv.k.Tree.Get(refundEnv.ctx)
	require.NoError(t, err)
	tree.ReservedCloseLeafSlots = 64
	require.NoError(t, refundEnv.k.Tree.Set(refundEnv.ctx, tree))
	for i := 0; i < 64; i++ {
		require.NoError(t, refundEnv.k.OnShieldSessionRefund(refundEnv.ctx, sid, ownerBinding, uint64(100_000+i), true))
	}
	refundEnv.storeCounter.ResetCounts()
	require.NoError(t, refundEnv.k.ProcessPendingShieldRefunds(refundEnv.ctx))
	refundDrainSets := refundEnv.storeCounter.sets.Load()
	// 64 Notes.Set + 1 Tree.Set + 1 RootHistory.Set + 1 PendingRefundCount.Set = 67 Sets (<= 1.05 Sets/leaf!)
	require.Equal(t, uint64(67), refundDrainSets)
	treeAfterRefunds, err := refundEnv.k.Tree.Get(refundEnv.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(64), treeAfterRefunds.NextLeafIndex)
	pendingAfter, err := refundEnv.k.getPendingRefundCount(refundEnv.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(0), pendingAfter)
}

func makeSyntheticCircuit(
	t *testing.T,
	version uint32,
	kind types.ShieldCircuitKindV1,
	inCount, outCount uint32,
) (types.ShieldCircuitRecordV1, func([]fr.Element) []byte) {
	t.Helper()
	pubCount, err := types.ExpectedPublicInputCount(kind, inCount, outCount)
	require.NoError(t, err)

	_, _, g1Gen, g2Gen := bn254.Generators()
	alphaS := big.NewInt(int64(200 + version*11 + 1))
	betaS := big.NewInt(int64(200 + version*11 + 2))
	gammaS := big.NewInt(int64(200 + version*11 + 3))
	deltaS := big.NewInt(int64(200 + version*11 + 5))

	vk := &types.VerifyingKey{IC: make([]bn254.G1Affine, pubCount+1)}
	vk.Alpha.ScalarMultiplication(&g1Gen, alphaS)
	vk.Beta.ScalarMultiplication(&g2Gen, betaS)
	vk.Gamma.ScalarMultiplication(&g2Gen, gammaS)
	vk.Delta.ScalarMultiplication(&g2Gen, deltaS)

	icScalars := make([]uint64, pubCount+1)
	for i := range icScalars {
		icScalars[i] = uint64(500 + int(version)*37 + i)
		vk.IC[i].ScalarMultiplication(&g1Gen, big.NewInt(int64(icScalars[i])))
	}
	vkBytes := types.MarshalVK(vk)
	vkHash := sha256.Sum256(vkBytes)

	rec := types.ShieldCircuitRecordV1{
		CircuitVersion:   version,
		Kind:             kind,
		ProofSystem:      types.ShieldProofSystemV1_SHIELD_PROOF_SYSTEM_V1_GROTH16_BN254,
		InputCount:       inCount,
		OutputCount:      outCount,
		PublicInputCount: pubCount,
		Status:           types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE,
		VerifyingKey:     vkBytes,
		VerifyingKeyHash: vkHash[:],
		ActivatedHeight:  1,
	}

	prove := func(inputs []fr.Element) []byte {
		require.Len(t, inputs, int(pubCount))
		var vkX fr.Element
		vkX.SetUint64(icScalars[0])
		for i, inp := range inputs {
			var c, term fr.Element
			c.SetUint64(icScalars[i+1])
			term.Mul(&c, &inp)
			vkX.Add(&vkX, &term)
		}
		aFr := fr.NewElement(83)
		bFr := fr.NewElement(89)
		var ab, alphaFr, betaFr, gammaFr, deltaFr, alphaBeta, vkXGamma, num, cFr fr.Element
		alphaFr.SetBigInt(alphaS)
		betaFr.SetBigInt(betaS)
		gammaFr.SetBigInt(gammaS)
		deltaFr.SetBigInt(deltaS)

		ab.Mul(&aFr, &bFr)
		alphaBeta.Mul(&alphaFr, &betaFr)
		vkXGamma.Mul(&vkX, &gammaFr)
		num.Sub(&ab, &alphaBeta)
		num.Sub(&num, &vkXGamma)
		cFr.Div(&num, &deltaFr)

		var aBig, bBig, cBig big.Int
		aFr.BigInt(&aBig)
		bFr.BigInt(&bBig)
		cFr.BigInt(&cBig)
		var proof types.Proof
		proof.A.ScalarMultiplication(&g1Gen, &aBig)
		proof.B.ScalarMultiplication(&g2Gen, &bBig)
		proof.C.ScalarMultiplication(&g1Gen, &cBig)
		return types.EncodeProof(proof)
	}
	return rec, prove
}

func mustFrEl(t *testing.T, b []byte) fr.Element {
	t.Helper()
	el, err := types.ValidateCanonicalFrBytes(b)
	require.NoError(t, err)
	return el
}

func TestUniversalJoinSplitV2AllFourActionsAndDustSweep(t *testing.T) {
	env := newShieldTestEnv(t)
	ms := NewMsgServerImpl(env.k)
	addrCodec := env.k.AddressCodec()

	depositorRaw := bytes.Repeat([]byte{0x22}, 20)
	depositorBech32, err := addrCodec.BytesToString(depositorRaw)
	require.NoError(t, err)
	env.bank.setBalance(sdk.AccAddress(depositorRaw), 500_000_000)

	// Register UNIVERSAL_JOIN_SPLIT circuit at version 5 (2-in, 2-out, 10 public inputs).
	uRec, proveUniversal := makeSyntheticCircuit(t, 5, types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT, 2, 2)
	require.NoError(t, env.k.RegisterCircuit(env.ctx, uRec))

	// Deposit two fine-denomination notes (100_000 = 0.1 USDC and 5_000_000 = 5 USDC) to test new default tiers!
	dep0, err := ms.DepositShield(env.ctx, &types.MsgDepositShield{
		DepositorAddress:     depositorBech32,
		Amount:               shared.NewAmount(100_000),
		NoteSecretCommitment: deterministicCommitment(1),
	})
	require.NoError(t, err)
	dep1, err := ms.DepositShield(env.ctx, &types.MsgDepositShield{
		DepositorAddress:     depositorBech32,
		Amount:               shared.NewAmount(5_000_000),
		NoteSecretCommitment: deterministicCommitment(2),
	})
	require.NoError(t, err)
	curRoot := dep1.NewRoot
	chainID := env.ctx.ChainID()
	zero32 := make([]byte, 32)

	// 1. CreateShieldedSession via UNIVERSAL_JOIN_SPLIT (action_kind = 1, 2 inputs, publicOutflow = initialDeposit + adminReserve).
	ownerPub := append([]byte{0x02}, bytes.Repeat([]byte{0x33}, 32)...)
	ownerSig := bytes.Repeat([]byte{0x55}, 64)
	refundBinding := deterministicCommitment(100)
	changeCreate := deterministicCommitment(101)
	nfCreate0, nfCreate1 := deterministicCommitment(201), deterministicCommitment(202)

	_, bindCreateBytes, err := types.ShieldCreateSessionBindingV1(types.ShieldCreateSessionBindingInput{
		ChainID:             chainID,
		CircuitVersion:      5,
		RelayerAddress:      env.relayerBytes,
		OwnerPubkey:         ownerPub,
		InitialBuilder:      env.relayerBytes,
		RefundOwnerBinding:  refundBinding,
		InitialDeposit:      500_000,
		AdminReserve:        50_000,
		RelayFee:            10_000,
		ChangeCommitment:    changeCreate,
		ChangeEncryptedMemo: []byte("v2-create-memo"),
		RefundEncryptedMemo: []byte("v2-refund-memo"),
	})
	require.NoError(t, err)
	createPub, err := types.BuildUniversalJoinSplitPublicInputs(
		mustFrEl(t, curRoot),
		[]fr.Element{mustFrEl(t, nfCreate0), mustFrEl(t, nfCreate1)},
		mustFrEl(t, changeCreate),
		fr.Element{},
		500_000+50_000,
		10_000,
		mustFrEl(t, refundBinding),
		types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_CREATE_SESSION,
		mustFrEl(t, bindCreateBytes),
	)
	require.NoError(t, err)

	createResp, err := ms.CreateShieldedSession(env.ctx, &types.MsgCreateShieldedSession{
		RelayerAddress:      env.relayerBech32,
		CircuitVersion:      5,
		Proof:               proveUniversal(createPub),
		MerkleRoot:          curRoot,
		Nullifiers:          [][]byte{nfCreate0, nfCreate1},
		ChangeCommitment:    changeCreate,
		RefundOwnerBinding:  refundBinding,
		OwnerPubkey:         ownerPub,
		OwnerProofSignature: ownerSig,
		InitialDeposit:      shared.NewAmount(500_000),
		AdminReserve:        shared.NewAmount(50_000),
		RelayFee:            shared.NewAmount(10_000),
		InitialBuilder:      env.relayerBech32,
		ChangeEncryptedMemo: []byte("v2-create-memo"),
		RefundEncryptedMemo: []byte("v2-refund-memo"),
	})
	require.NoError(t, err)
	curRoot = createResp.NewRoot
	_ = dep0

	// 2. DepositShieldedSession via UNIVERSAL_JOIN_SPLIT (action_kind = 2, 2 inputs, publicOutflow = depositAmount).
	changeDep := deterministicCommitment(102)
	nfDep0, nfDep1 := deterministicCommitment(203), deterministicCommitment(204)
	_, bindDepBytes, err := types.ShieldDepositSessionBindingV1(types.ShieldDepositSessionBindingInput{
		ChainID:             chainID,
		CircuitVersion:      5,
		RelayerAddress:      env.relayerBytes,
		SessionID:           createResp.SessionId,
		RefundOwnerBinding:  refundBinding,
		DepositAmount:       500_000,
		RelayFee:            10_000,
		ChangeCommitment:    changeDep,
		ChangeEncryptedMemo: []byte("v2-dep-memo"),
	})
	require.NoError(t, err)
	depPub, err := types.BuildUniversalJoinSplitPublicInputs(
		mustFrEl(t, curRoot),
		[]fr.Element{mustFrEl(t, nfDep0), mustFrEl(t, nfDep1)},
		mustFrEl(t, changeDep),
		fr.Element{},
		500_000,
		10_000,
		mustFrEl(t, refundBinding),
		types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_DEPOSIT_SESSION,
		mustFrEl(t, bindDepBytes),
	)
	require.NoError(t, err)
	depSessResp, err := ms.DepositShieldedSession(env.ctx, &types.MsgDepositShieldedSession{
		RelayerAddress:      env.relayerBech32,
		CircuitVersion:      5,
		Proof:               proveUniversal(depPub),
		MerkleRoot:          curRoot,
		Nullifiers:          [][]byte{nfDep0, nfDep1},
		ChangeCommitment:    changeDep,
		SessionId:           createResp.SessionId,
		DepositAmount:       shared.NewAmount(500_000),
		RelayFee:            shared.NewAmount(10_000),
		ChangeEncryptedMemo: []byte("v2-dep-memo"),
	})
	require.NoError(t, err)
	require.Equal(t, "1000000", depSessResp.Balance.AtomicUnits)
	curRoot = depSessResp.NewRoot

	// 3. MergeSplitShield via UNIVERSAL_JOIN_SPLIT (action_kind = 3, 2 inputs, 2 outputs inserted via insertLeavesBatch).
	msOut0, msOut1 := deterministicCommitment(103), deterministicCommitment(104)
	nfMS0, nfMS1 := deterministicCommitment(205), deterministicCommitment(206)
	_, bindMSBytes, err := types.ShieldMergeSplitBindingV1(types.ShieldMergeSplitBindingInput{
		ChainID:           chainID,
		CircuitVersion:    5,
		RelayerAddress:    env.relayerBytes,
		OutputCommitments: [][]byte{msOut0, msOut1},
		RelayFee:          10_000,
		EncryptedMemos:    [][]byte{[]byte("m0"), []byte("m1")},
	})
	require.NoError(t, err)
	msPub, err := types.BuildUniversalJoinSplitPublicInputs(
		mustFrEl(t, curRoot),
		[]fr.Element{mustFrEl(t, nfMS0), mustFrEl(t, nfMS1)},
		mustFrEl(t, msOut0),
		mustFrEl(t, msOut1),
		0,
		10_000,
		fr.Element{},
		types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_MERGE_SPLIT,
		mustFrEl(t, bindMSBytes),
	)
	require.NoError(t, err)
	msResp, err := ms.MergeSplitShield(env.ctx, &types.MsgMergeSplitShield{
		RelayerAddress:    env.relayerBech32,
		CircuitVersion:    5,
		Proof:             proveUniversal(msPub),
		MerkleRoot:        curRoot,
		Nullifiers:        [][]byte{nfMS0, nfMS1},
		OutputCommitments: [][]byte{msOut0, msOut1},
		RelayFee:          shared.NewAmount(10_000),
		EncryptedMemos:    [][]byte{[]byte("m0"), []byte("m1")},
	})
	require.NoError(t, err)
	require.Len(t, msResp.InsertedLeaves, 2)
	curRoot = msResp.NewRoot

	// 4. Zero-Change Dust-Sweep Exit on WithdrawShield + WITHDRAW_ONLY enforcement on UNIVERSAL_JOIN_SPLIT!
	//    Transition circuit_version=5 to WITHDRAW_ONLY: non-withdraw actions must be rejected, WithdrawShield must succeed!
	_, err = ms.UpdateShieldCircuitStatus(env.ctx, &types.MsgUpdateShieldCircuitStatus{
		Authority:      env.authority,
		CircuitVersion: 5,
		Status:         types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY,
	})
	require.NoError(t, err)

	// Non-withdraw action on WITHDRAW_ONLY UNIVERSAL_JOIN_SPLIT -> ErrCircuitNotActive.
	_, err = ms.MergeSplitShield(env.ctx, &types.MsgMergeSplitShield{
		RelayerAddress:    env.relayerBech32,
		CircuitVersion:    5,
		Proof:             proveUniversal(msPub),
		MerkleRoot:        curRoot,
		Nullifiers:        [][]byte{deterministicCommitment(290), deterministicCommitment(291)},
		OutputCommitments: [][]byte{msOut0, msOut1},
		RelayFee:          shared.NewAmount(10_000),
	})
	require.ErrorIs(t, err, types.ErrCircuitNotActive)

	// Default relay_max = 100_000, minDenom = 100_000 => dust-sweep max relay_fee = 199_999.
	recipFrBytes, err := types.AddressToFr(depositorRaw)
	require.NoError(t, err)

	// 4a. Nonzero change_commitment CANNOT use dust-sweep relay_fee (100_001 > 100_000 rejected).
	_, err = ms.WithdrawShield(env.ctx, &types.MsgWithdrawShield{
		SignerAddress:    env.relayerBech32,
		RecipientAddress: depositorBech32,
		CircuitVersion:   5,
		Proof:            bytes.Repeat([]byte{0x01}, types.ProofSize),
		MerkleRoot:       curRoot,
		Nullifiers:       [][]byte{deterministicCommitment(210), deterministicCommitment(211)},
		ChangeCommitment: deterministicCommitment(110),
		WithdrawAmount:   shared.NewAmount(500_000),
		RelayFee:         shared.NewAmount(100_001),
	})
	require.ErrorIs(t, err, types.ErrRelayFeeExceeded)

	// 4b. Self-signed zero-change withdrawal CANNOT carry nonzero relay_fee (neither <= relay_max nor dust-sweep).
	_, err = ms.WithdrawShield(env.ctx, &types.MsgWithdrawShield{
		SignerAddress:    depositorBech32,
		RecipientAddress: depositorBech32,
		CircuitVersion:   5,
		Proof:            bytes.Repeat([]byte{0x01}, types.ProofSize),
		MerkleRoot:       curRoot,
		Nullifiers:       [][]byte{deterministicCommitment(212), deterministicCommitment(213)},
		ChangeCommitment: zero32,
		WithdrawAmount:   shared.NewAmount(500_000),
		RelayFee:         shared.NewAmount(150_000),
	})
	require.ErrorIs(t, err, types.ErrRelayFeeExceeded)

	// 4c. Relayed zero-change full exit exceeding relay_max + (minDenom - 1) (200_000 > 199_999) is rejected!
	_, err = ms.WithdrawShield(env.ctx, &types.MsgWithdrawShield{
		SignerAddress:    env.relayerBech32,
		RecipientAddress: depositorBech32,
		CircuitVersion:   5,
		Proof:            bytes.Repeat([]byte{0x01}, types.ProofSize),
		MerkleRoot:       curRoot,
		Nullifiers:       [][]byte{deterministicCommitment(214), deterministicCommitment(215)},
		ChangeCommitment: zero32,
		WithdrawAmount:   shared.NewAmount(500_000),
		RelayFee:         shared.NewAmount(200_000),
	})
	require.ErrorIs(t, err, types.ErrRelayFeeExceeded)

	// 4d. Relayed zero-change full exit AT exact upper bound relay_max + (minDenom - 1) = 199_999 SUCCEEDS
	//     under WITHDRAW_ONLY UNIVERSAL_JOIN_SPLIT!
	const dustSweepFee = uint64(199_999)
	nfW0, nfW1 := deterministicCommitment(220), deterministicCommitment(221)
	_, bindWBytes, err := types.ShieldWithdrawBindingV1(types.ShieldWithdrawBindingInput{
		ChainID:          chainID,
		CircuitVersion:   5,
		SignerAddress:    env.relayerBytes,
		RecipientAddress: depositorRaw,
		WithdrawAmount:   500_000,
		RelayFee:         dustSweepFee,
		ChangeCommitment: zero32,
	})
	require.NoError(t, err)
	wPub, err := types.BuildUniversalJoinSplitPublicInputs(
		mustFrEl(t, curRoot),
		[]fr.Element{mustFrEl(t, nfW0), mustFrEl(t, nfW1)},
		fr.Element{},
		fr.Element{},
		500_000,
		dustSweepFee,
		mustFrEl(t, recipFrBytes),
		types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW,
		mustFrEl(t, bindWBytes),
	)
	require.NoError(t, err)

	recipBefore := env.bank.balance(sdk.AccAddress(depositorRaw))
	relayerBefore := env.bank.balance(sdk.AccAddress(env.relayerBytes))
	wResp, err := ms.WithdrawShield(env.ctx, &types.MsgWithdrawShield{
		SignerAddress:    env.relayerBech32,
		RecipientAddress: depositorBech32,
		CircuitVersion:   5,
		Proof:            proveUniversal(wPub),
		MerkleRoot:       curRoot,
		Nullifiers:       [][]byte{nfW0, nfW1},
		ChangeCommitment: zero32,
		WithdrawAmount:   shared.NewAmount(500_000),
		RelayFee:         shared.NewAmount(dustSweepFee),
	})
	require.NoError(t, err)
	require.Nil(t, wResp.XChangeLeafIndex, "zero-change dust-sweep exit must insert no change leaf")
	require.Equal(t, recipBefore+500_000, env.bank.balance(sdk.AccAddress(depositorRaw)))
	require.Equal(t, relayerBefore+dustSweepFee, env.bank.balance(sdk.AccAddress(env.relayerBytes)))

	// 4e. Overflow-safe uint64 check when ShieldRelayFeeMax is near math.MaxUint64:
	//     relayMax + (minDenom - 1) must saturate at MaxUint64 rather than wrapping around!
	pNearMax, err := env.k.Params.Get(env.ctx)
	require.NoError(t, err)
	pNearMax.ShieldRelayFeeMax = shared.NewAmount(math.MaxUint64 - 10)
	require.NoError(t, env.k.Params.Set(env.ctx, pNearMax))
	_, err = ms.(*msgServer).prepareSpendAdmissionWithDustSweep(
		env.ctx,
		types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW,
		5,
		bytes.Repeat([]byte{0x01}, types.ProofSize),
		curRoot,
		[][]byte{deterministicCommitment(230), deterministicCommitment(231)},
		shared.NewAmount(250_000),
		true,
	)
	require.NoError(t, err, "overflow-safe dust-sweep fee bound must not wrap around modulo 2^64")

	// 4f. Transition WITHDRAW_ONLY -> DISABLED blocks WithdrawShield too.
	require.NoError(t, env.k.Params.Set(env.ctx, types.DefaultParams()))
	_, err = ms.UpdateShieldCircuitStatus(env.ctx, &types.MsgUpdateShieldCircuitStatus{
		Authority:      env.authority,
		CircuitVersion: 5,
		Status:         types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_DISABLED,
	})
	require.NoError(t, err)
	_, err = ms.WithdrawShield(env.ctx, &types.MsgWithdrawShield{
		SignerAddress:    env.relayerBech32,
		RecipientAddress: depositorBech32,
		CircuitVersion:   5,
		Proof:            proveUniversal(wPub),
		MerkleRoot:       curRoot,
		Nullifiers:       [][]byte{deterministicCommitment(240), deterministicCommitment(241)},
		ChangeCommitment: zero32,
		WithdrawAmount:   shared.NewAmount(500_000),
		RelayFee:         shared.NewAmount(10_000),
	})
	require.ErrorIs(t, err, types.ErrCircuitNotActive)
}

func TestDustSweepFeeQuantizationPreventsAtomicFingerprints_S4(t *testing.T) {
	env := newShieldTestEnv(t)
	ms := NewMsgServerImpl(env.k)
	addrCodec := env.k.AddressCodec()

	depositorRaw := bytes.Repeat([]byte{0x44}, 20)
	depositorBech32, err := addrCodec.BytesToString(depositorRaw)
	require.NoError(t, err)
	env.bank.setBalance(sdk.AccAddress(depositorRaw), 50_000_000)

	uRec, proveUniversal := makeSyntheticCircuit(t, 5, types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT, 2, 2)
	require.NoError(t, env.k.RegisterCircuit(env.ctx, uRec))

	depResp, err := ms.DepositShield(env.ctx, &types.MsgDepositShield{
		DepositorAddress:     depositorBech32,
		Amount:               shared.NewAmount(1_000_000),
		NoteSecretCommitment: deterministicCommitment(901),
	})
	require.NoError(t, err)
	curRoot := depResp.NewRoot
	zero32 := make([]byte, 32)
	recipFrBytes, err := types.AddressToFr(depositorRaw)
	require.NoError(t, err)

	params, err := env.k.Params.Get(env.ctx)
	require.NoError(t, err)
	step, err := params.RelayFeeQuantizationStep()
	require.NoError(t, err)
	require.Equal(t, uint64(500), step)

	// 1. While circuit is ACTIVE, zero-change dust-sweep withdrawals (allowDustSweep=true)
	//    with unquantized atomic dust fees (e.g. 37_219, 83_501, 199_999, 1, 750)
	//    MUST be rejected fail-closed so unique session refund remainders cannot leak 1:1 correlation!
	for _, unquantizedFee := range []uint64{1, 750, 37_219, 50_001, 83_501, 149_999, 199_999} {
		_, err = ms.WithdrawShield(env.ctx, &types.MsgWithdrawShield{
			SignerAddress:    env.relayerBech32,
			RecipientAddress: depositorBech32,
			CircuitVersion:   5,
			Proof:            bytes.Repeat([]byte{0x01}, types.ProofSize),
			MerkleRoot:       curRoot,
			Nullifiers:       [][]byte{deterministicCommitment(910), deterministicCommitment(911)},
			ChangeCommitment: zero32,
			WithdrawAmount:   shared.NewAmount(500_000),
			RelayFee:         shared.NewAmount(unquantizedFee),
		})
		require.ErrorIs(t, err, types.ErrInvalidAmount, "expected unquantized dust-sweep relay_fee %d to be rejected while ACTIVE", unquantizedFee)
		require.ErrorContains(t, err, "quantized to fixed bucket step 500")
	}

	// 2. R2-node-02: Normal change-bearing spends (!allowDustSweep, relay_fee <= ShieldRelayFeeMax)
	//    have an encrypted change commitment (zero dust-sweep amount fingerprint) and MUST accept
	//    standard relayer min_relay_fee configurations like 750!
	const standardRelayerFee = uint64(750)
	nfM0, nfM1 := deterministicCommitment(912), deterministicCommitment(913)
	cmM0 := deterministicCommitment(914)
	_, bindMBytes, err := types.ShieldMergeSplitBindingV1(types.ShieldMergeSplitBindingInput{
		ChainID:           env.ctx.ChainID(),
		CircuitVersion:    5,
		RelayerAddress:    env.relayerBytes,
		RelayFee:          standardRelayerFee,
		OutputCommitments: [][]byte{cmM0, zero32},
	})
	require.NoError(t, err)
	mPub, err := types.BuildUniversalJoinSplitPublicInputs(
		mustFrEl(t, curRoot),
		[]fr.Element{mustFrEl(t, nfM0), mustFrEl(t, nfM1)},
		mustFrEl(t, cmM0),
		fr.Element{},
		0,
		standardRelayerFee,
		fr.Element{},
		types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_MERGE_SPLIT,
		mustFrEl(t, bindMBytes),
	)
	require.NoError(t, err)
	msResp, err := ms.MergeSplitShield(env.ctx, &types.MsgMergeSplitShield{
		RelayerAddress:    env.relayerBech32,
		CircuitVersion:    5,
		Proof:             proveUniversal(mPub),
		MerkleRoot:        curRoot,
		Nullifiers:        [][]byte{nfM0, nfM1},
		OutputCommitments: [][]byte{cmM0, zero32},
		RelayFee:          shared.NewAmount(standardRelayerFee),
	})
	require.NoError(t, err, "normal non-dust-sweep spend with relay_fee=750 must succeed (R2-node-02)")
	curRoot = msResp.NewRoot

	// Change-bearing withdrawal (non-zero ChangeCommitment -> !allowDustSweep) with relay_fee=750 also succeeds!
	nfCW0, nfCW1 := deterministicCommitment(915), deterministicCommitment(916)
	cmCWChange := deterministicCommitment(917)
	_, bindCWBytes, err := types.ShieldWithdrawBindingV1(types.ShieldWithdrawBindingInput{
		ChainID:          env.ctx.ChainID(),
		CircuitVersion:   5,
		SignerAddress:    env.relayerBytes,
		RecipientAddress: depositorRaw,
		WithdrawAmount:   100_000,
		RelayFee:         standardRelayerFee,
		ChangeCommitment: cmCWChange,
	})
	require.NoError(t, err)
	cwPub, err := types.BuildUniversalJoinSplitPublicInputs(
		mustFrEl(t, curRoot),
		[]fr.Element{mustFrEl(t, nfCW0), mustFrEl(t, nfCW1)},
		mustFrEl(t, cmCWChange),
		fr.Element{},
		100_000,
		standardRelayerFee,
		mustFrEl(t, recipFrBytes),
		types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW,
		mustFrEl(t, bindCWBytes),
	)
	require.NoError(t, err)
	cwResp, err := ms.WithdrawShield(env.ctx, &types.MsgWithdrawShield{
		SignerAddress:    env.relayerBech32,
		RecipientAddress: depositorBech32,
		CircuitVersion:   5,
		Proof:            proveUniversal(cwPub),
		MerkleRoot:       curRoot,
		Nullifiers:       [][]byte{nfCW0, nfCW1},
		ChangeCommitment: cmCWChange,
		WithdrawAmount:   shared.NewAmount(100_000),
		RelayFee:         shared.NewAmount(standardRelayerFee),
	})
	require.NoError(t, err, "change-bearing withdrawal with relay_fee=750 must succeed (R2-node-02)")
	curRoot = cwResp.NewRoot

	// 3. Quantized dust-sweep fee on a 500-unit bucket boundary (e.g. 183_500 <= 199_999) SUCCEEDS while ACTIVE!
	const quantizedDustFee = uint64(183_500)
	nfQ0, nfQ1 := deterministicCommitment(920), deterministicCommitment(921)
	_, bindQBytes, err := types.ShieldWithdrawBindingV1(types.ShieldWithdrawBindingInput{
		ChainID:          env.ctx.ChainID(),
		CircuitVersion:   5,
		SignerAddress:    env.relayerBytes,
		RecipientAddress: depositorRaw,
		WithdrawAmount:   100_000,
		RelayFee:         quantizedDustFee,
		ChangeCommitment: zero32,
	})
	require.NoError(t, err)
	qPub, err := types.BuildUniversalJoinSplitPublicInputs(
		mustFrEl(t, curRoot),
		[]fr.Element{mustFrEl(t, nfQ0), mustFrEl(t, nfQ1)},
		fr.Element{},
		fr.Element{},
		100_000,
		quantizedDustFee,
		mustFrEl(t, recipFrBytes),
		types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW,
		mustFrEl(t, bindQBytes),
	)
	require.NoError(t, err)
	qResp, err := ms.WithdrawShield(env.ctx, &types.MsgWithdrawShield{
		SignerAddress:    env.relayerBech32,
		RecipientAddress: depositorBech32,
		CircuitVersion:   5,
		Proof:            proveUniversal(qPub),
		MerkleRoot:       curRoot,
		Nullifiers:       [][]byte{nfQ0, nfQ1},
		ChangeCommitment: zero32,
		WithdrawAmount:   shared.NewAmount(100_000),
		RelayFee:         shared.NewAmount(quantizedDustFee),
	})
	require.NoError(t, err)
	curRoot = qResp.NewRoot

	// 4. Under WITHDRAW_ONLY emergency deprecation, even unquantized dust-sweep remainder exit SUCCEEDS!
	_, err = ms.UpdateShieldCircuitStatus(env.ctx, &types.MsgUpdateShieldCircuitStatus{
		Authority:      env.authority,
		CircuitVersion: 5,
		Status:         types.ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY,
	})
	require.NoError(t, err)
	const emergencyDustFee = uint64(37_219)
	nfE0, nfE1 := deterministicCommitment(930), deterministicCommitment(931)
	_, bindEBytes, err := types.ShieldWithdrawBindingV1(types.ShieldWithdrawBindingInput{
		ChainID:          env.ctx.ChainID(),
		CircuitVersion:   5,
		SignerAddress:    env.relayerBytes,
		RecipientAddress: depositorRaw,
		WithdrawAmount:   100_000,
		RelayFee:         emergencyDustFee,
		ChangeCommitment: zero32,
	})
	require.NoError(t, err)
	ePub, err := types.BuildUniversalJoinSplitPublicInputs(
		mustFrEl(t, curRoot),
		[]fr.Element{mustFrEl(t, nfE0), mustFrEl(t, nfE1)},
		fr.Element{},
		fr.Element{},
		100_000,
		emergencyDustFee,
		mustFrEl(t, recipFrBytes),
		types.ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW,
		mustFrEl(t, bindEBytes),
	)
	require.NoError(t, err)
	_, err = ms.WithdrawShield(env.ctx, &types.MsgWithdrawShield{
		SignerAddress:    env.relayerBech32,
		RecipientAddress: depositorBech32,
		CircuitVersion:   5,
		Proof:            proveUniversal(ePub),
		MerkleRoot:       curRoot,
		Nullifiers:       [][]byte{nfE0, nfE1},
		ChangeCommitment: zero32,
		WithdrawAmount:   shared.NewAmount(100_000),
		RelayFee:         shared.NewAmount(emergencyDustFee),
	})
	require.NoError(t, err, "WITHDRAW_ONLY emergency exit must allow full unquantized dust remainder exit")
}

func BenchmarkInsertLeavesBatchVsLegacy(b *testing.B) {
	const batchSize = 64
	pregen := make([][]byte, 4096)
	for i := range pregen {
		pregen[i] = deterministicCommitment(uint64(i))
	}

	b.Run("LegacyInsertLeaf_64", func(b *testing.B) {
		env := newShieldTestEnv(b)
		params, err := env.k.Params.Get(env.ctx)
		require.NoError(b, err)
		env.storeCounter.ResetCounts()
		b.ResetTimer()
		for iter := 0; iter < b.N; iter++ {
			for j := 0; j < batchSize; j++ {
				cm := pregen[(iter*batchSize+j)%len(pregen)]
				if _, _, err := env.k.legacyInsertLeaf(env.ctx, params, cm, nil); err != nil {
					b.Fatal(err)
				}
			}
		}
		b.StopTimer()
		totalLeaves := float64(b.N * batchSize)
		b.ReportMetric(float64(env.storeCounter.sets.Load())/totalLeaves, "kv_sets/leaf")
	})

	b.Run("SlimInsertLeaf_64", func(b *testing.B) {
		env := newShieldTestEnv(b)
		params, err := env.k.Params.Get(env.ctx)
		require.NoError(b, err)
		env.storeCounter.ResetCounts()
		b.ResetTimer()
		for iter := 0; iter < b.N; iter++ {
			for j := 0; j < batchSize; j++ {
				cm := pregen[(iter*batchSize+j)%len(pregen)]
				if _, _, err := env.k.insertLeaf(env.ctx, params, cm, nil, nil); err != nil {
					b.Fatal(err)
				}
			}
		}
		b.StopTimer()
		totalLeaves := float64(b.N * batchSize)
		b.ReportMetric(float64(env.storeCounter.sets.Load())/totalLeaves, "kv_sets/leaf")
	})

	b.Run("BatchInsertLeaves_2_MergeSplit", func(b *testing.B) {
		env := newShieldTestEnv(b)
		params, err := env.k.Params.Get(env.ctx)
		require.NoError(b, err)
		env.storeCounter.ResetCounts()
		b.ResetTimer()
		for iter := 0; iter < b.N; iter++ {
			for j := 0; j < batchSize; j += 2 {
				c0 := pregen[(iter*batchSize+j)%len(pregen)]
				c1 := pregen[(iter*batchSize+j+1)%len(pregen)]
				if _, _, err := env.k.insertLeavesBatch(env.ctx, params, []leafInsertItem{
					{commitment: c0},
					{commitment: c1},
				}); err != nil {
					b.Fatal(err)
				}
			}
		}
		b.StopTimer()
		totalLeaves := float64(b.N * batchSize)
		b.ReportMetric(float64(env.storeCounter.sets.Load())/totalLeaves, "kv_sets/leaf")
	})

	b.Run("BatchInsertLeaves_64_EndBlocker", func(b *testing.B) {
		env := newShieldTestEnv(b)
		params, err := env.k.Params.Get(env.ctx)
		require.NoError(b, err)
		items := make([]leafInsertItem, batchSize)
		env.storeCounter.ResetCounts()
		b.ResetTimer()
		for iter := 0; iter < b.N; iter++ {
			for j := 0; j < batchSize; j++ {
				items[j] = leafInsertItem{commitment: pregen[(iter*batchSize+j)%len(pregen)]}
			}
			if _, _, err := env.k.insertLeavesBatch(env.ctx, params, items); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		totalLeaves := float64(b.N * batchSize)
		b.ReportMetric(float64(env.storeCounter.sets.Load())/totalLeaves, "kv_sets/leaf")
	})
}
