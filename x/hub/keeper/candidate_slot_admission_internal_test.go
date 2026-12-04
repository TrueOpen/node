package keeper

import (
	"bytes"
	"context"
	"strings"
	"testing"

	storetypes "cosmossdk.io/store/types"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	"github.com/cosmos/cosmos-sdk/runtime"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
)

// unusedAuth and unusedBank satisfy the constructor; the slot indexes never
// call them.
type unusedAuth struct{ types.AuthKeeper }
type unusedBank struct{ types.BankKeeper }

// slotIndexKeeper is a keeper over an empty store, enough for the slot
// admission indexes, which read no other module.
func slotIndexKeeper(t *testing.T) (context.Context, Keeper) {
	t.Helper()
	storeKey := storetypes.NewKVStoreKey(types.StoreKey)
	transientKey := storetypes.NewTransientStoreKey("transient_slot_test")
	ctx := testutil.DefaultContextWithDB(t, storeKey, transientKey).Ctx
	k := NewKeeper(runtime.NewKVStoreService(storeKey), runtime.NewTransientStoreService(transientKey),
		moduletestutil.MakeTestEncodingConfig().Codec, addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()),
		authtypes.NewModuleAddress(types.GovModuleName), unusedAuth{}, unusedBank{})
	return ctx, k
}

func slotOperator(fill byte) string {
	return sdk.AccAddress(bytes.Repeat([]byte{fill}, 20)).String()
}

func TestCandidateSlotVictim(t *testing.T) {
	type holder struct {
		fill byte
		bond uint64
	}
	cases := []struct {
		name     string
		holders  []holder
		newcomer uint64
		victim   byte // zero = none
	}{
		{"no holders", nil, 100, 0},
		{"last allocated unbonded goes first", []holder{{1, 0}, {2, 50}, {3, 0}}, 100, 3},
		{"lowest bond below the newcomer", []holder{{1, 70}, {2, 50}, {3, 90}}, 60, 2},
		{"equal bond is not displaced", []holder{{1, 60}, {2, 80}}, 60, 0},
		{"unbonded holder goes even for a small bond", []holder{{1, 500}, {2, 0}}, 1, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, k := slotIndexKeeper(t)
			for _, h := range tc.holders {
				require.NoError(t, k.indexSlotHolder(ctx, slotOperator(h.fill), h.bond))
			}
			victim, found, err := k.candidateSlotVictim(ctx, tc.newcomer)
			require.NoError(t, err)
			require.Equal(t, tc.victim != 0, found)
			if found {
				require.Equal(t, slotOperator(tc.victim), victim)
			}
		})
	}
}

func TestSlotHolderIndexTracksClassAndCount(t *testing.T) {
	ctx, k := slotIndexKeeper(t)
	a, b := slotOperator(1), slotOperator(2)
	require.NoError(t, k.indexSlotHolder(ctx, a, 0))
	require.NoError(t, k.indexSlotHolder(ctx, b, 0))
	count, err := k.unstakedSlotCount(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(2), count)

	// A holder that gains a bond leaves the unbonded class.
	require.NoError(t, k.unindexSlotHolder(ctx, a, 0))
	require.NoError(t, k.indexSlotHolder(ctx, a, 40))
	count, err = k.unstakedSlotCount(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), count)
	victim, _, err := k.candidateSlotVictim(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, b, victim)

	// Removing an unbonded holder twice is an error, not a silent underflow.
	require.NoError(t, k.unindexSlotHolder(ctx, b, 0))
	require.Error(t, k.unindexSlotHolder(ctx, b, 0))
}

func TestCandidateSlotWaitlistOrder(t *testing.T) {
	type step struct {
		fill byte
		bond uint64
		// rekey moves an already waiting node to a new bond.
		rekey bool
	}
	cases := []struct {
		name  string
		steps []step
		order []byte
	}{
		{"bonded by bond, then unbonded by arrival", []step{{1, 0, false}, {2, 30, false}, {3, 0, false}, {4, 90, false}}, []byte{4, 2, 1, 3}},
		{"a repeated enqueue keeps the place", []step{{1, 0, false}, {2, 0, false}, {1, 0, false}}, []byte{1, 2}},
		{"a bond moves an unbonded waiter up", []step{{1, 0, false}, {2, 10, false}, {1, 50, true}}, []byte{1, 2}},
		{"losing the bond sends a waiter to the back", []step{{1, 50, false}, {2, 0, false}, {1, 0, true}}, []byte{2, 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, k := slotIndexKeeper(t)
			for _, s := range tc.steps {
				if s.rekey {
					require.NoError(t, k.rekeyCandidateSlotWaiter(ctx, slotOperator(s.fill), s.bond))
					continue
				}
				require.NoError(t, k.enqueueCandidateSlot(ctx, slotOperator(s.fill), s.bond, 1, types.CandidateSlotWaitReason_CANDIDATE_SLOT_WAIT_REASON_NO_FREE_SLOT))
			}
			iter, err := k.CandidateSlotWaitlist.Iterate(ctx, nil)
			require.NoError(t, err)
			defer iter.Close()
			var got []string
			for ; iter.Valid(); iter.Next() {
				entry, err := iter.Value()
				require.NoError(t, err)
				got = append(got, entry.OperatorAddress)
				byOperator, waiting, err := k.waitlistEntry(ctx, entry.OperatorAddress)
				require.NoError(t, err)
				require.True(t, waiting)
				require.Equal(t, entry, byOperator)
			}
			want := make([]string, len(tc.order))
			for i, fill := range tc.order {
				want[i] = slotOperator(fill)
			}
			require.Equal(t, want, got)
		})
	}
}

// A holder whose bond is slashed to zero counts as a holder without a bond.
// With stakeless admission, when those already fill their share it is replaced
// (reason BOND_LOST): its slot retires and it waits. Below the share, or
// without stakeless admission, it keeps its slot.
func TestHolderSlashedToZeroGivesUpItsSlotOverTheShare(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stakeless bool
		unbonded  int // other unbonded holders already allocated
		evicted   bool
	}{
		{"share already full", true, 1, true},
		{"share not full", true, 0, false},
		{"stakeless admission off", false, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, k := slotIndexKeeper(t)
			ctx = sdk.UnwrapSDKContext(ctx).WithBlockHeight(50)
			params := types.DefaultHubParams()
			params.CandidatePool.CandidateSlotHardCapacity = 4
			params.DispatchWeight.UnstakedSlotSharePpm = 250_000 // one unbonded holder
			if tc.stakeless {
				params.DispatchWeight.WeightRuleVersion = types.WeightRuleVersionV2
				params.DispatchWeight.StakelessAdmission = true
			}
			require.NoError(t, k.Params.Set(ctx, params))
			hold := func(slot uint32, operator string, bond uint64) {
				require.NoError(t, k.WriteServiceBondValue(ctx, operator, types.ServiceBondState{
					OperatorAddress: operator, Status: types.ServiceBondStatusActive,
					ActiveBond: bond, EffectiveActiveBond: bond, BondVersion: 1,
				}))
				require.NoError(t, k.WriteCandidateSlotCurrent(ctx, slot, types.CandidateSlotCurrentState{
					SchemaVersion: 1, Slot: slot, SlotVersion: 1, OperatorAddress: operator, Status: candidateSlotAllocated,
				}))
				require.NoError(t, k.WriteOperatorCandidateSlot(ctx, operator, types.OperatorCandidateSlotState{OperatorAddress: operator, Slot: slot, SlotVersion: 1}))
				// A snapshot still references the binding, so a retired slot
				// stays RETIRING here.
				require.NoError(t, k.WriteCandidateSlotBinding(ctx, types.NewCandidateSlotBindingKey(slot, 1), types.CandidateSlotBindingState{
					Slot: slot, SlotVersion: 1, OperatorAddress: operator, SnapshotRefCount: 1, BindingHash: bytes.Repeat([]byte{byte(slot + 1)}, 32),
				}))
				require.NoError(t, k.indexSlotHolder(ctx, operator, bond))
			}
			for i := 0; i < tc.unbonded; i++ {
				hold(uint32(i), slotOperator(byte(0x10+i)), 0)
			}
			holder := slotOperator(0x20)
			hold(2, holder, 100)

			bond, err := k.GetServiceBondState(ctx, holder)
			require.NoError(t, err)
			bond.ActiveBond, bond.EffectiveActiveBond = 0, 0
			require.NoError(t, k.WriteServiceBondValue(ctx, holder, bond))

			current, err := k.ReadCandidateSlotCurrent(ctx, 2)
			require.NoError(t, err)
			_, waiting, err := k.waitlistEntry(ctx, holder)
			require.NoError(t, err)
			count, err := k.unstakedSlotCount(ctx)
			require.NoError(t, err)
			bondLost := false
			for _, event := range sdk.UnwrapSDKContext(ctx).EventManager().Events() {
				for _, attribute := range event.Attributes {
					bondLost = bondLost || strings.Contains(attribute.Value, "CANDIDATE_SLOT_EVICT_REASON_BOND_LOST")
				}
			}
			require.Equal(t, tc.evicted, bondLost, "the eviction names its reason")
			if tc.evicted {
				require.NotEqual(t, candidateSlotAllocated, current.Status, "the slot retires")
				require.True(t, waiting, "the holder waits")
				require.Equal(t, uint64(tc.unbonded), count, "the share stays within its cap")
				return
			}
			require.Equal(t, candidateSlotAllocated, current.Status)
			require.False(t, waiting)
			require.Equal(t, uint64(tc.unbonded+1), count)
		})
	}
}

// The idle-holder scan resumes where the previous block stopped and wraps to
// the oldest allocation, so every unbonded holder is checked in turn however
// many early holders stay active.
func TestIdleHolderScanTakesEveryHolderInTurn(t *testing.T) {
	ctx, k := slotIndexKeeper(t)
	holders, err := k.nextIdleScanHolders(ctx, 2)
	require.NoError(t, err)
	require.Empty(t, holders, "no holder, nothing to scan")
	var operators []string
	for i := byte(0); i < 5; i++ {
		operators = append(operators, slotOperator(0x30+i))
		require.NoError(t, k.indexSlotHolder(ctx, operators[i], 0))
	}
	for _, want := range [][]string{
		{operators[0], operators[1]},
		{operators[2], operators[3]},
		{operators[4], operators[0]},
		{operators[1], operators[2]},
	} {
		holders, err := k.nextIdleScanHolders(ctx, 2)
		require.NoError(t, err)
		require.Equal(t, want, holders)
	}
	// A holder that left is skipped; the turn moves on.
	require.NoError(t, k.unindexSlotHolder(ctx, operators[3], 0))
	holders, err = k.nextIdleScanHolders(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, []string{operators[4], operators[0]}, holders)
}
