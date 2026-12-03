package keeper

import (
	"bytes"
	"context"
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
