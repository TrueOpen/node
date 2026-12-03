package keeper_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

func TestMigrateDispatchWeightCarriesJailIntoPenalty(t *testing.T) {
	cases := []struct {
		name     string
		status   types.ServiceBondStatus
		jail     uint32
		wantTier uint32
	}{
		{"clean bond has no penalty", 0, 0, 0},
		{"first jail becomes tier one", types.ServiceBondStatusJailed, 1, 1},
		{"second jail becomes tier two", types.ServiceBondStatusJailed, 2, 2},
		{"tombstoned bond keeps its status only", types.ServiceBondStatusTombstoned, 2, 0},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, identity, _ := seedJailAdmissionLiabilityFixture(t, i)
			bond, err := f.keeper.GetServiceBondState(f.ctx, identity.Address)
			require.NoError(t, err)
			if tc.status != 0 {
				bond.Status = tc.status
			}
			bond.JailCount = tc.jail
			require.NoError(t, f.keeper.WriteServiceBondValue(f.ctx, types.NewServiceBondKey(identity.Address), bond))

			require.NoError(t, f.keeper.MigrateDispatchWeight(f.ctx))

			params, err := f.keeper.Params.Get(f.ctx)
			require.NoError(t, err)
			require.Equal(t, types.DefaultDispatchWeightParams(), params.DispatchWeight)
			for _, duty := range []shared.Duty{shared.Duty_DUTY_WORKER, shared.Duty_DUTY_VERIFIER} {
				state, err := f.keeper.PenaltyState.Get(f.ctx, types.NewPenaltyStateKey(identity.Address, duty))
				if tc.wantTier == 0 {
					require.Error(t, err)
					continue
				}
				require.NoError(t, err)
				require.Equal(t, tc.wantTier, state.JailTier)
				require.NoError(t, state.Validate())
			}
		})
	}
}

func TestMigrateDispatchWeightFreezesRuleOneOnActivatedSnapshots(t *testing.T) {
	cases := []struct {
		name      string
		published uint64
		rule      uint32
		wantRule  uint32
		wantFloor bool
	}{
		{"activated header without a rule gets rule one", 10, 0, types.WeightRuleVersionV1, true},
		{"unactivated header is left alone", 0, 0, 0, false},
		{"header with a rule is left alone", 10, types.WeightRuleVersionV1, types.WeightRuleVersionV1, false},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _, _ := seedJailAdmissionLiabilityFixture(t, 5+i)
			id := bytes.Repeat([]byte{byte(0x40 + i)}, 32)
			header := types.CandidatePoolSnapshotState{SnapshotId: id, PublishedHeight: tc.published, WeightRuleVersion: tc.rule}
			require.NoError(t, f.keeper.CandidatePoolSnapshot.Set(f.ctx, id, header))

			require.NoError(t, f.keeper.MigrateDispatchWeight(f.ctx))

			got, err := f.keeper.CandidatePoolSnapshot.Get(f.ctx, id)
			require.NoError(t, err)
			require.Equal(t, tc.wantRule, got.WeightRuleVersion)
			if tc.wantFloor {
				require.Equal(t, types.DefaultDispatchWeightParams().ScoreFloorPpm, got.ScoreFloorPpm)
			} else {
				require.Zero(t, got.ScoreFloorPpm)
			}
		})
	}
}
