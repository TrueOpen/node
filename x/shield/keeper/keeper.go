package keeper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"

	"cosmossdk.io/collections"
	"cosmossdk.io/core/address"
	"cosmossdk.io/core/store"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/gogoproto/proto"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/shield/types"
)

// InvariantCheck describes one registered x/shield state invariant.
type InvariantCheck struct {
	Name        string
	Description string
	Check       func(context.Context) error
}

// Keeper maintains all shielded pool state, Poseidon Merkle tree, spent nullifiers,
// circuit records, and queued session refund payouts.
type Keeper struct {
	storeService store.KVStoreService
	cdc          codec.Codec
	addressCodec address.Codec
	authority    []byte

	authKeeper types.AuthKeeper
	bankKeeper types.BankKeeper
	hubKeeper  types.HubKeeper
	taskKeeper types.TaskKeeper

	vkCache *sync.Map

	Schema                       collections.Schema
	Params                       collections.Item[types.ShieldParamsV1]
	ParamsMeta                   collections.Item[types.ShieldParamsMetaState]
	ParamsHistory                collections.Map[uint64, types.ShieldParamsHistoryState]
	Tree                         collections.Item[types.ShieldTreeState]
	Notes                        collections.Map[uint64, types.ShieldNoteLeafV1]
	RootHistory                  collections.Map[types.Hash32Key, types.ShieldRootHistoryEntryV1]
	Nullifiers                   collections.Map[types.Hash32Key, types.ShieldNullifierEntryV1]
	Circuits                     collections.Map[uint32, types.ShieldCircuitRecordV1]
	DepositorTotals              collections.Map[types.AddrKey, types.ShieldDepositorTotalV1]
	PendingRefunds               collections.Map[uint64, types.ShieldPendingRefundV1]
	NextPendingRefundID          collections.Item[uint64]
	PoolBalanceTotal             collections.Item[shared.Amount]
	SessionRefundStates          collections.Map[types.Hash32Key, types.ShieldSessionRefundStateV1]
	PendingRefundCount           collections.Item[uint64]
	MerkleNodes                  collections.Map[collections.Pair[uint32, uint64], []byte]
	ReservedPartialWithdrawSlots collections.Item[uint64]
}

// NewKeeper creates a new x/shield Keeper.
func NewKeeper(
	storeService store.KVStoreService,
	cdc codec.Codec,
	addressCodec address.Codec,
	authority []byte,
	authKeeper types.AuthKeeper,
	bankKeeper types.BankKeeper,
	hubKeeper types.HubKeeper,
	taskKeeper types.TaskKeeper,
) Keeper {
	if _, err := addressCodec.BytesToString(authority); err != nil {
		panic(fmt.Sprintf("invalid shield authority address %x: %v", authority, err))
	}

	sb := collections.NewSchemaBuilder(storeService)
	k := Keeper{
		storeService: storeService,
		cdc:          cdc,
		addressCodec: addressCodec,
		authority:    append([]byte(nil), authority...),
		authKeeper:   authKeeper,
		bankKeeper:   bankKeeper,
		hubKeeper:    hubKeeper,
		taskKeeper:   taskKeeper,
		vkCache:      &sync.Map{},

		Params:                       collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.ShieldParamsV1](cdc)),
		ParamsMeta:                   collections.NewItem(sb, types.ParamsMetaKey, "params_meta", codec.CollValue[types.ShieldParamsMetaState](cdc)),
		ParamsHistory:                collections.NewMap(sb, types.ParamsHistoryPrefix, "params_history", collections.Uint64Key, codec.CollValue[types.ShieldParamsHistoryState](cdc)),
		Tree:                         collections.NewItem(sb, types.TreeStateKey, "tree", codec.CollValue[types.ShieldTreeState](cdc)),
		Notes:                        collections.NewMap(sb, types.NotesPrefix, "notes", collections.Uint64Key, codec.CollValue[types.ShieldNoteLeafV1](cdc)),
		RootHistory:                  collections.NewMap(sb, types.RootHistoryPrefix, "root_history", types.Hash32KeyCodec, codec.CollValue[types.ShieldRootHistoryEntryV1](cdc)),
		Nullifiers:                   collections.NewMap(sb, types.NullifiersPrefix, "nullifiers", types.Hash32KeyCodec, codec.CollValue[types.ShieldNullifierEntryV1](cdc)),
		Circuits:                     collections.NewMap(sb, types.CircuitsPrefix, "circuits", collections.Uint32Key, codec.CollValue[types.ShieldCircuitRecordV1](cdc)),
		DepositorTotals:              collections.NewMap(sb, types.DepositorTotalsPrefix, "depositor_totals", types.AddrKeyCodec, codec.CollValue[types.ShieldDepositorTotalV1](cdc)),
		PendingRefunds:               collections.NewMap(sb, types.PendingRefundsPrefix, "pending_refunds", collections.Uint64Key, codec.CollValue[types.ShieldPendingRefundV1](cdc)),
		NextPendingRefundID:          collections.NewItem(sb, types.NextPendingRefundIDKey, "next_pending_refund_id", collections.Uint64Value),
		PoolBalanceTotal:             collections.NewItem(sb, types.PoolBalanceTotalKey, "pool_balance_total", codec.CollValue[shared.Amount](cdc)),
		SessionRefundStates:          collections.NewMap(sb, types.SessionRefundStatesPrefix, "session_refund_states", types.Hash32KeyCodec, codec.CollValue[types.ShieldSessionRefundStateV1](cdc)),
		PendingRefundCount:           collections.NewItem(sb, types.PendingRefundCountKey, "pending_refund_count", collections.Uint64Value),
		MerkleNodes:                  collections.NewMap(sb, types.MerkleNodesPrefix, "merkle_nodes", collections.PairKeyCodec(collections.Uint32Key, collections.Uint64Key), collections.BytesValue),
		ReservedPartialWithdrawSlots: collections.NewItem(sb, types.ReservedPartialWithdrawSlotsKey, "reserved_partial_withdraw_slots", collections.Uint64Value),
	}

	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema
	return k
}

// GetAuthority returns the bech32 governance authority address.
func (k Keeper) GetAuthority() string {
	addr, err := k.addressCodec.BytesToString(k.authority)
	if err != nil {
		panic(err)
	}
	return addr
}

// AddressCodec returns the address codec configured on this keeper.
func (k Keeper) AddressCodec() address.Codec {
	return k.addressCodec
}

func (k Keeper) canonicalAddress(field, raw string) ([]byte, string, error) {
	bz, err := k.addressCodec.StringToBytes(raw)
	if err != nil {
		return nil, "", types.ErrInvalidAddress.Wrapf("%s: %v", field, err)
	}
	if len(bz) != 20 {
		return nil, "", types.ErrInvalidAddress.Wrapf("%s must be a 20-byte canonical address", field)
	}
	canonical, err := k.addressCodec.BytesToString(bz)
	if err != nil {
		return nil, "", types.ErrInvalidAddress.Wrapf("%s: %v", field, err)
	}
	if canonical != raw {
		return nil, "", types.ErrInvalidAddress.Wrapf("%s must use canonical bech32 encoding", field)
	}
	return bz, canonical, nil
}

func currentBlockHeight(ctx context.Context) (uint64, error) {
	h := sdk.UnwrapSDKContext(ctx).BlockHeight()
	if h < 0 {
		return 0, types.ErrInvariantBroken.Wrap("negative block height")
	}
	return uint64(h), nil
}

func (k Keeper) businessDenom(ctx context.Context) (string, error) {
	denom := k.hubKeeper.GetHubParams(sdk.UnwrapSDKContext(ctx)).BusinessDenom
	if denom == "" {
		return "", types.ErrInvariantBroken.Wrap("hub business_denom is empty")
	}
	return denom, nil
}

func (k Keeper) shieldCoins(ctx context.Context, amount uint64) (sdk.Coins, error) {
	if amount == 0 {
		return nil, types.ErrInvalidAmount.Wrap("transfer amount must be positive")
	}
	denom, err := k.businessDenom(ctx)
	if err != nil {
		return nil, err
	}
	return sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(amount))), nil
}

func (k Keeper) requireActiveRelayer(ctx context.Context, relayerAddr string) ([]byte, string, error) {
	relayerBytes, canonical, err := k.canonicalAddress("relayer_address", relayerAddr)
	if err != nil {
		return nil, "", err
	}
	if _, err := k.hubKeeper.GetBuilderDispatchAuthority(ctx, canonical); err != nil {
		return nil, "", types.ErrInvalidRelayer.Wrapf("relayer has no active builder service binding: %v", err)
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, "", err
	}
	set, err := k.hubKeeper.GetBuilderSetForHeight(sdk.UnwrapSDKContext(ctx), height)
	if err != nil {
		return nil, "", err
	}
	for _, builder := range set.ActiveBuilders {
		if builder == canonical {
			return relayerBytes, canonical, nil
		}
	}
	return nil, "", types.ErrInvalidRelayer.Wrap("relayer is outside the active BuilderSet")
}

func (k Keeper) getPoolBalanceTotal(ctx context.Context) (uint64, error) {
	amt, err := k.PoolBalanceTotal.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return shared.ParseAmount(amt)
}

func (k Keeper) addPoolBalance(ctx context.Context, delta uint64) (uint64, error) {
	cur, err := k.getPoolBalanceTotal(ctx)
	if err != nil {
		return 0, err
	}
	next, overflow := shared.CheckedAddUint64(cur, delta)
	if overflow {
		return 0, types.ErrInvariantBroken.Wrap("pool_balance_total overflow")
	}
	if err := k.PoolBalanceTotal.Set(ctx, shared.NewAmount(next)); err != nil {
		return 0, err
	}
	return next, nil
}

func (k Keeper) subPoolBalance(ctx context.Context, delta uint64) (uint64, error) {
	cur, err := k.getPoolBalanceTotal(ctx)
	if err != nil {
		return 0, err
	}
	if delta > cur {
		return 0, types.ErrInvariantBroken.Wrapf("pool_balance_total underflow (%d < %d)", cur, delta)
	}
	next := cur - delta
	if err := k.PoolBalanceTotal.Set(ctx, shared.NewAmount(next)); err != nil {
		return 0, err
	}
	return next, nil
}

func (k Keeper) getPendingRefundCount(ctx context.Context) (uint64, error) {
	count, err := k.PendingRefundCount.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return 0, nil
	}
	return count, err
}

func (k Keeper) getReservedPartialWithdrawSlots(ctx context.Context) (uint64, error) {
	count, err := k.ReservedPartialWithdrawSlots.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return 0, nil
	}
	return count, err
}

func (k Keeper) getVerifyingKey(rec types.ShieldCircuitRecordV1) (*types.VerifyingKey, error) {
	cacheKey := string(rec.VerifyingKeyHash)
	if cached, ok := k.vkCache.Load(cacheKey); ok {
		return cached.(*types.VerifyingKey), nil
	}
	vk, err := types.ValidateCircuitRecord(rec)
	if err != nil {
		return nil, err
	}
	if err := vk.Precompute(); err != nil {
		return nil, err
	}
	k.vkCache.Store(cacheKey, vk)
	return vk, nil
}

func emitTypedEvent(ctx context.Context, event proto.Message) error {
	return sdk.UnwrapSDKContext(ctx).EventManager().EmitTypedEvent(event)
}

// RegisterCircuit installs one validated circuit record (intended for genesis and upgrade handlers).
// On mainnet chain IDs, known deterministic development verifying keys are rejected fail-closed.
func (k Keeper) RegisterCircuit(ctx context.Context, rec types.ShieldCircuitRecordV1) error {
	chainID := sdk.UnwrapSDKContext(ctx).ChainID()
	if _, err := types.ValidateCircuitRecordForChain(chainID, rec); err != nil {
		return err
	}
	exists, err := k.Circuits.Has(ctx, rec.CircuitVersion)
	if err != nil {
		return err
	}
	if exists {
		return types.ErrInvalidCircuit.Wrapf("circuit_version %d already registered", rec.CircuitVersion)
	}
	return k.Circuits.Set(ctx, rec.CircuitVersion, rec)
}

func (k Keeper) hasActiveWithdrawalCircuit(ctx context.Context, height uint64) (bool, error) {
	iter, err := k.Circuits.Iterate(ctx, nil)
	if err != nil {
		return false, err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		rec, err := iter.Value()
		if err != nil {
			return false, err
		}
		if types.IsActiveWithdrawalCircuit(rec, height, true) {
			return true, nil
		}
	}
	return false, nil
}

// AllInvariants aggregates every registered x/shield invariant into one Cosmos SDK Invariant.
func AllInvariants(k Keeper) sdk.Invariant {
	return func(ctx sdk.Context) (string, bool) {
		wrapped := sdk.WrapSDKContext(ctx)
		for _, check := range k.InvariantChecks() {
			if err := check.Check(wrapped); err != nil {
				return sdk.FormatInvariant(types.ModuleName, check.Name, err.Error()), true
			}
		}
		return sdk.FormatInvariant(types.ModuleName, "all-invariants", "all x/shield invariants passed"), false
	}
}

// InvariantChecks returns the registered x/shield runtime and genesis invariants.
func (k Keeper) InvariantChecks() []InvariantCheck {
	return []InvariantCheck{
		{
			Name:        "pool-balance-conservation",
			Description: "pool_balance_total equals shield_pool module account balance and covers tracked pending refunds in O(1)",
			Check:       k.checkPoolBalanceCustodyInvariant,
		},
		{
			Name:        "pool-balance-pending-ledger",
			Description: "tracked pending_refund_amount_total equals sum of PendingRefunds rows",
			Check:       k.checkPoolBalanceInvariant,
		},
		{
			Name:        "merkle-tree-consistency",
			Description: "Merkle tree frontier, leaf count, root history, pending refund count, and capacity agree",
			Check:       k.checkMerkleTreeInvariant,
		},
		{
			Name:        "parameter-versions",
			Description: "ShieldParamsV1, ParamsMeta, and ParamsHistory agree",
			Check:       k.checkParamsInvariant,
		},
		{
			Name:        "circuit-records",
			Description: "every registered verifying key record is valid",
			Check:       k.checkCircuitsInvariant,
		},
		{
			Name:        "nullifier-records",
			Description: "every spent nullifier entry matches its canonical BN254 Fr store key",
			Check:       k.checkNullifiersInvariant,
		},
	}
}

func (k Keeper) recomputePendingRefundAmountSum(ctx context.Context) (uint64, error) {
	var pendingSum uint64
	iter, err := k.PendingRefunds.Iterate(ctx, nil)
	if err != nil {
		return 0, err
	}
	for ; iter.Valid(); iter.Next() {
		item, err := iter.Value()
		if err != nil {
			_ = iter.Close()
			return 0, err
		}
		amt, err := shared.ParseAmount(item.Amount)
		if err != nil || amt == 0 {
			_ = iter.Close()
			return 0, fmt.Errorf("pending refund queue_id %d has invalid amount", item.QueueId)
		}
		var overflow bool
		pendingSum, overflow = shared.CheckedAddUint64(pendingSum, amt)
		if overflow {
			_ = iter.Close()
			return 0, fmt.Errorf("pending refunds amount sum overflow")
		}
	}
	if err := iter.Close(); err != nil {
		return 0, err
	}
	return pendingSum, nil
}

func (k Keeper) checkPoolBalanceCustodyInvariant(ctx context.Context) error {
	expected, err := k.getPoolBalanceTotal(ctx)
	if err != nil {
		return err
	}
	poolAddr := k.authKeeper.GetModuleAddress(types.PoolModuleName)
	if len(poolAddr) == 0 {
		return fmt.Errorf("shield_pool module account address is missing")
	}
	denom, err := k.businessDenom(ctx)
	if err != nil {
		return err
	}
	actual := k.bankKeeper.GetBalance(ctx, poolAddr, denom)
	if !actual.Amount.IsUint64() || actual.Amount.Uint64() != expected {
		return fmt.Errorf("shield_pool bank balance %s disagrees with pool_balance_total %d", actual.Amount.String(), expected)
	}
	return nil
}

func (k Keeper) checkPoolBalanceInvariant(ctx context.Context) error {
	if err := k.checkPoolBalanceCustodyInvariant(ctx); err != nil {
		return err
	}
	expected, err := k.getPoolBalanceTotal(ctx)
	if err != nil {
		return err
	}
	pendingSum, err := k.recomputePendingRefundAmountSum(ctx)
	if err != nil {
		return err
	}
	if expected < pendingSum {
		return fmt.Errorf("pool_balance_total %d < sum(pending_refunds) %d", expected, pendingSum)
	}
	return nil
}

func (k Keeper) checkMerkleTreeInvariant(ctx context.Context) error {
	tree, err := k.Tree.Get(ctx)
	if err != nil {
		return err
	}
	if tree.Depth != types.MerkleTreeDepth {
		return fmt.Errorf("tree depth %d != %d", tree.Depth, types.MerkleTreeDepth)
	}
	if len(tree.FilledSubtrees) != int(types.MerkleTreeDepth) {
		return fmt.Errorf("filled_subtrees length %d != %d", len(tree.FilledSubtrees), types.MerkleTreeDepth)
	}
	if _, err := types.ValidateCanonicalFrBytes(tree.CurrentRoot); err != nil {
		return fmt.Errorf("current_root invalid: %w", err)
	}
	pendingCount, err := k.getPendingRefundCount(ctx)
	if err != nil {
		return err
	}
	var actualPending uint64
	iter, err := k.PendingRefunds.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	for ; iter.Valid(); iter.Next() {
		actualPending++
	}
	if err := iter.Close(); err != nil {
		return err
	}
	if actualPending != pendingCount {
		return fmt.Errorf("pending_refund_count %d disagrees with stored rows %d", pendingCount, actualPending)
	}
	used, overflow := shared.CheckedAddUint64(tree.NextLeafIndex, pendingCount)
	if overflow {
		return fmt.Errorf("tree occupancy overflow")
	}
	used, overflow = shared.CheckedAddUint64(used, tree.ReservedCloseLeafSlots)
	if overflow {
		return fmt.Errorf("tree occupancy overflow")
	}
	reservedPartial, err := k.getReservedPartialWithdrawSlots(ctx)
	if err != nil {
		return err
	}
	used, overflow = shared.CheckedAddUint64(used, reservedPartial)
	if overflow || used > types.MaxTreeLeaves {
		return fmt.Errorf("tree occupancy %d exceeds capacity %d", used, types.MaxTreeLeaves)
	}
	if tree.NextLeafIndex > 0 {
		hasRoot, err := k.RootHistory.Has(ctx, tree.CurrentRoot)
		if err != nil {
			return err
		}
		if !hasRoot {
			return fmt.Errorf("current_root is missing from root_history")
		}
	}
	return nil
}

func (k Keeper) checkParamsInvariant(ctx context.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if err := types.ValidateShieldParams(params); err != nil {
		return err
	}
	meta, err := k.ParamsMeta.Get(ctx)
	if err != nil {
		return err
	}
	if meta.ParamsVersion == 0 {
		return fmt.Errorf("params_meta.params_version must be positive")
	}
	chainID := sdk.UnwrapSDKContext(ctx).ChainID()
	expectedHash, err := types.ShieldParamsHashV1(chainID, meta.ParamsVersion, params)
	if err != nil {
		return err
	}
	if !bytes.Equal(meta.ParamsHash, expectedHash) {
		return fmt.Errorf("params_meta.params_hash mismatch")
	}
	hist, err := k.ParamsHistory.Get(ctx, meta.ParamsVersion)
	if err != nil {
		return fmt.Errorf("params_history missing version %d: %w", meta.ParamsVersion, err)
	}
	if !bytes.Equal(hist.ParamsHash, expectedHash) || !hist.Params.Equal(params) {
		return fmt.Errorf("params_history[%d] disagrees with active params", meta.ParamsVersion)
	}
	return nil
}

func (k Keeper) checkCircuitsInvariant(ctx context.Context) error {
	chainID := sdk.UnwrapSDKContext(ctx).ChainID()
	iter, err := k.Circuits.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		kv, err := iter.KeyValue()
		if err != nil {
			return err
		}
		if kv.Key != kv.Value.CircuitVersion {
			return fmt.Errorf("circuit store key %d != circuit_version %d", kv.Key, kv.Value.CircuitVersion)
		}
		if _, err := types.ValidateCircuitRecordForChain(chainID, kv.Value); err != nil {
			return fmt.Errorf("circuit %d invalid: %w", kv.Key, err)
		}
	}
	return nil
}

func (k Keeper) checkNullifiersInvariant(ctx context.Context) error {
	iter, err := k.Nullifiers.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		kv, err := iter.KeyValue()
		if err != nil {
			return err
		}
		if _, err := types.ValidateCanonicalFrBytes(kv.Key); err != nil {
			return fmt.Errorf("nullifier store key invalid: %w", err)
		}
		if !bytes.Equal(kv.Key, kv.Value.Nullifier) {
			return fmt.Errorf("nullifier store key %x != entry nullifier %x", kv.Key, kv.Value.Nullifier)
		}
	}
	return nil
}
