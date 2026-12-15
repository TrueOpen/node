package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"cosmossdk.io/collections"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/TrueOpen/node/internal/testutil/sessionfixture"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	internaltypes "github.com/TrueOpen/node/x/task/internal/types"
	"github.com/TrueOpen/node/x/task/types"
)

// ---- service proof keys of the C5 tests --------------------------------------

// v1C5ProofKeys are the dispatch service keys the C5 tests sign with, per Hub
// state. Operators without a key here resolve through the embedded stub.
var v1C5ProofKeys = map[*v1HubState]map[string]*secp.PrivateKey{}

func (s v1HubStub) GetDispatchServiceProofKey(ctx context.Context, role shared.ParticipantType, operator string) (hubtypes.CurrentServiceKeySnapshot, error) {
	if key, ok := v1C5ProofKeys[s.st][operator]; ok {
		name := shared.ParticipantTypeCortexNode
		if role == shared.ParticipantType_PARTICIPANT_TYPE_BUILDER {
			name = shared.ParticipantTypeBuilder
		}
		return hubtypes.CurrentServiceKeySnapshot{
			ParticipantType: name, OperatorAddress: operator, ServiceAddress: operator,
			ServicePubkey: hex.EncodeToString(key.PubKey().SerializeCompressed()), AuthorizationNonce: 1, Status: hubtypes.ServiceKeyStatusActive,
		}, nil
	}
	return s.anchorOnlyHubStub.GetDispatchServiceProofKey(ctx, role, operator)
}

type c5Refusal struct {
	f          *v1Fixture
	builderKey *secp.PrivateKey
	workerKey  *secp.PrivateKey
	otherKey   *secp.PrivateKey
}

func newC5Refusal(t *testing.T) *c5Refusal {
	t.Helper()
	f, _ := newV1C2Fixture(t)
	r := &c5Refusal{f: f, builderKey: secp.PrivKeyFromBytes(bytes32(0x61)), workerKey: secp.PrivKeyFromBytes(bytes32(0x62)), otherKey: secp.PrivKeyFromBytes(bytes32(0x63))}
	v1C5ProofKeys[f.st] = map[string]*secp.PrivateKey{f.builders[0]: r.builderKey, f.worker: r.workerKey}
	t.Cleanup(func() { delete(v1C5ProofKeys, f.st) })
	// The V1 fixture holds no real session: the chain's own admission of the
	// probe order is tested on the dispatch fixture (TestV1C5ProbeOrderAdmission)
	// and its wiring by TestV1C5RefusalOfAnUnadmissibleOrderIsRefused.
	f.keeper.testV1ProbeOrderAdmission = func(context.Context, types.SignedOrderV2, *types.DispatchTicketV1, types.TaskParamsV1, uint64) error {
		return nil
	}
	f.server = msgServer{k: f.keeper}
	return r
}

// c5Case is one refused probe order and everything the report carries.
type c5Case struct {
	req *types.MsgReportProbeRefusal
}

type c5Options struct {
	reason        types.DispatchRejectReasonV1
	rejectKey     *secp.PrivateKey
	handraiseFrom uint64
	handraiseTo   uint64
	freeSlots     uint32
	rootAt        uint64 // probe root committed at
	handraiseRoot uint64 // root_height of the bound handraise root
	kind          types.ProbeKindV1
}

// refusal builds a fully signed report of the refusal of probe order seq,
// issued at issued, and commits its probe root.
func (r *c5Refusal) refusal(t *testing.T, seq, issued uint64, opt c5Options) c5Case {
	t.Helper()
	f := r.f
	chainID := sdkChainID(f.ctx)
	if opt.reason == 0 {
		opt.reason = types.DispatchRejectReasonV1_DISPATCH_REJECT_REASON_V1_INVALID_TICKET
	}
	if opt.rejectKey == nil {
		opt.rejectKey = r.workerKey
	}
	if opt.handraiseTo == 0 {
		opt.handraiseFrom, opt.handraiseTo = issued-10, issued+100
	}
	if opt.freeSlots == 0 {
		opt.freeSlots = 2
	}
	if opt.rootAt == 0 {
		opt.rootAt = issued - 1
	}
	if opt.handraiseRoot == 0 {
		opt.handraiseRoot = issued - 1
	}
	if opt.kind == 0 {
		opt.kind = types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW
	}
	builder := f.builders[0]
	order := sessionfixture.CoreOrder(t)
	order.ChainId = chainID
	order.SessionId = bytes32(0x71)
	order.OrderSequence = seq
	order.ModelId = append([]byte(nil), f.modelID...)
	order.InputHash = c5Sum([]byte{byte(seq), 0x22})
	order.EarliestSubmitHeight = issued
	order.SessionAnchorHeight = issued
	order.OrderExpireHeight = issued + 100
	taskID, taskHash, err := dispatchOrderIdentity(order)
	require.NoError(t, err)

	root := &types.SignedHandraiseRootV1{ChainId: chainID, BuilderAddress: builder, RootHeight: opt.handraiseRoot, RootVersion: 1, LeafCount: 1, Root: bytes32(0x64), ServiceAuthorizationNonce: 1}
	signDispatchTestMaterial(t, dispatchHandraiseRootMessageName, root, r.builderKey, func(s []byte) { root.BuilderServiceSignature = s })
	rootDigest, err := dispatchMaterialDigest(dispatchHandraiseRootMessageName, root)
	require.NoError(t, err)
	member := &types.CandidateMemberRefV1{CandidatePoolSnapshotId: bytes32(0x47), Slot: 1, SlotVersion: 1, OperatorAddress: f.worker}
	ticket := &types.DispatchTicketV1{
		ServiceAuthorizationNonce: 1, SchemaVersion: 1, ChainId: chainID, TaskId: taskID[:], TaskHash: taskHash[:], SessionId: order.SessionId,
		OrderSequence: seq, BuilderAddress: builder, ReferenceHeight: issued, CandidatePoolSnapshotId: member.CandidatePoolSnapshotId,
		VrfEpoch: 1, VrfOutput: bytes32(0x65), VrfProof: bytes32(0x66), RandomnessScheme: types.DispatchRandomnessSchemeV1_DISPATCH_RANDOMNESS_SCHEME_V1_BUILDER_VRF,
		RosterHash: bytes32(0x67), HandraiseRootDigest: rootDigest[:], Target: member, AcceptDeadlineMs: 1000, InputHash: order.InputHash,
	}
	signDispatchTestMaterial(t, dispatchTicketMessageName, ticket, r.builderKey, func(s []byte) { ticket.BuilderServiceSignature = s })
	ticketHash, err := dispatchMaterialDigest(dispatchTicketMessageName, ticket)
	require.NoError(t, err)
	reject := &types.DispatchRejectV1{SchemaVersion: 1, ChainId: chainID, TaskId: taskID[:], TaskHash: taskHash[:], DispatchTicketHash: ticketHash[:], Member: member, ServiceAuthorizationNonce: 1, RejectReason: opt.reason}
	signDispatchTestMaterial(t, dispatchRejectMessageName, reject, opt.rejectKey, func(s []byte) { reject.ServiceSignature = s })
	handraise := &types.StandingHandraiseV1{
		SchemaVersion: 1, ChainId: chainID, BuilderAddress: builder, Member: member,
		Profiles:      []*types.DispatchProfileV1{{ModelId: append([]byte(nil), f.modelID...), ProfileVersion: order.ProfileVersion}},
		FreeSlotCount: opt.freeSlots, IssuedHeight: opt.handraiseFrom, ExpiryHeight: opt.handraiseTo, HandraiseNonce: 1, ServiceAuthorizationNonce: 1,
	}
	signDispatchTestMaterial(t, "task.v1.StandingHandraiseV1", handraise, r.workerKey, func(s []byte) { handraise.ServiceSignature = s })

	salt := c5Sum([]byte{byte(seq), 0x5a})
	leaf := v1ProbeLeaf(chainID, salt, order.InputHash, f.worker, order.ModelId, opt.kind)
	other := bytes32(0x0f)
	response, err := f.server.CommitProbeBatchRoot(f.at(int64(opt.rootAt)), &types.MsgCommitProbeBatchRoot{
		SlotHeight: opt.rootAt, CommitmentRoot: v1ProbeNode(leaf, other), SubmitterAddress: builder,
	})
	require.NoError(t, err)
	signed := types.SignedOrderV2{Order: order}
	return c5Case{req: &types.MsgReportProbeRefusal{
		StandingHandraise: handraise, ProbeTicket: ticket, RootId: response.RootId, ProbeKind: opt.kind, Salt: salt,
		MerkleProof: [][]byte{other}, WorkerReject: reject, SignedProbeOrder: &signed, BoundHandraiseRoot: root, SubmitterAddress: builder,
	}}
}

func c5Sum(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

func (r *c5Refusal) report(height uint64, c c5Case) (*types.MsgReportProbeRefusalResponse, error) {
	return r.f.server.ReportProbeRefusal(r.f.at(int64(height)), c.req)
}

func (r *c5Refusal) ledger(t *testing.T) (types.MinerProbeRefusalState, bool) {
	t.Helper()
	ledger, err := r.f.keeper.V1C5.ProbeRefusal.Get(r.f.ctx, r.f.workerKey(t))
	if errIsNotFound(err) {
		return ledger, false
	}
	require.NoError(t, err)
	return ledger, true
}

func (r *c5Refusal) lateLedger(t *testing.T) types.WorkerV1LateLedgerState {
	t.Helper()
	ledger, err := r.f.keeper.V1C2.LateLedger.Get(r.f.ctx, r.f.workerKey(t))
	if errIsNotFound(err) {
		return ledger
	}
	require.NoError(t, err)
	return ledger
}

// ---- MsgReportProbeRefusal ---------------------------------------------------

func TestV1C5ThreeRefusalsInTheWindowCountAsOneLateSubmission(t *testing.T) {
	r := newC5Refusal(t)
	bond := r.f.st.c2.bonds[r.f.worker]
	for i, issued := range []uint64{1_000, 1_200, 1_400, 1_600, 1_800} {
		c := r.refusal(t, uint64(10+i), issued, c5Options{})
		response, err := r.report(issued+2, c)
		require.NoError(t, err, "refusal %d", i)
		require.Equal(t, uint32(i+1), response.RefusalsInWindow)
		require.Equal(t, i >= 2, response.LateBooked, "refusal %d: from the third inside the window on, each one books a late submission", i)
		if i < 2 {
			require.Empty(t, r.lateLedger(t).LatePeriods, "fewer than three refusals are kept without any penalty")
		}
	}
	late := r.lateLedger(t).LatePeriods
	require.Len(t, late, 3, "the third, fourth and fifth refusal each book one late submission, never merged per period")
	require.Equal(t, late[0].Period, late[2].Period, "all three fell in one settlement period")
	require.False(t, late[0].Charged, "the first late entries in 7 days are free")
	require.False(t, late[1].Charged)
	require.True(t, late[2].Charged, "the third late entry is charged")
	for _, entry := range late {
		require.True(t, entry.ProbeRefusal)
	}
	charged := bond * uint64(r.f.v1Params.Verification.AnchorTimeoutSlashBps) / uint64(types.BasisPointsMaximum)
	require.Equal(t, bond-charged, r.f.st.c2.bonds[r.f.worker], "5% of the bond for the charged entry")
	ledger, found := r.ledger(t)
	require.True(t, found)
	require.Len(t, ledger.Entries, 5)
	// The same order cannot be reported twice, by its salt or by its task.
	again := r.refusal(t, 14, 1_800, c5Options{})
	_, err := r.report(1_802, again)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	// A late material of the same period is still its own entry.
	require.NoError(t, r.f.keeper.v1ChargeLateSubmission(r.f.at(1_900), r.f.v1Params, types.MaterialLockState{Worker: r.f.worker, LatePeriod: late[0].Period}, types.NewTaskKey(bytes32(0x99)), 1_900))
	require.Len(t, r.lateLedger(t).LatePeriods, 4, "a booked refusal never absorbs a late material of its period")
}

func TestV1C5RefusalOfAnUnadmissibleOrderIsRefused(t *testing.T) {
	r := newC5Refusal(t)
	r.f.keeper.testV1ProbeOrderAdmission = nil
	r.f.server = msgServer{k: r.f.keeper}
	// Everything else is in order, but the probe order's session is not on
	// chain, so the chain would not have admitted it.
	_, err := r.report(1_001, r.refusal(t, 90, 1_000, c5Options{}))
	require.ErrorIs(t, err, types.ErrInvalidProbeRefusal)
	require.ErrorContains(t, err, "would not be admitted")
	_, found := r.ledger(t)
	require.False(t, found)
}

func TestV1C5CapacityAndOperatingRejectsAreNeverRefusals(t *testing.T) {
	r := newC5Refusal(t)
	for i, reason := range []types.DispatchRejectReasonV1{
		types.DispatchRejectReasonV1_DISPATCH_REJECT_REASON_V1_NO_CAPACITY,
		types.DispatchRejectReasonV1_DISPATCH_REJECT_REASON_V1_PROFILE_UNAVAILABLE,
		types.DispatchRejectReasonV1_DISPATCH_REJECT_REASON_V1_LIABILITY_EXHAUSTED,
		types.DispatchRejectReasonV1_DISPATCH_REJECT_REASON_V1_EXPIRED,
	} {
		c := r.refusal(t, uint64(20+i), 2_000+uint64(i)*10, c5Options{reason: reason})
		_, err := r.report(2_001+uint64(i)*10, c)
		require.ErrorIs(t, err, types.ErrInvalidProbeRefusal, "reason %v", reason)
	}
	_, found := r.ledger(t)
	require.False(t, found, "a refused report writes nothing")
	require.Empty(t, r.lateLedger(t).LatePeriods)
}

func TestV1C5RefusalReportIsRefusedWithoutItsProofs(t *testing.T) {
	r := newC5Refusal(t)
	issued := uint64(3_000)
	cases := map[string]func(t *testing.T) (uint64, c5Case){
		"reject signed by another key": func(t *testing.T) (uint64, c5Case) {
			return issued + 1, r.refusal(t, 30, issued, c5Options{rejectKey: r.otherKey})
		},
		"handraise expired at the issue height": func(t *testing.T) (uint64, c5Case) {
			return issued + 1, r.refusal(t, 31, issued, c5Options{handraiseFrom: issued - 100, handraiseTo: issued})
		},
		"handraise issued after the order": func(t *testing.T) (uint64, c5Case) {
			return issued + 1, r.refusal(t, 32, issued, c5Options{handraiseFrom: issued + 1, handraiseTo: issued + 100})
		},
		"no free slot": func(t *testing.T) (uint64, c5Case) {
			c := r.refusal(t, 33, issued, c5Options{})
			c.req.StandingHandraise.FreeSlotCount = 0
			signDispatchTestMaterial(t, "task.v1.StandingHandraiseV1", c.req.StandingHandraise, r.workerKey, func(s []byte) { c.req.StandingHandraise.ServiceSignature = s })
			return issued + 1, c
		},
		"probe root committed after the issue height": func(t *testing.T) (uint64, c5Case) {
			return issued + 2, r.refusal(t, 34, issued, c5Options{rootAt: issued + 1})
		},
		"handraise root too old": func(t *testing.T) (uint64, c5Case) {
			return issued + 1, r.refusal(t, 35, issued, c5Options{handraiseRoot: issued - 3})
		},
		"report after the record deadline": func(t *testing.T) (uint64, c5Case) {
			return issued + r.f.v1Params.Dispatch.RecordDeadlineBlocks + 1, r.refusal(t, 36, issued, c5Options{})
		},
		"wrong probe kind": func(t *testing.T) (uint64, c5Case) {
			c := r.refusal(t, 37, issued, c5Options{})
			c.req.ProbeKind = types.ProbeKindV1_PROBE_KIND_V1_GRAY_WATCH
			return issued + 1, c
		},
		"backup ticket": func(t *testing.T) (uint64, c5Case) {
			c := r.refusal(t, 38, issued, c5Options{})
			c.req.ProbeTicket.Rank = 1
			signDispatchTestMaterial(t, dispatchTicketMessageName, c.req.ProbeTicket, r.builderKey, func(s []byte) { c.req.ProbeTicket.BuilderServiceSignature = s })
			return issued + 1, c
		},
		"order of another task": func(t *testing.T) (uint64, c5Case) {
			c := r.refusal(t, 39, issued, c5Options{})
			c.req.SignedProbeOrder.Order.OrderSequence++
			return issued + 1, c
		},
		"submitted by the Worker": func(t *testing.T) (uint64, c5Case) {
			c := r.refusal(t, 40, issued, c5Options{})
			c.req.SubmitterAddress = r.f.worker
			return issued + 1, c
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			height, c := build(t)
			_, err := r.report(height, c)
			require.Error(t, err)
		})
	}
	_, found := r.ledger(t)
	require.False(t, found)

	// An outage at the issue height excuses the Worker.
	c := r.refusal(t, 41, issued+50, c5Options{})
	clock, found, err := r.f.keeper.v1Clock(r.f.ctx)
	require.NoError(t, err)
	require.True(t, found)
	clock.ManualOutageActive, clock.ManualOutageExpiresHeight = true, issued+100
	require.NoError(t, r.f.keeper.V1.OutageClock.Set(r.f.ctx, clock))
	_, err = r.report(issued+51, c)
	require.ErrorIs(t, err, types.ErrInvalidProbeRefusal)
	clock.ManualOutageActive = false
	require.NoError(t, r.f.keeper.V1.OutageClock.Set(r.f.ctx, clock))
	_, err = r.report(issued+51, c)
	require.NoError(t, err, "the same report after the outage ended counts")
}

func TestV1C5RefusalsOutsideTheWindowDoNotAddUp(t *testing.T) {
	r := newC5Refusal(t)
	window := r.f.v1Params.Verification.ProbeRefusalWindowBlocks
	first := uint64(1_000)
	_, err := r.report(first+1, r.refusal(t, 50, first, c5Options{}))
	require.NoError(t, err)
	second := first + window - 100
	_, err = r.report(second+1, r.refusal(t, 51, second, c5Options{}))
	require.NoError(t, err)
	// The third comes when the first has left the window.
	late := first + window + 5
	response, err := r.report(late+1, r.refusal(t, 52, late, c5Options{}))
	require.NoError(t, err)
	require.False(t, response.LateBooked)
	require.Equal(t, uint32(2), response.RefusalsInWindow)
	require.Empty(t, r.lateLedger(t).LatePeriods)
	ledger, _ := r.ledger(t)
	require.Len(t, ledger.Entries, 2, "the expired refusal left the ledger")

	// The fault ledger prune removes the rest once they leave the window.
	require.NoError(t, r.f.keeper.v1PruneProbeRefusals(r.f.ctx, r.f.workerKey(t), late+window+1, r.f.v1Params))
	_, found := r.ledger(t)
	require.False(t, found)
}

func TestV1C5BookedRefusalsExtendTheReviewAndCloseItsGate(t *testing.T) {
	r := newC5Refusal(t)
	f := r.f
	require.NoError(t, f.keeper.v1OpenGrayReview(f.at(100), f.v1Params, f.workerKey(t), f.worker, f.modelID, 100))
	review, _ := f.grayReview(t)
	review.UnbondGateReleased = true
	require.NoError(t, f.keeper.V1C2.GrayReview.Set(f.ctx, v1ModelPair(f.workerKey(t), f.modelID), review))
	require.NoError(t, f.keeper.V1C2.GrayReviewDue.Remove(f.ctx, collections.Join3(review.DeadlineHeight, f.workerKey(t), types.Hash32Key(f.modelID))))
	f.closeFixtureAudit(t)
	escalation := f.openEscalation(t, 1, 499_000)
	require.NotZero(t, escalation.PhaseDeadlineHeight)
	for i, issued := range []uint64{500_000, 500_010, 500_020} {
		_, err := r.report(issued+1, r.refusal(t, uint64(60+i), issued, c5Options{}))
		require.NoError(t, err)
	}
	moved, active := f.escalation(t)
	require.True(t, active)
	require.Equal(t, escalation.PhaseDeadlineHeight+f.v1Params.Verification.ProbeRefusalWindowBlocks, moved.PhaseDeadlineHeight, "the escalation phase is extended")
	require.Equal(t, escalation.DrawnOrders, moved.DrawnOrders, "refusals never count as escalation orders")
	extended, _ := f.grayReview(t)
	require.False(t, extended.UnbondGateReleased, "the released gate is closed again")
	require.Equal(t, 500_021+f.v1Params.Verification.ProbeRefusalWindowBlocks, extended.DeadlineHeight)
	has, err := f.keeper.V1C2.GrayReviewDue.Has(f.ctx, collections.Join3(extended.DeadlineHeight, f.workerKey(t), types.Hash32Key(f.modelID)))
	require.NoError(t, err)
	require.True(t, has)
	require.Equal(t, review.CompletedProbes, extended.CompletedProbes, "refusals never count as probes")
}

func TestV1C5RefusalNeedsTheV1Protocol(t *testing.T) {
	r := newC5Refusal(t)
	c := r.refusal(t, 70, 1_000, c5Options{})
	params := r.f.v1Params
	params.Verification.V1ProtocolEnabled = false
	require.NoError(t, r.f.keeper.Params.Set(r.f.ctx, params))
	_, err := r.report(1_001, c)
	require.ErrorIs(t, err, types.ErrV1ProtocolDisabled)
}

// ---- gate and probe root retention (C2 第三轮保留事项「新 2」) ------------------

func TestV1C5DrawPushesTheGatePastTheLifeCap(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	v := f.v1Params.Verification
	gate, err := f.keeper.V1C2.Gate.Get(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	require.Equal(t, 5+v.ProbeRootTtlBlocks+v.MaxAuditLifecycleBlocks, gate, "the dispatch at 5 sets the gate")
	f.sample(t)
	draw := f.meta(t).DrawHeight
	gate, err = f.keeper.V1C2.Gate.Get(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	require.Equal(t, draw+v.MaxAuditLifecycleBlocks+v.ProbeRootTtlBlocks, gate, "the draw pushes the gate to its life cap plus ttl")
	due, err := f.keeper.V1C2.GateDue.Has(f.ctx, collections.Join(gate, f.workerKey(t)))
	require.NoError(t, err)
	require.True(t, due)
}

func TestV1C5ProbeRootOutlivesTheGateOfEveryTaskItCovers(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	v := f.v1Params.Verification
	// A root committed at 4 covers orders issued in [4, 4 + ttl].
	response, err := f.server.CommitProbeBatchRoot(f.at(4), &types.MsgCommitProbeBatchRoot{SlotHeight: 4, CommitmentRoot: bytes32(0x5c), SubmitterAddress: f.builders[0]})
	require.NoError(t, err)
	root, err := f.keeper.V1C2.ProbeRoot.Get(f.ctx, response.RootId)
	require.NoError(t, err)
	prune, overflow := v1ProbeRootPruneHeight(root.ValidUntilHeight, f.v1Params)
	require.False(t, overflow)
	require.Equal(t, root.ValidUntilHeight+v.MaxAuditLifecycleBlocks+2*v.ProbeRootTtlBlocks, prune)
	has, err := f.keeper.V1C2.ProbeRootPruneDue.Has(f.ctx, collections.Join(prune, response.RootId))
	require.NoError(t, err)
	require.True(t, has)

	// A task issued at 4 and drawn within ttl: its last reveal is before prune.
	require.NoError(t, f.keeper.DispatchRecord.Set(f.ctx, f.taskKey, dispatchRecordAt(f.taskID, 4)))
	meta := f.meta(t)
	meta.DrawHeight = 4 + v.ProbeRootTtlBlocks
	require.NoError(t, f.keeper.v1C5OnTaskSampled(f.ctx, meta))
	held, err := f.keeper.v1ProbeRootHeldUntil(f.ctx, root.CommittedHeight, root.ValidUntilHeight)
	require.NoError(t, err)
	require.Zero(t, held, "no hold is needed")
	require.LessOrEqual(t, meta.DrawHeight+v.MaxAuditLifecycleBlocks+v.ProbeRootTtlBlocks, prune)

	// A long task issued at 4 and drawn at 10,000: the root is held.
	meta.DrawHeight = 10_000
	require.NoError(t, f.keeper.v1C5OnTaskSampled(f.ctx, meta))
	gate := 10_000 + v.MaxAuditLifecycleBlocks + v.ProbeRootTtlBlocks
	held, err = f.keeper.v1ProbeRootHeldUntil(f.ctx, root.CommittedHeight, root.ValidUntilHeight)
	require.NoError(t, err)
	require.Equal(t, gate, held)
	gateNow, err := f.keeper.V1C2.Gate.Get(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	require.Equal(t, gate, gateNow)

	// At its regular prune height the root is deferred, not pruned.
	require.NoError(t, f.keeper.v1PruneProbeRoots(f.at(int64(prune)), prune, 32))
	_, err = f.keeper.V1C2.ProbeRoot.Get(f.ctx, response.RootId)
	require.NoError(t, err, "the held root is kept")
	has, err = f.keeper.V1C2.ProbeRootPruneDue.Has(f.ctx, collections.Join(gate, response.RootId))
	require.NoError(t, err)
	require.True(t, has, "the prune moved to the end of the hold")
	// At the gate it goes, and the hold with it.
	require.NoError(t, f.keeper.v1PruneProbeRoots(f.at(int64(gate)), gate, 32))
	require.NoError(t, f.keeper.v1PruneProbeRootHolds(f.at(int64(gate)), gate, 32))
	_, err = f.keeper.V1C2.ProbeRoot.Get(f.ctx, response.RootId)
	require.True(t, errIsNotFound(err))
	held, err = f.keeper.v1ProbeRootHeldUntil(f.ctx, root.CommittedHeight, root.ValidUntilHeight)
	require.NoError(t, err)
	require.Zero(t, held)
}

func TestV1C5ProbeRootsCadenceAndBlindedEmptyRoots(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	chainID := sdkChainID(f.ctx)
	// The Builder commits a root every probe_root_cadence_blocks, a blinded
	// empty root when it has no probe: the chain stores both alike.
	cadence := f.v1Params.Verification.ProbeRootCadenceBlocks
	require.Equal(t, uint64(5), cadence)
	var last uint64
	for slot := uint64(100); slot <= 150; slot += cadence {
		nonce := c5Sum(binary.BigEndian.AppendUint64(nil, slot))
		preimage := append([]byte(types.V1EmptyProbeRootTag), []byte(chainID)...)
		preimage = binary.BigEndian.AppendUint64(preimage, slot)
		empty := c5Sum(append(preimage, nonce...))
		response, err := f.server.CommitProbeBatchRoot(f.at(int64(slot)), &types.MsgCommitProbeBatchRoot{SlotHeight: slot, CommitmentRoot: empty, SubmitterAddress: f.builders[0]})
		require.NoError(t, err)
		require.Greater(t, response.RootId, last)
		last = response.RootId
	}
	// The cadence is at most 5 blocks while V1 is on.
	for _, bad := range []uint64{0, 6, 100} {
		params := f.v1Params
		params.Verification.ProbeRootCadenceBlocks = bad
		require.Error(t, params.Validate(), "cadence %d", bad)
	}
	// Only a Task Builder commits roots, and only while V1 is on.
	_, err := f.server.CommitProbeBatchRoot(f.at(200), &types.MsgCommitProbeBatchRoot{SlotHeight: 200, CommitmentRoot: bytes32(1), SubmitterAddress: f.worker})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
}

// ---- genesis -----------------------------------------------------------------

func TestV1C5GenesisRoundTrip(t *testing.T) {
	r := newC5Refusal(t)
	f := r.f
	_, err := r.report(1_001, r.refusal(t, 80, 1_000, c5Options{}))
	require.NoError(t, err)
	require.NoError(t, f.keeper.v1HoldProbeRoots(f.ctx, 9_000, 400_000))
	var exported types.GenesisState
	require.NoError(t, f.keeper.exportV1Genesis(f.ctx, &exported))
	require.NotNil(t, exported.V1Consequences)
	require.NotNil(t, exported.V1Consequences.V1Probe)
	probe := exported.V1Consequences.V1Probe
	require.Len(t, probe.MinerProbeRefusals, 1)
	require.Len(t, probe.ProbeRootHolds, 1)
	require.NoError(t, types.ValidateV1C5Genesis(*probe))

	g, _ := newV1C2Fixture(t)
	require.NoError(t, g.keeper.initV1C5Genesis(g.ctx, exported))
	var again types.GenesisState
	require.NoError(t, g.keeper.exportV1C5Genesis(g.ctx, &again))
	require.Equal(t, probe.String(), again.V1Consequences.V1Probe.String(), "export, import, export is a fixed point")
	has, err := g.keeper.V1C5.ProbeRootHoldDue.Has(g.ctx, collections.Join(uint64(400_000), uint64(9_000)/types.V1ProbeRootHoldBucketBlocks))
	require.NoError(t, err)
	require.True(t, has, "the hold index is rebuilt")

	bad := *probe
	bad.ProbeRootHolds = append(bad.ProbeRootHolds, bad.ProbeRootHolds[0])
	require.Error(t, types.ValidateV1C5Genesis(bad), "a repeated bucket")
	bad = *probe
	bad.MinerProbeRefusals = []types.MinerProbeRefusalState{{Worker: f.worker}}
	require.Error(t, types.ValidateV1C5Genesis(bad), "an empty ledger")
}

func TestV1C5OffWritesNothing(t *testing.T) {
	f := newAnchorOnlyFixture(t, 1_000_000, false)
	var genesis types.GenesisState
	require.NoError(t, f.keeper.exportV1C5Genesis(f.ctx, &genesis))
	require.Nil(t, genesis.V1Consequences)
	_, err := msgServer{k: f.keeper}.ReportProbeRefusal(f.ctx, &types.MsgReportProbeRefusal{})
	require.Error(t, err)
}

// ---- cross-language vectors (wire testdata/v1/task/probe_commitment_v1.json) --

func TestV1C5ProbeCommitmentMatchesTheWireVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "probe_commitment_v1.json"))
	require.NoError(t, err)
	var fixture struct {
		Vectors []struct {
			Name   string `json:"name"`
			Domain string `json:"domain"`
			Fields []struct {
				Name  string `json:"name"`
				Hex   string `json:"hex"`
				UTF8  string `json:"utf8"`
				Value uint64 `json:"value"`
			} `json:"fields"`
			DigestHex string `json:"digest_hex"`
		} `json:"vectors"`
		ProbeTree struct {
			Leaves []string   `json:"leaf_digests_hex"`
			Root   string     `json:"probe_root_hex"`
			Proofs [][]string `json:"proofs_hex"`
		} `json:"probe_tree"`
		EmptyRoot struct {
			ChainID string `json:"chain_id"`
			Slot    uint64 `json:"slot_height"`
			Nonce   string `json:"blinding_nonce_hex"`
			Want    string `json:"expected_hex"`
		} `json:"empty_root"`
	}
	require.NoError(t, json.Unmarshal(raw, &fixture))
	h := func(s string) []byte {
		b, err := hex.DecodeString(s)
		require.NoError(t, err)
		return b
	}
	counted := map[string]int{}
	for _, vector := range fixture.Vectors {
		field := map[string]int{}
		for i, f := range vector.Fields {
			field[f.Name] = i
		}
		get := func(name string) []byte { return h(vector.Fields[field[name]].Hex) }
		var got []byte
		switch vector.Domain {
		case types.V1ProbeLeafDomain:
			// The real producer of the Task Keeper's reveal and refusal checks.
			got = v1ProbeLeaf(vector.Fields[field["chain_id"]].UTF8, get("probe_salt"), get("input_hash"),
				vector.Fields[field["target_worker"]].UTF8, get("model_id"), types.ProbeKindV1(vector.Fields[field["probe_kind"]].Value))
		case types.V1ProbeNodeDomain:
			got = v1ProbeNode(get("upper_child"), get("lower_child"))
		case types.V1ProbeBatchSetDomain:
			got = v1ProbeHash(types.V1ProbeBatchSetDomain, []byte(vector.Fields[0].UTF8), []byte(vector.Fields[1].UTF8), get("model_id"),
				shared.Uint32BE(uint32(vector.Fields[3].Value)), shared.Uint64BE(vector.Fields[4].Value), shared.Uint32BE(uint32(vector.Fields[5].Value)), get("merkle_root"))
		default:
			t.Fatalf("unexpected domain %s", vector.Domain)
		}
		require.Equal(t, vector.DigestHex, hex.EncodeToString(got), vector.Name)
		counted[vector.Domain]++
	}
	require.Len(t, counted, 3)
	for i, leaf := range fixture.ProbeTree.Leaves {
		path := make([][]byte, len(fixture.ProbeTree.Proofs[i]))
		for j, sibling := range fixture.ProbeTree.Proofs[i] {
			path[j] = h(sibling)
		}
		require.Equal(t, fixture.ProbeTree.Root, hex.EncodeToString(v1ProbeRootOf(h(leaf), path)), "path %d", i)
	}
	preimage := append([]byte(types.V1EmptyProbeRootTag), []byte(fixture.EmptyRoot.ChainID)...)
	preimage = binary.BigEndian.AppendUint64(preimage, fixture.EmptyRoot.Slot)
	require.Equal(t, fixture.EmptyRoot.Want, hex.EncodeToString(c5Sum(append(preimage, h(fixture.EmptyRoot.Nonce)...))))
	require.True(t, bytes.Equal(v1ProbeNode(bytes32(1), bytes32(2)), v1ProbeNode(bytes32(2), bytes32(1))), "the node sorts its children")
}

func dispatchRecordAt(taskID []byte, issued uint64) internaltypes.DispatchRecordStoreState {
	return internaltypes.DispatchRecordStoreState{TaskId: append([]byte(nil), taskID...), EarliestSubmitHeight: issued}
}

// A probe drawn after its dispatch keeps its reveal open through its life
// cap: the gate judged at the old dispatch-based height would have refused it.
func TestV1C5RevealAfterTheDispatchGateStillCounts(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	v := f.v1Params.Verification
	require.NoError(t, f.keeper.v1OpenGrayReview(f.at(3), f.v1Params, f.workerKey(t), f.worker, f.modelID, 3))
	rootID, path, salt := f.gradeFixtureTaskAsProbe(t, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, gray)
	oldGate := 5 + v.ProbeRootTtlBlocks + v.MaxAuditLifecycleBlocks
	require.NoError(t, f.keeper.v1ProcessGates(f.at(int64(oldGate)), oldGate, 16))
	holds, err := f.keeper.v1GateHolds(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	require.True(t, holds, "the draw moved the gate past the dispatch-based height")
	require.NoError(t, f.reveal(oldGate+1, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, rootID, salt, path))
	review, _ := f.grayReview(t)
	require.Equal(t, uint32(1), review.BadProbes)
	// A PASS probe is never revealed (C2 §6.3 第 4 条), whatever the gate.
	g, _ := newV1C2Fixture(t)
	rootID, path, salt = g.gradeFixtureTaskAsProbe(t, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, pass)
	require.Equal(t, codes.FailedPrecondition, status.Code(g.reveal(50, types.ProbeKindV1_PROBE_KIND_V1_GRAY_REVIEW, rootID, salt, path)))
}

// C5-6: the hold decision uses the shortest retention any root was committed
// with, not the task's frozen parameters, and every root records its own prune
// height.
func TestV1C5HoldUsesTheRetentionRootsWereCommittedWith(t *testing.T) {
	f, _ := newV1C2Fixture(t)
	v := f.v1Params.Verification
	response, err := f.server.CommitProbeBatchRoot(f.at(4), &types.MsgCommitProbeBatchRoot{SlotHeight: 4, CommitmentRoot: bytes32(0x5d), SubmitterAddress: f.builders[0]})
	require.NoError(t, err)
	root, err := f.keeper.V1C2.ProbeRoot.Get(f.ctx, response.RootId)
	require.NoError(t, err)
	require.Equal(t, root.ValidUntilHeight+v.MaxAuditLifecycleBlocks+2*v.ProbeRootTtlBlocks, root.PruneHeight)
	floor, err := f.keeper.V1C5.RootRetentionFloor.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, root.PruneHeight-root.ValidUntilHeight, floor)

	require.NoError(t, f.keeper.DispatchRecord.Set(f.ctx, f.taskKey, dispatchRecordAt(f.taskID, 4)))
	meta := f.meta(t)
	meta.DrawHeight = 4 + v.ProbeRootTtlBlocks
	// A root committed earlier under a shorter life cap: a hold is needed even
	// though the task's own parameters say the roots would last.
	require.NoError(t, f.keeper.v1NoteProbeRootRetention(f.ctx, floor-1_000))
	require.NoError(t, f.keeper.v1C5OnTaskSampled(f.ctx, meta))
	held, err := f.keeper.v1ProbeRootHeldUntil(f.ctx, 4, 4)
	require.NoError(t, err)
	require.Equal(t, meta.DrawHeight+v.MaxAuditLifecycleBlocks+v.ProbeRootTtlBlocks, held)
	// The floor never rises.
	require.NoError(t, f.keeper.v1NoteProbeRootRetention(f.ctx, floor))
	again, err := f.keeper.V1C5.RootRetentionFloor.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, floor-1_000, again)
}

// N2: at most three refusal slashes inside one probe_refusal_window_blocks
// (15% at 5% each); later refusals in the window pause the Worker's dispatch
// until the oldest slash leaves the window, and leave its bond alone.
func TestV1C5RefusalSlashesAreCappedPerWindowThenDispatchPauses(t *testing.T) {
	r := newC5Refusal(t)
	f := r.f
	window := f.v1Params.Verification.ProbeRefusalWindowBlocks
	issue := func(i int) uint64 { return 10_000 + uint64(i)*100 }
	var firstSlash uint64
	for i := 0; i < 7; i++ {
		_, err := r.report(issue(i)+1, r.refusal(t, uint64(100+i), issue(i), c5Options{}))
		require.NoError(t, err, "refusal %d", i)
		if i == 4 {
			firstSlash = issue(i) + 1
		}
	}
	// Refusals 3-7 booked: two free, then three slashes.
	charged := 0
	for _, entry := range r.lateLedger(t).LatePeriods {
		if entry.Charged {
			charged++
		}
	}
	require.Equal(t, 3, charged)
	bond := f.st.c2.bonds[f.worker]
	require.False(t, f.pausedFor(hubtypes.WorkerPauseReasonPendingCheat))
	// The eighth refusal in the window: no slash, a dispatch pause.
	response, err := r.report(issue(7)+1, r.refusal(t, 107, issue(7), c5Options{}))
	require.NoError(t, err)
	require.True(t, response.LateBooked)
	require.Equal(t, bond, f.st.c2.bonds[f.worker], "the bond is not slashed a fourth time in the window")
	require.True(t, f.pausedFor(hubtypes.WorkerPauseReasonPendingCheat), "the Worker is paused instead")
	until, err := f.keeper.V1C2.Jail.Get(f.ctx, f.workerKey(t))
	require.NoError(t, err)
	require.Equal(t, firstSlash+window, until, "until the oldest slash leaves the window")
	late := r.lateLedger(t).LatePeriods
	require.False(t, late[len(late)-1].Charged)
	// The pause lifts at that height.
	require.NoError(t, f.keeper.v1ProcessJailEnds(f.at(int64(until)), until, 16))
	require.False(t, f.pausedFor(hubtypes.WorkerPauseReasonPendingCheat))
}
