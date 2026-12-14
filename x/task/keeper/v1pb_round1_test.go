package keeper

import (
	"context"
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// Tests of the package B audit round 1 fixes (round-01/FINDINGS.md).

func (f *v1C3Fixture) pbPauseBacklog(t *testing.T) {
	t.Helper()
	panel := f.panel(t)
	backlog, err := f.keeper.v1Backlog(f.ctx, panel.ModelId, panel.RequiredEnvClassId)
	require.NoError(t, err)
	backlog.PauseSeq++
	backlog.PausedNewDispatch = true
	require.NoError(t, f.keeper.v1SetBacklog(f.ctx, backlog))
}

func (f *v1C3Fixture) pbReferencePass(t *testing.T, height uint64) {
	t.Helper()
	ref := c3Pass()
	_, err := f.server.SubmitReferenceVerdict(f.at(int64(height)), &types.MsgSubmitReferenceVerdict{
		TaskId: f.taskID, ReferenceOperator: c3Addr(0xe1), MetricSummary: ref.summary(),
		BillingCheckVerdict: ref.billing, VerifiedBillingUnits: ref.units,
	})
	require.NoError(t, err)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, f.meta(t).Conclusion)
}

// 问题 1 and round 2 N2: a backlog pause never spares a false evidence
// report, whether it arose after it (as a flood of such reports would cause)
// or was already in force when it was made.
func TestV1PBR1APauseAfterTheEvidenceReportIsNoExcuse(t *testing.T) {
	for _, before := range []bool{false, true} {
		f := newV1C3Fixture(t)
		primaries := pbPurePanel(t, f)
		reporter := primaries[0]
		if before {
			f.pbPauseBacklog(t)
		}
		_, _, err := f.pbReport(20, reporter, pbEvidence)
		require.NoError(t, err)
		report, _ := f.pbStored(t, reporter, pbPanel)
		require.Equal(t, before, report.PanelExcusedAtReport)
		if !before {
			f.pbPauseBacklog(t)
			excused, err := f.keeper.v1PanelExcused(f.ctx, f.panel(t))
			require.NoError(t, err)
			require.True(t, excused, "the panel is excused now")
		}
		f.pbReferencePass(t, 30)
		require.Len(t, f.standing(t, reporter).MissedPeriods_30D, 1, "a backlog pause is no excuse (before: %v)", before)
	}
}

// 问题 1: the evidence reporter keeps its in-flight slot until the reference
// group concludes; the genesis accepts that slot and only that one.
func TestV1PBR1TheEvidenceReporterKeepsItsSlot(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	reporter := primaries[0]
	require.Equal(t, uint64(1), f.inflight(t, reporter))
	_, _, err := f.pbReport(20, reporter, pbEvidence)
	require.NoError(t, err)
	require.Equal(t, uint64(1), f.inflight(t, reporter))
	vote, found, err := f.keeper.v1GetVote(f.ctx, f.taskID, reporter)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, vote.HoldsInflight)

	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1C3Genesis(f.ctx, &exported))
	require.NoError(t, types.ValidateV1C3Genesis(*exported.V1Consequences.V1Panel))
	// A second held seat on a reference-stage panel is refused.
	bad := *exported.V1Consequences.V1Panel
	bad.Votes = append([]types.V1PanelVoteState(nil), bad.Votes...)
	for i := range bad.Votes {
		bad.Votes[i].HoldsInflight = !bad.Votes[i].Missed && !bad.Votes[i].Revealed
	}
	require.Error(t, types.ValidateV1C3Genesis(bad))

	f.pbReferencePass(t, 30)
	require.Zero(t, f.inflight(t, reporter))
}

// 问题 2: a corrupt-material ruling freezes the panel; a commit deadline that
// falls in the re-upload window charges nobody, and the re-upload reopens a
// full commit window for the seats.
func TestV1PBR1ACorruptRulingFreezesTheCommitDeadlines(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	deadline := f.panel(t).PrimaryCommitDeadlineHeight
	late := deadline - 10
	// Seat 0 reports late in its window; seat 1 cannot fetch either and
	// reports too; seat 2 committed on the material.
	require.NoError(t, f.commit(t, primaries[2], c3Pass(), 20))
	f.quietBlocks(t, 21, late-1)
	for _, seat := range primaries[:2] {
		_, _, err := f.pbReport(late, seat, pbUnavailable)
		require.NoError(t, err)
	}
	require.NoError(t, f.pbRule(late, f.builders[0], primaries[0], pbReupload))
	panel := f.panel(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_MATERIAL, panel.Stage)
	require.Zero(t, panel.NextDueHeight)
	// The old deadline passes during the re-upload window.
	f.quietBlocks(t, late+1, deadline+20)
	panel = f.panel(t)
	require.Equal(t, primaries, panel.SeatOccupants, "nobody was vacated")
	for _, seat := range primaries {
		require.Empty(t, f.standing(t, seat).MissedPeriods_30D, "%s is not charged", seat)
	}
	// The Worker re-uploads: a fresh window for every seat.
	relock := deadline + 21
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, relock, 0xa2, true))
	panel = f.panel(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING, panel.Stage)
	require.Equal(t, relock+f.v1Params.Verification.PrimaryCommitWindowBlocks, panel.PrimaryCommitDeadlineHeight)
	for _, seat := range primaries {
		vote, _, err := f.keeper.v1GetVote(f.ctx, f.taskID, seat)
		require.NoError(t, err)
		require.Empty(t, vote.CommitHash, "a commit on the recalled material is cleared")
		require.Equal(t, panel.PrimaryCommitDeadlineHeight, vote.CommitDeadlineHeight)
	}
	// The seats can work on the new material.
	for i, seat := range primaries {
		require.NoError(t, f.commit(t, seat, c3Pass(), relock+1+uint64(i)))
	}
	require.True(t, f.panel(t).EarlyRevealOpen)
}

// 问题 3: a deferred miss is charged by a false-report ruling that arrives
// after the panel went to the reference group.
func TestV1PBR1ADeferredMissIsChargedInTheReferenceStage(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	reporter := primaries[0]
	_, _, err := f.pbReport(20, reporter, pbUnavailable)
	require.NoError(t, err)
	require.NoError(t, f.commit(t, primaries[1], c3Pass(), 21))
	require.NoError(t, f.commit(t, primaries[2], c3Pass(), 22))
	deadline := f.panel(t).PrimaryCommitDeadlineHeight
	f.quietBlocks(t, 23, deadline)
	report, _ := f.pbStored(t, reporter, pbPanel)
	require.True(t, report.MissDeferred)
	// The substitute in seat 0 sends the task to the reference group.
	substitute := f.panel(t).SeatOccupants[0]
	require.NotEqual(t, reporter, substitute)
	_, _, err = f.pbReport(deadline+1, substitute, pbEvidence)
	require.NoError(t, err)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_REFERENCE, f.panel(t).Stage)
	require.Empty(t, f.standing(t, reporter).MissedPeriods_30D)

	require.NoError(t, f.pbRule(deadline+2, f.builders[0], reporter, pbFalse))
	require.Len(t, f.standing(t, reporter).MissedPeriods_30D, 1, "charged in the reference stage")
	report, _ = f.pbStored(t, reporter, pbPanel)
	require.Equal(t, pbFalse, report.ResolvedOutcome)
	require.False(t, report.MissDeferred)
	// A non-deferred panel report is not answerable from the reference stage.
	require.ErrorContains(t, f.pbRule(deadline+3, f.builders[0], primaries[1], pbFalse), "no open BUILDER_UNAVAILABLE report")
}

// 问题 4: the holder's false-report rulings and the reports it left unruled
// are counted, emitted and queryable, and survive the genesis.
func TestV1PBR1HolderDisputeCounts(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	holder := f.builders[0]
	_, _, err := f.pbReport(20, primaries[0], pbUnavailable)
	require.NoError(t, err)
	require.NoError(t, f.pbRule(21, holder, primaries[0], pbFalse))
	// Seat 1 reports and is never ruled on; seat 2 sends the task to the
	// reference group, which concludes.
	_, _, err = f.pbReport(22, primaries[1], pbUnavailable)
	require.NoError(t, err)
	_, events, err := f.pbReport(23, primaries[2], pbEvidence)
	require.NoError(t, err)
	require.False(t, hasEvent(events, "task.v1.EventV1HolderDisputeCounted"))
	q := &queryServer{k: f.keeper}
	got, err := q.V1MaterialHolderStats(f.ctx, &types.QueryV1MaterialHolderStatsRequest{HolderBuilder: holder})
	require.NoError(t, err)
	require.Equal(t, uint64(1), got.Stats.FalseReportRulings)
	require.Zero(t, got.Stats.UnruledReports)

	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1PBGenesis(f.ctx, &exported))
	require.Len(t, exported.V1Wiring.HolderDisputeStats, 1)

	// The reference Verifier reports too, too late for the holder to rule.
	_, _, err = f.pbReport(65, c3Addr(0xe1), pbUnavailable)
	require.NoError(t, err)
	f.pbReferencePass(t, 70)
	got, err = q.V1MaterialHolderStats(f.ctx, &types.QueryV1MaterialHolderStatsRequest{HolderBuilder: holder})
	require.NoError(t, err)
	require.Equal(t, uint64(1), got.Stats.FalseReportRulings)
	require.Equal(t, uint64(1), got.Stats.UnruledReports, "seat 1's report was left unruled; the reference's came too late to count")
	other, err := q.V1MaterialHolderStats(f.ctx, &types.QueryV1MaterialHolderStatsRequest{HolderBuilder: f.builders[1]})
	require.NoError(t, err)
	require.Equal(t, f.builders[1], other.Stats.HolderBuilder)
	require.Zero(t, other.Stats.FalseReportRulings+other.Stats.UnruledReports)

	require.NoError(t, f.keeper.exportV1PBGenesis(f.ctx, &exported))
	require.NoError(t, f.keeper.V1PB.HolderStats.Clear(f.ctx, nil))
	require.NoError(t, f.keeper.initV1PBGenesis(f.ctx, exported))
	var again types.GenesisState
	require.NoError(t, f.keeper.exportV1PBGenesis(f.ctx, &again))
	require.Equal(t, exported.V1Wiring, again.V1Wiring)
	bad := types.V1WiringGenesisState{HolderDisputeStats: []types.V1HolderDisputeStatsState{got.Stats, got.Stats}}
	require.ErrorContains(t, types.ValidateV1WiringGenesis(bad), "repeats a holder")
}

// 问题 5: an accepted commit withdraws the seat's own open report, so a later
// ruling cannot erase the commit.
func TestV1PBR1ACommitWithdrawsTheSeatsReport(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	seat := primaries[0]
	_, _, err := f.pbReport(20, seat, pbUnavailable)
	require.NoError(t, err)
	require.NoError(t, f.commit(t, seat, c3Pass(), 21))
	_, found := f.pbStored(t, seat, pbPanel)
	require.False(t, found)
	require.ErrorContains(t, f.pbRule(22, f.builders[0], seat, pbFalse), "no open BUILDER_UNAVAILABLE report")
	vote, _, err := f.keeper.v1GetVote(f.ctx, f.taskID, seat)
	require.NoError(t, err)
	require.NotEmpty(t, vote.CommitHash)
	require.False(t, vote.Missed)
}

// 问题 6: a lock that names no holder takes no ruling.
func TestV1PBR1NoRulingWithoutAHolder(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	_, _, err := f.pbReport(20, primaries[0], pbUnavailable)
	require.NoError(t, err)
	lock := f.lock(t)
	lock.HolderBuilder = ""
	require.NoError(t, f.keeper.V1C2.MaterialLock.Set(f.ctx, f.taskKey, lock))
	for _, builder := range f.builders {
		pbCode(t, f.pbRule(21, builder, primaries[0], pbInfra), codes.FailedPrecondition)
	}
}

// 问题 7: with the V1 protocol on the BuilderSet cap is at most 255, so the
// declaration rows (active BuilderSet plus x/gov) never pass 256; at the hard
// bound a new declaration is refused rather than evicting an active one.
func TestV1PBR1BuilderSetCapAndTheDeclarationBound(t *testing.T) {
	params := hubtypes.DefaultHubParams().WithV1C3Recommended()
	params.Builder.BuilderSetCap = hubtypes.V1MaxBuilderSetCap
	require.NoError(t, hubtypes.ValidateV1C3HubParamsForV1(params))
	params.Builder.BuilderSetCap = hubtypes.V1MaxBuilderSetCap + 1
	require.ErrorContains(t, hubtypes.ValidateV1C3HubParamsForV1(params), "builder_set_cap")
	require.Equal(t, 256, types.V1MaxManualOutageDeclarations)

	f := newV1Fixture(t, false)
	f.quietBlocks(t, 6, 99)
	active := make([]string, 0, types.V1MaxManualOutageDeclarations+1)
	for i := 0; i <= types.V1MaxManualOutageDeclarations; i++ {
		raw := make([]byte, 20)
		raw[0], raw[1] = 0x6b, byte(i)
		raw[2] = byte(i >> 8)
		address, err := f.keeper.addressCodec.BytesToString(raw)
		require.NoError(t, err)
		active = append(active, address)
	}
	f.st.builders = append(append([]string(nil), f.builders...), active...)
	for _, declarer := range active[:types.V1MaxManualOutageDeclarations] {
		key, err := f.keeper.sessionAddressToStore("declarer", declarer)
		require.NoError(t, err)
		require.NoError(t, f.keeper.V1PB.OutageDecl.Set(f.ctx, key, types.V1ManualOutageDeclarationState{Declarer: declarer, DeclaredHeight: 99, ExpiresHeight: 500}))
		require.NoError(t, f.keeper.V1PB.OutageDeclDue.Set(f.ctx, collections.Join(uint64(500), types.AddrKey(key))))
	}
	_, err := f.setOutage(100, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 50, SubmitterAddress: f.builders[0]})
	pbCode(t, err, codes.ResourceExhausted)
	require.Len(t, f.pbDeclarations(t), types.V1MaxManualOutageDeclarations, "no active row was evicted")
}

// pbServiceHub gives some operators a current service address other than
// their operator address (问题 11).
type pbServiceHub struct {
	c3HubStub
	service map[string]string
}

func (h pbServiceHub) GetCurrentServiceKey(ctx context.Context, participantType, operator string) (hubtypes.CurrentServiceKeySnapshot, error) {
	snapshot, err := h.c3HubStub.GetCurrentServiceKey(ctx, participantType, operator)
	if service, ok := h.service[operator]; ok {
		snapshot.ServiceAddress = service
	}
	return snapshot, err
}

type pbBuilderServiceHub struct {
	v1HubStub
	service map[string]string
}

func (h pbBuilderServiceHub) GetCurrentServiceKey(ctx context.Context, participantType, operator string) (hubtypes.CurrentServiceKeySnapshot, error) {
	snapshot, err := h.v1HubStub.GetCurrentServiceKey(ctx, participantType, operator)
	if service, ok := h.service[operator]; ok {
		snapshot.ServiceAddress = service
	}
	return snapshot, err
}

func (h pbBuilderServiceHub) GetBuilderDispatchAuthority(ctx context.Context, operator string) (hubtypes.DispatchBuilderAuthority, error) {
	authority, err := h.v1HubStub.GetBuilderDispatchAuthority(ctx, operator)
	if service, ok := h.service[operator]; ok {
		authority.Binding.ServiceAddress = service
	}
	return authority, err
}

// 问题 11: a seat reports with its current service address and the row is
// the operator's; the operator address itself is not the service and is
// refused.
func TestV1PBR1AServiceAddressReportsForItsOperator(t *testing.T) {
	f := newV1C3Fixture(t)
	f.allowPurePanels(t)
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		f.addVerifier(t, c3Addr(tag))
	}
	service := map[string]string{}
	for tag := byte(0xb1); tag <= 0xb8; tag++ {
		service[c3Addr(tag)] = v1TestAddress(tag - 0x80)
	}
	f.keeper.hubKeeper = pbServiceHub{c3HubStub: f.keeper.hubKeeper.(c3HubStub), service: service}
	require.NoError(t, f.keeper.WireV1Audit())
	f.server = msgServer{k: f.keeper}
	f.dispatch(t, 5)
	f.sample(t)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 15, 0xa1, false))
	seat := f.panel(t).PrimaryVerifiers[0]
	_, _, err := f.pbReport(20, seat, pbUnavailable)
	pbCode(t, err, codes.PermissionDenied)
	_, _, err = f.pbReport(20, service[seat], pbUnavailable)
	require.NoError(t, err)
	report, found := f.pbStored(t, seat, pbPanel)
	require.True(t, found, "the row is the operator's")
	require.Equal(t, seat, report.Reporter)
	require.NoError(t, f.pbRule(21, f.builders[0], seat, pbInfra))
}

// 问题 11: a Task Builder declares through its service address and the row
// is its operator's; after a key rotation the new service address lifts the
// same row, and the operator address itself is refused.
func TestV1PBR1DeclarationsFollowTheOperatorAcrossKeyRotation(t *testing.T) {
	f := newV1Fixture(t, false)
	f.quietBlocks(t, 6, 99)
	operator := f.builders[1]
	first, second := v1TestAddress(0x71), v1TestAddress(0x72)
	hub := pbBuilderServiceHub{v1HubStub: f.keeper.hubKeeper.(v1HubStub), service: map[string]string{operator: first}}
	f.keeper.hubKeeper = hub
	f.server = msgServer{k: f.keeper}

	_, err := f.setOutage(100, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 50, SubmitterAddress: operator})
	pbCode(t, err, codes.PermissionDenied)
	_, err = f.setOutage(100, types.MsgSetInfraOutage{Active: true, MaxDurationBlocks: 50, SubmitterAddress: first})
	require.NoError(t, err)
	rows := f.pbDeclarations(t)
	require.Len(t, rows, 1)
	require.Contains(t, rows, operator)

	hub.service[operator] = second
	_, err = f.setOutage(101, types.MsgSetInfraOutage{Active: false, SubmitterAddress: first})
	pbCode(t, err, codes.PermissionDenied)
	_, err = f.setOutage(101, types.MsgSetInfraOutage{Active: false, SubmitterAddress: second})
	require.NoError(t, err)
	require.Empty(t, f.pbDeclarations(t))
	require.False(t, f.clock(t).ManualOutageActive)
}

// ---- round 2 ----------------------------------------------------------------

// N1: the open reports on a recalled material are void: the holder cannot
// rule on them and the conclusion does not count them against it.
func TestV1PBR2RecallVoidsTheOpenReportsOnTheOldMaterial(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	for _, seat := range primaries[:2] {
		_, _, err := f.pbReport(20, seat, pbUnavailable)
		require.NoError(t, err)
	}
	require.NoError(t, f.pbRule(21, f.builders[0], primaries[0], pbReupload))
	_, found := f.pbStored(t, primaries[1], pbPanel)
	require.False(t, found, "the other open report is void")
	ruled, found := f.pbStored(t, primaries[0], pbPanel)
	require.True(t, found, "the ruled report stays")
	require.Equal(t, pbReupload, ruled.ResolvedOutcome)
	// The new material: seat 2 reports, the task concludes long after; only
	// that report, on the final material, counts.
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 22, 0xa2, true))
	_, _, err := f.pbReport(23, primaries[2], pbUnavailable)
	require.NoError(t, err)
	_, _, err = f.pbReport(24, primaries[1], pbEvidence)
	require.NoError(t, err)
	f.pbReferencePass(t, 100)
	got, err := (&queryServer{k: f.keeper}).V1MaterialHolderStats(f.ctx, &types.QueryV1MaterialHolderStatsRequest{HolderBuilder: f.builders[0]})
	require.NoError(t, err)
	require.Equal(t, uint64(1), got.Stats.UnruledReports)
}

// N3: a re-upload found corrupt again (the late window) freezes the panel the
// same way, and the late re-upload reopens it.
func TestV1PBR2ASecondCorruptRulingFreezesAgain(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	_, _, err := f.pbReport(20, primaries[0], pbUnavailable)
	require.NoError(t, err)
	require.NoError(t, f.pbRule(21, f.builders[0], primaries[0], pbReupload))
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, 22, 0xa2, true))
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING, f.panel(t).Stage)
	deadline := f.panel(t).PrimaryCommitDeadlineHeight
	_, _, err = f.pbReport(23, primaries[1], pbUnavailable)
	require.NoError(t, err)
	require.NoError(t, f.pbRule(24, f.builders[0], primaries[1], pbReupload))
	lock := f.lock(t)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE, lock.Phase, "the re-upload was unusable: the late window")
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_MATERIAL, f.panel(t).Stage)
	f.quietBlocks(t, 25, deadline+20)
	require.Equal(t, primaries, f.panel(t).SeatOccupants, "nobody was vacated")
	for _, seat := range primaries {
		require.Empty(t, f.standing(t, seat).MissedPeriods_30D)
	}
	relock := deadline + 21
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.attest(t, relock, 0xa3, true))
	panel := f.panel(t)
	require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_VERIFYING, panel.Stage)
	require.Equal(t, relock+f.v1Params.Verification.PrimaryCommitWindowBlocks, panel.PrimaryCommitDeadlineHeight)
}

// N3: a frozen panel concluded by the material expiry or the life cap
// releases every slot.
func TestV1PBR2AFrozenPanelReleasesItsSlotsAtTheConclusion(t *testing.T) {
	for _, path := range []string{"material expiry", "life cap"} {
		f := newV1C3Fixture(t)
		primaries := pbPurePanel(t, f)
		_, _, err := f.pbReport(20, primaries[0], pbUnavailable)
		require.NoError(t, err)
		require.NoError(t, f.pbRule(21, f.builders[0], primaries[0], pbReupload))
		require.Equal(t, types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_MATERIAL, f.panel(t).Stage)
		for _, seat := range primaries {
			require.Equal(t, uint64(1), f.inflight(t, seat))
		}
		ctx := f.at(30)
		switch path {
		case "material expiry":
			require.NoError(t, f.keeper.v1ExpireMaterial(ctx, f.taskKey))
		case "life cap":
			meta := f.meta(t)
			end := meta.DrawHeight + f.v1Params.Verification.MaxAuditLifecycleBlocks
			require.NoError(t, f.keeper.v1LifecycleCapDue(ctx, types.NewDeadlineIndexKey(end, f.taskKey)))
		}
		require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_WORKER_MATERIAL_EXPIRED, f.meta(t).Conclusion, path)
		require.False(t, f.hasPanel(t))
		for _, seat := range primaries {
			require.Zero(t, f.inflight(t, seat), "%s: %s released", path, seat)
			require.Empty(t, f.standing(t, seat).MissedPeriods_30D)
		}
		require.Zero(t, f.pbRows(t))
	}
}

// N3: the evidence reporter's held slot is released when the reference group
// times out (UNVERIFIED_TIMEOUT), and it is not charged.
func TestV1PBR2TheHeldSlotIsReleasedAtTheReferenceTimeout(t *testing.T) {
	f := newV1C3Fixture(t)
	primaries := pbPurePanel(t, f)
	reporter := primaries[0]
	_, _, err := f.pbReport(20, reporter, pbEvidence)
	require.NoError(t, err)
	require.Equal(t, uint64(1), f.inflight(t, reporter))
	deadline := f.panel(t).ReferenceArbDeadlineHeight
	f.quietBlocks(t, 21, deadline+1)
	require.Equal(t, types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT, f.meta(t).Conclusion)
	require.Zero(t, f.inflight(t, reporter))
	require.Empty(t, f.standing(t, reporter).MissedPeriods_30D)
	require.Zero(t, f.pbRows(t))
}
