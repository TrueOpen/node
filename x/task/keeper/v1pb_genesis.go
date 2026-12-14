package keeper

import (
	"context"
	"fmt"

	"cosmossdk.io/collections"

	"github.com/TrueOpen/node/x/task/types"
)

// exportV1PBGenesis exports the package B rows into v1_wiring (task genesis
// field 120). The due index of the declarations is rebuilt at import.
func (k Keeper) exportV1PBGenesis(ctx context.Context, genesis *types.GenesisState) error {
	out := types.V1WiringGenesisState{}
	if err := k.V1PB.DataUnavailable.Walk(ctx, nil, func(_ collections.Triple[types.Hash32Key, types.AddrKey, uint32], v types.V1DataUnavailableReportState) (bool, error) {
		out.DataUnavailableReports = append(out.DataUnavailableReports, v)
		return false, nil
	}); err != nil {
		return err
	}
	rows, _, err := k.v1Declarations(ctx)
	if err != nil {
		return err
	}
	out.ManualOutageDeclarations = rows
	if err := k.V1PB.HolderStats.Walk(ctx, nil, func(_ types.AddrKey, v types.V1HolderDisputeStatsState) (bool, error) {
		out.HolderDisputeStats = append(out.HolderDisputeStats, v)
		return false, nil
	}); err != nil {
		return err
	}
	if len(out.DataUnavailableReports) == 0 && len(out.ManualOutageDeclarations) == 0 && len(out.HolderDisputeStats) == 0 {
		return nil
	}
	genesis.V1Wiring = &out
	return nil
}

// initV1PBGenesis imports the package B rows. It runs after the C1 clock and
// audit records are in: a report must belong to a sampled audit without a
// conclusion, and the clock's manual outage must be the aggregate of the
// declaration rows. A clock with a manual outage and no rows (exported before
// the rows existed) gets an x/gov row with the same expiry.
func (k Keeper) initV1PBGenesis(ctx context.Context, genesis types.GenesisState) error {
	in := genesis.V1Wiring
	if in == nil {
		in = &types.V1WiringGenesisState{}
	}
	if err := types.ValidateV1WiringGenesis(*in); err != nil {
		return err
	}
	for _, report := range in.DataUnavailableReports {
		taskKey := types.NewTaskKey(report.TaskId)
		meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
		if err != nil || !meta.Sampled || meta.Conclusion != types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED {
			return fmt.Errorf("material report of task %X has no open V1 audit", report.TaskId)
		}
		if err := k.v1SetDataUnavailableReport(ctx, report); err != nil {
			return err
		}
	}
	for _, stats := range in.HolderDisputeStats {
		key, err := k.sessionAddressToStore("holder_builder", stats.HolderBuilder)
		if err != nil {
			return err
		}
		if err := k.V1PB.HolderStats.Set(ctx, key, stats); err != nil {
			return err
		}
	}
	for _, row := range in.ManualOutageDeclarations {
		key, err := k.sessionAddressToStore("declarer", row.Declarer)
		if err != nil {
			return err
		}
		if err := k.V1PB.OutageDecl.Set(ctx, key, row); err != nil {
			return err
		}
		if err := k.V1PB.OutageDeclDue.Set(ctx, collections.Join(row.ExpiresHeight, key)); err != nil {
			return err
		}
	}
	clock, found, err := k.v1Clock(ctx)
	if err != nil {
		return err
	}
	if len(in.ManualOutageDeclarations) == 0 {
		if !found || !clock.ManualOutageActive {
			return nil
		}
		// The expiry is checked against the first block, which the import
		// does not know: height 0 keeps any expiry.
		if err := k.v1AdoptUndeclaredManualOutage(ctx, &clock, 0); err != nil {
			return err
		}
		return nil
	}
	active, expires := types.V1ManualOutageAggregate(in.ManualOutageDeclarations)
	if !found || clock.ManualOutageActive != active || clock.ManualOutageExpiresHeight != expires {
		return fmt.Errorf("outage_pause_clock manual outage disagrees with its declaration rows")
	}
	return nil
}
