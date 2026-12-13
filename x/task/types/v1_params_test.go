package types

import (
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

func v1TestParams() TaskParamsV1 { return DefaultTaskParams().WithV1Recommended(2) }

// The recommended V1 body is valid, and switching it on changes no Default*:
// the default body stays a schema version 1 body with every V1 field unset.
func TestV1RecommendedParamsAreValidAndDefaultsAreUntouched(t *testing.T) {
	require.NoError(t, v1TestParams().Validate())
	defaults := DefaultTaskParams()
	require.Equal(t, TaskParamsSchemaVersion, defaults.SchemaVersion)
	require.True(t, defaults.v1FieldsUnset())
	require.False(t, defaults.Verification.V1ProtocolEnabled)
	require.Nil(t, defaults.Verification.DefaultFloorTierAmount)
	require.NoError(t, defaults.Validate())
	require.True(t, DefaultTaskParamsV2().v1FieldsUnset())

	recommended := v1TestParams().Verification
	require.Equal(t, uint64(300), recommended.MaxVrfWaitBlocks)
	require.Equal(t, uint32(2500), recommended.Tier2AuditRateBps)
	require.Equal(t, uint32(500), recommended.Tier3AuditRateBps)
	require.Equal(t, uint64(40), recommended.BuilderSilentOutageThresholdBlocks)
	require.Equal(t, uint64(15), recommended.BuilderHeartbeatIntervalBlocks)
	require.Equal(t, uint64(14_400), recommended.OutageExtensionMaxBlocks)
	require.Equal(t, uint32(200), recommended.AudioDurationHeaderToleranceBps)
	require.Equal(t, uint64(172_800), recommended.BillingAttestMaxHoldBlocks)
}

// A body below schema version 3 cannot frame a V1 field, so it must not carry one.
func TestV1FieldsRequireSchemaVersionThree(t *testing.T) {
	zero := shared.NewAmount(0)
	for name, mutate := range map[string]func(*TaskParamsV1){
		"switch":       func(p *TaskParamsV1) { p.Verification.V1ProtocolEnabled = true },
		"wait":         func(p *TaskParamsV1) { p.Verification.MaxVrfWaitBlocks = 300 },
		"tier3":        func(p *TaskParamsV1) { p.Verification.Tier3AuditRateBps = 500 },
		"zero amount":  func(p *TaskParamsV1) { p.Verification.AuditPoolTreasuryMinReserve = &zero },
		"heartbeat":    func(p *TaskParamsV1) { p.Verification.BuilderHeartbeatIntervalBlocks = 15 },
		"batch items":  func(p *TaskParamsV1) { p.Batch.MaxBatchReceiptItems = 1 },
		"arrears":      func(p *TaskParamsV1) { p.Cleanup.MaxArrearsPayoutsPerBlock = 8 },
		"fenwick":         func(p *TaskParamsV1) { p.Cleanup.MaxFenwickPruneNodesPerBlock = 32 },
		"billing hold":    func(p *TaskParamsV1) { p.Verification.BillingAttestMaxHoldBlocks = 1_000 },
		"audio tolerance": func(p *TaskParamsV1) { p.Verification.AudioDurationHeaderToleranceBps = 200 },
	} {
		for _, base := range []TaskParamsV1{DefaultTaskParams(), DefaultTaskParamsV2()} {
			mutate(&base)
			require.ErrorContains(t, base.Validate(), "require schema_version 3", "%s at schema %d", name, base.SchemaVersion)
		}
	}
	// A schema version 3 body with the switch off states its amounts and is
	// otherwise free of the ranges.
	off := v1TestParams()
	off.Verification.V1ProtocolEnabled = false
	off.Verification.MaxVrfWaitBlocks = 0
	require.NoError(t, off.Validate())
	off.Verification.DefaultFloorTierAmount = nil
	require.ErrorContains(t, off.Validate(), "default_floor_tier_amount is required")
}

func TestV1ParamRanges(t *testing.T) {
	amount := func(value uint64) *shared.Amount { a := shared.NewAmount(value); return &a }
	for _, tc := range []struct {
		name   string
		mutate func(*TaskParamsV1)
		want   string // empty: valid
	}{
		{"wait at its minimum", func(p *TaskParamsV1) { p.Verification.MaxVrfWaitBlocks = 10 }, ""},
		{"wait below", func(p *TaskParamsV1) { p.Verification.MaxVrfWaitBlocks = 9 }, "max_vrf_wait_blocks"},
		{"wait above", func(p *TaskParamsV1) { p.Verification.MaxVrfWaitBlocks = 10_001 }, "max_vrf_wait_blocks"},
		{"one proposer", func(p *TaskParamsV1) { p.Verification.MinDistinctVrfProposers = 1 }, ""},
		{"no proposer", func(p *TaskParamsV1) { p.Verification.MinDistinctVrfProposers = 0 }, "min_distinct_vrf_proposers"},
		{"three proposers", func(p *TaskParamsV1) { p.Verification.MinDistinctVrfProposers = 3 }, "min_distinct_vrf_proposers"},
		{"slow window below", func(p *TaskParamsV1) { p.Verification.SlowReceiptCheckWindowBlocks = 3 }, "slow_receipt_check_window_blocks"},
		{"slow window above", func(p *TaskParamsV1) { p.Verification.SlowReceiptCheckWindowBlocks = 201 }, "slow_receipt_check_window_blocks"},
		{"no slow receipts", func(p *TaskParamsV1) { p.Verification.MaxUnattestedSlowReceiptsPerPeriod = 0 }, "max_unattested_slow_receipts_per_period"},
		{"too many slow receipts", func(p *TaskParamsV1) { p.Verification.MaxUnattestedSlowReceiptsPerPeriod = 1_001 }, "max_unattested_slow_receipts_per_period"},
		{"draws below", func(p *TaskParamsV1) { p.Verification.MaxDrawsPerBlock = 15 }, "max_draws_per_block"},
		{"draws above", func(p *TaskParamsV1) { p.Verification.MaxDrawsPerBlock = 10_001 }, "max_draws_per_block"},
		{"tier 3 zero", func(p *TaskParamsV1) { p.Verification.Tier3AuditRateBps = 0 }, "tier3_audit_rate_bps"},
		{"tier 3 above 100%", func(p *TaskParamsV1) { p.Verification.Tier3AuditRateBps = 10_001 }, "tier3_audit_rate_bps"},
		{"tier 2 below tier 3", func(p *TaskParamsV1) { p.Verification.Tier2AuditRateBps = 499 }, "tier2_audit_rate_bps"},
		{"tier 2 equal to tier 3", func(p *TaskParamsV1) { p.Verification.Tier2AuditRateBps = 500 }, ""},
		{"tier 2 above 100%", func(p *TaskParamsV1) { p.Verification.Tier2AuditRateBps = 10_001 }, "tier2_audit_rate_bps"},
		{"floor zero", func(p *TaskParamsV1) { p.Verification.DefaultFloorTierAmount = amount(0) }, "default_floor_tier_amount"},
		{"network fee share 0", func(p *TaskParamsV1) { p.Verification.AuditPoolNetworkFeeShareBps = 0 }, ""},
		{"network fee share above 100%", func(p *TaskParamsV1) { p.Verification.AuditPoolNetworkFeeShareBps = 10_001 }, "audit_pool_network_fee_share_bps"},
		{"target reserve zero", func(p *TaskParamsV1) { p.Verification.AuditPoolTargetReserve = amount(0) }, "audit_pool_target_reserve"},
		{"top-up zero", func(p *TaskParamsV1) { p.Verification.AuditPoolAutoTopupMaxPerBlock = amount(0) }, "audit_pool_auto_topup_max_per_block"},
		{"treasury reserve zero", func(p *TaskParamsV1) { p.Verification.AuditPoolTreasuryMinReserve = amount(0) }, ""},
		{"non-canonical amount", func(p *TaskParamsV1) { p.Verification.AuditPoolTreasuryMinReserve = &shared.Amount{AtomicUnits: "01"} }, "audit_pool_treasury_min_reserve"},
		{"heartbeat below", func(p *TaskParamsV1) { p.Verification.BuilderHeartbeatIntervalBlocks = 4 }, "builder_heartbeat_interval_blocks"},
		{"heartbeat above", func(p *TaskParamsV1) { p.Verification.BuilderHeartbeatIntervalBlocks = 201 }, "builder_heartbeat_interval_blocks"},
		{"silence equal to two heartbeats", func(p *TaskParamsV1) { p.Verification.BuilderSilentOutageThresholdBlocks = 30 }, "builder_silent_outage_threshold_blocks"},
		{"silence one above two heartbeats", func(p *TaskParamsV1) { p.Verification.BuilderSilentOutageThresholdBlocks = 31 }, ""},
		{"heartbeat raised past half the silence", func(p *TaskParamsV1) { p.Verification.BuilderHeartbeatIntervalBlocks = 20 }, "builder_silent_outage_threshold_blocks"},
		{"extension below", func(p *TaskParamsV1) { p.Verification.OutageExtensionMaxBlocks = 99 }, "outage_extension_max_blocks"},
		{"extension above", func(p *TaskParamsV1) { p.Verification.OutageExtensionMaxBlocks = 1_000_001 }, "outage_extension_max_blocks"},
		{"audio tolerance min", func(p *TaskParamsV1) { p.Verification.AudioDurationHeaderToleranceBps = 10 }, ""},
		{"audio tolerance max", func(p *TaskParamsV1) { p.Verification.AudioDurationHeaderToleranceBps = 2_000 }, ""},
		{"audio tolerance below", func(p *TaskParamsV1) { p.Verification.AudioDurationHeaderToleranceBps = 9 }, "audio_duration_header_tolerance_bps"},
		{"audio tolerance above", func(p *TaskParamsV1) { p.Verification.AudioDurationHeaderToleranceBps = 2_001 }, "audio_duration_header_tolerance_bps"},
		{"hold below", func(p *TaskParamsV1) { p.Verification.BillingAttestMaxHoldBlocks = 999 }, "billing_attest_max_hold_blocks"},
		{"hold above", func(p *TaskParamsV1) { p.Verification.BillingAttestMaxHoldBlocks = 1_209_601 }, "billing_attest_max_hold_blocks"},
		{"no settlement period", func(p *TaskParamsV1) { p.Verification.BatchSettlementPeriodBlocks = 0 }, "batch_settlement_period_blocks"},
		{"batch items zero", func(p *TaskParamsV1) { p.Batch.MaxBatchReceiptItems = 0 }, "max_batch_receipt_items"},
		{"batch bytes below", func(p *TaskParamsV1) { p.Batch.MaxBatchReceiptBytes = 4_095 }, "max_batch_receipt_bytes"},
		{"batch bytes above", func(p *TaskParamsV1) { p.Batch.MaxBatchReceiptBytes = 4_194_305 }, "max_batch_receipt_bytes"},
		{"prune below", func(p *TaskParamsV1) { p.Cleanup.MaxFenwickPruneNodesPerBlock = 31 }, "max_fenwick_prune_nodes_per_block"},
		{"arrears below", func(p *TaskParamsV1) { p.Cleanup.MaxArrearsPayoutsPerBlock = 7 }, "max_arrears_payouts_per_block"},
		{"arrears above", func(p *TaskParamsV1) { p.Cleanup.MaxArrearsPayoutsPerBlock = 1_025 }, "max_arrears_payouts_per_block"},
	} {
		params := v1TestParams()
		tc.mutate(&params)
		err := params.Validate()
		if tc.want == "" {
			require.NoError(t, err, tc.name)
			continue
		}
		require.ErrorContains(t, err, tc.want, tc.name)
	}
}

// The rules of the switch that involve the Hub and the validator set.
func TestV1CrossModuleRules(t *testing.T) {
	good := V1CrossModuleFacts{BeaconRetentionBlocks: 1_000, VrfRequiredFromHeight: 1, BondedValidators: 4, CurrentHeight: 500}
	params := v1TestParams()
	require.NoError(t, params.ValidateV1CrossModule(good))

	stakeless := good
	stakeless.StakelessAdmission = true
	require.ErrorContains(t, params.ValidateV1CrossModule(stakeless), "stakeless_admission")

	short := good
	short.BeaconRetentionBlocks = 302
	require.ErrorContains(t, params.ValidateV1CrossModule(short), "beacon_retention_blocks")
	short.BeaconRetentionBlocks = 303
	require.NoError(t, params.ValidateV1CrossModule(short))

	noVrf := good
	noVrf.VrfRequiredFromHeight = 0
	require.ErrorContains(t, params.ValidateV1CrossModule(noVrf), "vrf_required_from_height")
	noVrf.VrfRequiredFromHeight = 502
	require.ErrorContains(t, params.ValidateV1CrossModule(noVrf), "vrf_required_from_height")
	noVrf.VrfRequiredFromHeight = 501
	require.NoError(t, params.ValidateV1CrossModule(noVrf), "in force from the next block")

	single := params
	single.Verification.MinDistinctVrfProposers = 1
	require.ErrorContains(t, single.ValidateV1CrossModule(good), "min_distinct_vrf_proposers")
	two := good
	two.BondedValidators = 2
	require.ErrorContains(t, single.ValidateV1CrossModule(two), "min_distinct_vrf_proposers")
	one := good
	one.BondedValidators = 1
	require.NoError(t, single.ValidateV1CrossModule(one))

	// With the switch off nothing is checked.
	off := params
	off.Verification.V1ProtocolEnabled = false
	require.NoError(t, off.ValidateV1CrossModule(V1CrossModuleFacts{StakelessAdmission: true}))
}

// The commitment of a body below schema version 3 does not depend on the V1
// fields; the commitment of a schema version 3 body covers every one of them.
func TestV1FieldsAreFramedFromSchemaVersionThreeOnly(t *testing.T) {
	hash := func(p TaskParamsV1) string {
		body := shared.NewCanonicalFrameBuilderV1().Field(CanonicalTaskParamsTypedFields(p)...).Build()
		require.NoError(t, body.Err())
		digest, err := shared.NewCanonicalHashBuilderV1(shared.MustDomain(shared.DomainTaskParamsV1)).Raw([]byte("c"), shared.Uint64BE(1)).Nested(body).Sum()
		require.NoError(t, err)
		return string(digest)
	}
	amount := shared.NewAmount(7)
	mutations := []func(*TaskParamsV1){
		func(p *TaskParamsV1) { p.Verification.V1ProtocolEnabled = !p.Verification.V1ProtocolEnabled },
		func(p *TaskParamsV1) { p.Verification.MaxVrfWaitBlocks++ },
		func(p *TaskParamsV1) { p.Verification.MinDistinctVrfProposers++ },
		func(p *TaskParamsV1) { p.Verification.SlowReceiptCheckWindowBlocks++ },
		func(p *TaskParamsV1) { p.Verification.MaxUnattestedSlowReceiptsPerPeriod++ },
		func(p *TaskParamsV1) { p.Verification.MaxDrawsPerBlock++ },
		func(p *TaskParamsV1) { p.Verification.Tier2AuditRateBps++ },
		func(p *TaskParamsV1) { p.Verification.Tier3AuditRateBps++ },
		func(p *TaskParamsV1) { p.Verification.DefaultFloorTierAmount = &amount },
		func(p *TaskParamsV1) { p.Verification.AuditPoolNetworkFeeShareBps++ },
		func(p *TaskParamsV1) { p.Verification.AuditPoolTargetReserve = &amount },
		func(p *TaskParamsV1) { p.Verification.AuditPoolAutoTopupMaxPerBlock = &amount },
		func(p *TaskParamsV1) { p.Verification.BuilderSilentOutageThresholdBlocks++ },
		func(p *TaskParamsV1) { p.Verification.OutageExtensionMaxBlocks++ },
		func(p *TaskParamsV1) { p.Verification.AudioDurationHeaderToleranceBps++ },
		func(p *TaskParamsV1) { p.Verification.BuilderHeartbeatIntervalBlocks++ },
		func(p *TaskParamsV1) { p.Verification.BillingAttestMaxHoldBlocks++ },
		func(p *TaskParamsV1) { p.Verification.AuditPoolTreasuryMinReserve = &amount },
		func(p *TaskParamsV1) { p.Batch.MaxBatchReceiptItems++ },
		func(p *TaskParamsV1) { p.Batch.MaxBatchReceiptBytes++ },
		func(p *TaskParamsV1) { p.Cleanup.MaxFenwickPruneNodesPerBlock++ },
		func(p *TaskParamsV1) { p.Cleanup.MaxArrearsPayoutsPerBlock++ },
	}
	for _, base := range []TaskParamsV1{DefaultTaskParams(), DefaultTaskParamsV2()} {
		want := hash(base)
		for index, mutate := range mutations {
			mutated := base
			mutate(&mutated)
			require.Equal(t, want, hash(mutated), "schema %d must not frame V1 field %d", base.SchemaVersion, index)
		}
	}
	base := v1TestParams()
	seen := map[string]int{hash(base): -1}
	for index, mutate := range mutations {
		mutated := v1TestParams()
		mutate(&mutated)
		digest := hash(mutated)
		previous, duplicate := seen[digest]
		require.False(t, duplicate, "V1 fields %d and %d share a commitment", previous, index)
		seen[digest] = index
	}
	// Raising the schema version alone changes the commitment.
	raised := DefaultTaskParamsV2()
	raised.SchemaVersion = TaskParamsSchemaVersionV3
	require.NotEqual(t, hash(DefaultTaskParamsV2()), hash(raised))
}

func TestV1GenesisValidation(t *testing.T) {
	require.NoError(t, ValidateV1Genesis(GenesisState{}))
	meta := TaskAuditMetaState{TaskId: make([]byte, 32), DispatchSeq: 1, Worker: "w", ReceiptGrossAmount: shared.NewAmount(0), FenwickRevenue: shared.NewAmount(0)}
	require.NoError(t, ValidateV1Genesis(GenesisState{TaskAuditMetas: []TaskAuditMetaState{meta}}))
	require.ErrorContains(t, ValidateV1Genesis(GenesisState{TaskAuditMetas: []TaskAuditMetaState{meta, meta}}), "duplicates")
	bad := meta
	bad.DispatchSeq = 0
	require.ErrorContains(t, ValidateV1Genesis(GenesisState{TaskAuditMetas: []TaskAuditMetaState{bad}}), "malformed")
	bad = meta
	bad.DrawHeight = 5
	require.ErrorContains(t, ValidateV1Genesis(GenesisState{TaskAuditMetas: []TaskAuditMetaState{bad}}), "without a seed")
	bad = meta
	bad.SettlementHeldForBilling = true
	require.ErrorContains(t, ValidateV1Genesis(GenesisState{TaskAuditMetas: []TaskAuditMetaState{bad}}), "without an expiry")

	ledger := &AuditPoolLedgerState{BalanceTotal: shared.NewAmount(5), ArrearsTotal: shared.NewAmount(30), NextSeq: 2, HeadSeq: 1}
	row := VerifierArrearsState{Seq: 1, TaskId: make([]byte, 32), SessionId: make([]byte, 32), NetDue: shared.NewAmount(29), MaintDue: shared.NewAmount(1)}
	require.NoError(t, ValidateV1Genesis(GenesisState{AuditPoolLedger: ledger, VerifierArrears: []VerifierArrearsState{row}}))
	require.ErrorContains(t, ValidateV1Genesis(GenesisState{AuditPoolLedger: ledger}), "sum to 0")
	require.ErrorContains(t, ValidateV1Genesis(GenesisState{VerifierArrears: []VerifierArrearsState{row}}), "require audit_pool_ledger")
	require.ErrorContains(t, ValidateV1Genesis(GenesisState{OutagePauseClock: &OutagePauseClockState{}}), "bitmap")
	require.ErrorContains(t, ValidateV1Genesis(GenesisState{DrawHeightStates: []DrawHeightSeedState{{AnchorHeight: 5, Status: DrawSeedStatusV1_DRAW_SEED_STATUS_V1_READY}}}), "malformed")
}
