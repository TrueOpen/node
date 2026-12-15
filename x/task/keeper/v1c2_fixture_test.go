package keeper

import (
	"context"
	"fmt"
	"sort"

	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// ---- C2 Hub stand-in ---------------------------------------------------------

// v1C2HubState is the Hub state C2 moves: service bonds held in the bond
// module account, the security fund ledger, pause reasons and tombstones.
type v1C2HubState struct {
	bonds        map[string]uint64
	securityFund uint64
	pauses       map[string]uint32
	tombstoned   map[string]bool
	replays      map[string]bool
	penalties    []hubtypes.V1WorkerPenaltyRequest
	unbonding    uint64
	serviceFlags bool
	// deletedSummaries counts the penalty summaries Task had removed.
	deletedSummaries int
}

func newV1C2HubState() *v1C2HubState {
	return &v1C2HubState{
		bonds: map[string]uint64{}, pauses: map[string]uint32{}, tombstoned: map[string]bool{}, replays: map[string]bool{},
		unbonding: 1_000_000_000, serviceFlags: true,
	}
}

func (s v1HubStub) ApplyV1WorkerPenalty(ctx context.Context, req hubtypes.V1WorkerPenaltyRequest) (hubtypes.V1WorkerPenaltyResult, error) {
	c := s.st.c2
	if c.replays[string(req.SourceID)] {
		return hubtypes.V1WorkerPenaltyResult{Replayed: true}, nil
	}
	c.replays[string(req.SourceID)] = true
	c.penalties = append(c.penalties, req)
	applied := min(req.Requested, c.bonds[req.OperatorAddress])
	coins := func(amount uint64) sdk.Coins {
		return sdk.NewCoins(sdk.NewCoin(v1TestDenom, sdkmath.NewIntFromUint64(amount)))
	}
	if applied > 0 {
		if err := s.bank.SendCoinsFromModuleToModule(ctx, hubtypes.ServiceBondModuleName, hubtypes.SecurityFundModuleName, coins(applied)); err != nil {
			return hubtypes.V1WorkerPenaltyResult{}, err
		}
		c.bonds[req.OperatorAddress] -= applied
	}
	result := hubtypes.V1WorkerPenaltyResult{Applied: applied, PayoutsPaid: make([]uint64, len(req.Payouts))}
	remaining := applied
	for index, payout := range req.Payouts {
		take := min(remaining, payout.Amount)
		if take == 0 {
			continue
		}
		if payout.ToAuditPool {
			if err := s.bank.SendCoinsFromModuleToModule(ctx, hubtypes.SecurityFundModuleName, types.AuditPoolModuleName, coins(take)); err != nil {
				return hubtypes.V1WorkerPenaltyResult{}, err
			}
			result.ToAuditPool += take
		} else {
			if err := s.bank.SendCoinsFromModuleToModule(ctx, hubtypes.SecurityFundModuleName, hubtypes.RewardsModuleName, coins(take)); err != nil {
				return hubtypes.V1WorkerPenaltyResult{}, err
			}
			s.st.earnings[payout.Beneficiary] += take
		}
		result.PayoutsPaid[index] = take
		remaining -= take
	}
	c.securityFund += remaining
	result.ToSecurityFund = remaining
	return result, nil
}

func (s v1HubStub) DeleteV1PenaltySummary(_ context.Context, sourceID []byte) error {
	delete(s.st.c2.replays, string(sourceID))
	s.st.c2.deletedSummaries++
	return nil
}

func (s v1HubStub) V1BondSlashBase(_ context.Context, operator string) (uint64, error) {
	return s.st.c2.bonds[operator], nil
}

func (s v1HubStub) SetV1Tombstone(_ context.Context, operator string, _ uint64) error {
	s.st.c2.tombstoned[operator] = true
	return nil
}

func (s v1HubStub) CreditSecurityFund(_ context.Context, amount uint64) error {
	s.st.c2.securityFund += amount
	return nil
}

func (s v1HubStub) V1ServiceFacts(context.Context) (uint64, bool, bool, bool, error) {
	c := s.st.c2
	return c.unbonding, c.serviceFlags, c.serviceFlags, c.serviceFlags, nil
}

// ValidateV1AuditMaterialSupport: the stub Hub registers no media-input
// profile, so every flag is accepted.
func (s v1HubStub) ValidateV1AuditMaterialSupport(context.Context, hubtypes.ModelAuditConfigState) error {
	return nil
}

func (s v1HubStub) V1ModelAuditConfigs(context.Context) ([]hubtypes.ModelAuditConfigState, error) {
	keys := make([]string, 0, len(s.st.configs))
	for key := range s.st.configs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]hubtypes.ModelAuditConfigState, 0, len(keys))
	for _, key := range keys {
		out = append(out, s.st.configs[key])
	}
	return out, nil
}

func (s v1HubStub) SetWorkerDispatchPause(_ context.Context, operator string, reason uint32, paused bool) (uint32, bool, error) {
	if reason == 0 || reason&^hubtypes.WorkerPauseReasonsMask != 0 {
		return 0, false, fmt.Errorf("unknown dispatch pause reason")
	}
	before := s.st.c2.pauses[operator]
	after := before &^ reason
	if paused {
		after = before | reason
	}
	s.st.c2.pauses[operator] = after
	return after, after != before, nil
}

// bond gives the operator a service bond held in the bond module account.
func (f *v1Fixture) bond(operator string, amount uint64) {
	f.st.c2.bonds[operator] += amount
	f.bank.fund(hubtypes.ServiceBondModuleName, int64(amount))
	f.total += int64(amount)
}

// securityFundConserved checks the security fund ledger against its account.
func (f *v1Fixture) securityFundBalance() int64 {
	return f.bank.module(hubtypes.SecurityFundModuleName)
}

var _ = shared.NewAmount
