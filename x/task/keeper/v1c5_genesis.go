package keeper

import (
	"context"

	"cosmossdk.io/collections"

	"github.com/TrueOpen/node/x/task/types"
)

// exportV1C5Genesis exports the C5 rows into v1_consequences.v1_probe. The
// hold due index and the refusal ledger prune schedule are rebuilt at import.
func (k Keeper) exportV1C5Genesis(ctx context.Context, genesis *types.GenesisState) error {
	out := types.V1ProbeGenesisState{}
	if err := k.V1C5.ProbeRefusal.Walk(ctx, nil, func(_ types.AddrKey, v types.MinerProbeRefusalState) (bool, error) {
		out.MinerProbeRefusals = append(out.MinerProbeRefusals, v)
		return false, nil
	}); err != nil {
		return err
	}
	if err := k.V1C5.ProbeRootHold.Walk(ctx, nil, func(_ uint64, v types.ProbeRootHoldState) (bool, error) {
		out.ProbeRootHolds = append(out.ProbeRootHolds, v)
		return false, nil
	}); err != nil {
		return err
	}
	floor, err := k.V1C5.RootRetentionFloor.Get(ctx)
	if err != nil && !errIsNotFound(err) {
		return err
	}
	out.ProbeRootRetentionFloor = floor
	if len(out.MinerProbeRefusals) == 0 && len(out.ProbeRootHolds) == 0 && out.ProbeRootRetentionFloor == 0 {
		return nil
	}
	if genesis.V1Consequences == nil {
		seq, err := k.v1Seq(ctx)
		if err != nil {
			return err
		}
		genesis.V1Consequences = &types.V1ConsequenceGenesisState{Seq: seq}
	}
	genesis.V1Consequences.V1Probe = &out
	return nil
}

// initV1C5Genesis imports the C5 rows and rebuilds their indexes.
func (k Keeper) initV1C5Genesis(ctx context.Context, genesis types.GenesisState) error {
	if genesis.V1Consequences == nil || genesis.V1Consequences.V1Probe == nil {
		return nil
	}
	in := genesis.V1Consequences.V1Probe
	if err := types.ValidateV1C5Genesis(*in); err != nil {
		return err
	}
	for _, ledger := range in.MinerProbeRefusals {
		key, err := k.v1WorkerKey(ledger.Worker)
		if err != nil {
			return err
		}
		if err := k.V1C5.ProbeRefusal.Set(ctx, key, ledger); err != nil {
			return err
		}
		for _, entry := range ledger.Entries {
			if err := k.v1ScheduleFaultLedgerPrune(ctx, key, entry.IssueHeight, genesis.Params.Verification.ProbeRefusalWindowBlocks); err != nil {
				return err
			}
		}
	}
	if in.ProbeRootRetentionFloor != 0 {
		if err := k.V1C5.RootRetentionFloor.Set(ctx, in.ProbeRootRetentionFloor); err != nil {
			return err
		}
	}
	for _, hold := range in.ProbeRootHolds {
		if err := k.V1C5.ProbeRootHold.Set(ctx, hold.Bucket, hold); err != nil {
			return err
		}
		if err := k.V1C5.ProbeRootHoldDue.Set(ctx, collections.Join(hold.HoldUntilHeight, hold.Bucket)); err != nil {
			return err
		}
	}
	return nil
}
