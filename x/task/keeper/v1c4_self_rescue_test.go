package keeper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/TrueOpen/wire/dispatch"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// ---- C4 fixture: a Task Builder service key and the Worker's service address

const c4Nonce = uint64(3)

// c4Hub is the C2 Hub stub with the selected Task Builder's service key (current
// generation and, optionally, the previous one) and the winner Worker's
// current Cortex service address.
type c4Hub struct {
	v1HubStub
	builder       string
	snapshot      hubtypes.CurrentServiceKeySnapshot
	worker        string
	workerService string
}

func (h c4Hub) GetDispatchServiceProofKey(ctx context.Context, role shared.ParticipantType, operator string) (hubtypes.CurrentServiceKeySnapshot, error) {
	if role == shared.ParticipantType_PARTICIPANT_TYPE_BUILDER && operator == h.builder {
		return h.snapshot, nil
	}
	return h.v1HubStub.GetDispatchServiceProofKey(ctx, role, operator)
}

func (h c4Hub) GetCurrentServiceKey(ctx context.Context, participantType, operator string) (hubtypes.CurrentServiceKeySnapshot, error) {
	if participantType == shared.ParticipantTypeCortexNode && operator == h.worker {
		return hubtypes.CurrentServiceKeySnapshot{
			ParticipantType: participantType, OperatorAddress: operator, ServiceAddress: h.workerService,
			AuthorizationNonce: 1, Status: hubtypes.ServiceKeyStatusActive,
		}, nil
	}
	return h.v1HubStub.GetCurrentServiceKey(ctx, participantType, operator)
}

type c4Fixture struct {
	*v1Fixture
	panel   *v1TestPanel
	hub     c4Hub
	key     *secp.PrivateKey
	service string
}

func c4PrivateKey(label string) *secp.PrivateKey {
	seed := sha256.Sum256([]byte(label))
	return secp.PrivKeyFromBytes(seed[:])
}

func newC4Fixture(t *testing.T) *c4Fixture {
	t.Helper()
	f, panel := newV1C2Fixture(t)
	key := c4PrivateKey("c4 task builder service key")
	service := v1TestAddress(0xc4)
	hub := c4Hub{
		v1HubStub: f.keeper.hubKeeper.(v1HubStub), builder: f.builders[0], worker: f.worker, workerService: service,
		snapshot: hubtypes.CurrentServiceKeySnapshot{
			ParticipantType: shared.ParticipantTypeBuilder, OperatorAddress: f.builders[0],
			ServicePubkey: hex.EncodeToString(key.PubKey().SerializeCompressed()), AuthorizationNonce: c4Nonce,
			Status: hubtypes.ServiceKeyStatusActive,
		},
	}
	c := &c4Fixture{v1Fixture: f, panel: panel, key: key, service: service}
	c.setHub(hub)
	return c
}

func (c *c4Fixture) setHub(hub c4Hub) {
	c.hub = hub
	c.keeper.hubKeeper = hub
	c.server = msgServer{k: c.keeper}
}

func (c *c4Fixture) chainID() string { return sdk.UnwrapSDKContext(c.ctx).ChainID() }

func (c *c4Fixture) receipt(hint uint64, bundle byte, reupload bool) types.SignedMaterialReceiptV1 {
	return types.SignedMaterialReceiptV1{
		SchemaVersion: 1, ChainId: c.chainID(), TaskId: append([]byte(nil), c.taskID...), MaterialBundleHash: bytes32(bundle),
		MaterialSizeBytes: 1024, DcId: "eu-ams-dc1", ReceivedHeightHint: hint, BuilderUnixMs: 1765700000000,
		IsReupload: reupload, BuilderOperatorAddress: c.builders[0], ServiceAuthorizationNonce: c4Nonce,
		LockedVersionId: "3a1f0c", AuditKeyFingerprint: bytes32(0x4b),
	}
}

func signReceipt(t *testing.T, key *secp.PrivateKey, receipt types.SignedMaterialReceiptV1) types.SignedMaterialReceiptV1 {
	t.Helper()
	digest, err := types.SignedMaterialReceiptSigningDigest(receipt)
	require.NoError(t, err)
	receipt.BuilderServiceSignature = dispatch.SignDigest(key, digest)
	return receipt
}

func (c *c4Fixture) rescue(height uint64, receipt types.SignedMaterialReceiptV1) (shared.MutationStatusV1, error) {
	return c.rescueAs(height, c.service, receipt)
}

func (c *c4Fixture) rescueAs(height uint64, submitter string, receipt types.SignedMaterialReceiptV1) (shared.MutationStatusV1, error) {
	response, err := c.server.SubmitSignedMaterialReceipt(c.at(int64(height)), &types.MsgSubmitSignedMaterialReceipt{
		Receipt: receipt, SubmitterAddress: submitter,
	})
	if err != nil {
		return shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, err
	}
	return response.Status, nil
}

func requireCode(t *testing.T, err error, code codes.Code, msg string) {
	t.Helper()
	require.Error(t, err, msg)
	require.Equal(t, code, status.Code(err), "%s: %v", msg, err)
}

// ---- digest ------------------------------------------------------------------

// The node producer reproduces the two Wire vectors from their own typed
// inputs: auditmaterial.ReceiptDigestVectorHex and the published
// task_v1_signedmaterialreceiptv1 row of testdata/v1/task/dispatch_v1.json.
func TestV1C4ReceiptDigestMatchesTheWireVectors(t *testing.T) {
	task := make([]byte, 32)
	for i := range task {
		task[i] = byte(0x10 + i)
	}
	bundle := make([]byte, 32)
	for i := range bundle {
		bundle[i] = byte(0xc0 + i)
	}
	fp, err := hex.DecodeString("01b395e6510314ae7944102e5f84c481bc9febe343d6073875a7644f16f3d7a9")
	require.NoError(t, err)
	digest, err := types.SignedMaterialReceiptSigningDigest(types.SignedMaterialReceiptV1{
		SchemaVersion: 1, ChainId: "trueopen-1", TaskId: task, MaterialBundleHash: bundle, MaterialSizeBytes: 65559,
		DcId: "eu-ams-dc1", ReceivedHeightHint: 1000, BuilderUnixMs: 1765700000000, IsReupload: true,
		BuilderOperatorAddress: "trueopen1gfpyysjzgfpyysjzgfpyysjzgfpyysjzqu6mnt", ServiceAuthorizationNonce: 7,
		LockedVersionId: "3a1f", AuditKeyFingerprint: fp,
	})
	require.NoError(t, err)
	require.Equal(t, "01267b4cd313afeadba61fcd27efe25acf7ef083082a2e18c20ebbad2610c2e3", hex.EncodeToString(digest[:]))

	published, err := hex.DecodeString("14bc7aeea995cfb037517220d0e981df255def7318b07ac0cba6ad82e3ac7ccf")
	require.NoError(t, err)
	vectorBundle := sha256.Sum256([]byte("c4 vector bundle"))
	vectorFP := sha256.Sum256([]byte("c4 vector fingerprint"))
	digest, err = types.SignedMaterialReceiptSigningDigest(types.SignedMaterialReceiptV1{
		SchemaVersion: 1, ChainId: "trueopen-phase1-vector-1", TaskId: published, MaterialBundleHash: vectorBundle[:],
		MaterialSizeBytes: 65559, DcId: "eu-ams-dc1", ReceivedHeightHint: 1000, BuilderUnixMs: 1765700000000, IsReupload: true,
		BuilderOperatorAddress: "trueopen1rfjz7r3u8t65teavh5utquj3kwvsj983p3jclz", ServiceAuthorizationNonce: 1,
		LockedVersionId: "3a1f0c", AuditKeyFingerprint: vectorFP[:],
	})
	require.NoError(t, err)
	require.Equal(t, "9d2cb630ae2e3b49164f734336c6be3cf843b91f05ea0711697e8184fb86a4de", hex.EncodeToString(digest[:]))
}

// ---- admission -------------------------------------------------------------

func TestV1C4SelfRescueLocksTheFirstUploadOnce(t *testing.T) {
	c := newC4Fixture(t)
	c.sample(t)
	good := signReceipt(t, c.key, c.receipt(14, 0xa1, false))
	mutation, err := c.rescue(15, good)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, mutation)
	lock := c.lock(t)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, lock.Phase)
	require.Equal(t, bytes32(0xa1), lock.BundleHash)
	require.Equal(t, bytes32(0x4b), lock.KeyFingerprint)
	require.Equal(t, uint64(1024), lock.SizeBytes)
	require.Equal(t, c.builders[0], lock.HolderBuilder, "the receipt's signer holds the material")
	require.Equal(t, 1, c.panel.locked)

	// Replays are NOOP: the same receipt again, and the Task Builder's batch
	// for the same material.
	mutation, err = c.rescue(16, good)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, mutation)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, c.attest(t, 16, 0xa1, false))
	require.Equal(t, 1, c.panel.locked, "a replay opens no second verify window")
	// A different material is refused.
	_, err = c.rescue(16, signReceipt(t, c.key, c.receipt(15, 0xa2, false)))
	requireCode(t, err, codes.AlreadyExists, "a different first upload")
	require.Equal(t, bytes32(0xa1), c.lock(t).BundleHash)
	c.requireC2Conserved(t)
}

func TestV1C4SelfRescueAfterTheBuilderBatchIsANoop(t *testing.T) {
	c := newC4Fixture(t)
	c.sample(t)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, c.attest(t, 15, 0xa1, false))
	mutation, err := c.rescue(16, signReceipt(t, c.key, c.receipt(15, 0xa1, false)))
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, mutation)
}

func TestV1C4SelfRescueAdmissionRefusals(t *testing.T) {
	c := newC4Fixture(t)
	c.sample(t)
	base := c.receipt(14, 0xa1, false)
	other := c4PrivateKey("someone else")
	cases := []struct {
		name      string
		receipt   types.SignedMaterialReceiptV1
		submitter string
		code      codes.Code
	}{
		{"schema 2", func() types.SignedMaterialReceiptV1 { r := base; r.SchemaVersion = 2; return signReceipt(t, c.key, r) }(), "", codes.InvalidArgument},
		{"another chain", func() types.SignedMaterialReceiptV1 {
			r := base
			r.ChainId = "trueopen-other"
			return signReceipt(t, c.key, r)
		}(), "", codes.InvalidArgument},
		{"zero hint", func() types.SignedMaterialReceiptV1 {
			r := base
			r.ReceivedHeightHint = 0
			return signReceipt(t, c.key, r)
		}(), "", codes.InvalidArgument},
		{"hint ahead of the block", func() types.SignedMaterialReceiptV1 {
			r := base
			r.ReceivedHeightHint = 16
			return signReceipt(t, c.key, r)
		}(), "", codes.InvalidArgument},
		{"short fingerprint", func() types.SignedMaterialReceiptV1 {
			r := signReceipt(t, c.key, base)
			r.AuditKeyFingerprint = []byte{1}
			return r
		}(), "", codes.InvalidArgument},
		{"unsigned", base, "", codes.InvalidArgument},
		{"signed by another key", signReceipt(t, other, base), "", codes.Unauthenticated},
		{"field changed after signing", func() types.SignedMaterialReceiptV1 {
			r := signReceipt(t, c.key, base)
			r.MaterialBundleHash = bytes32(0xa9)
			return r
		}(), "", codes.Unauthenticated},
		{"key fingerprint changed after signing", func() types.SignedMaterialReceiptV1 {
			r := signReceipt(t, c.key, base)
			r.AuditKeyFingerprint = bytes32(0x4c)
			return r
		}(), "", codes.Unauthenticated},
		{"version id changed after signing", func() types.SignedMaterialReceiptV1 {
			r := signReceipt(t, c.key, base)
			r.LockedVersionId = "forged"
			return r
		}(), "", codes.Unauthenticated},
		{"another nonce", func() types.SignedMaterialReceiptV1 {
			r := base
			r.ServiceAuthorizationNonce = c4Nonce + 1
			return signReceipt(t, c.key, r)
		}(), "", codes.PermissionDenied},
		{"not a Task Builder of the task", func() types.SignedMaterialReceiptV1 {
			r := base
			r.BuilderOperatorAddress = v1TestAddress(0xbb)
			return signReceipt(t, c.key, r)
		}(), "", codes.PermissionDenied},
		{"submitted by the Worker's operator, not its service address", signReceipt(t, c.key, base), c.worker, codes.PermissionDenied},
		{"submitted by a stranger", signReceipt(t, c.key, base), v1TestAddress(0xee), codes.PermissionDenied},
	}
	for _, tc := range cases {
		submitter := tc.submitter
		if submitter == "" {
			submitter = c.service
		}
		_, err := c.rescueAs(15, submitter, tc.receipt)
		requireCode(t, err, tc.code, tc.name)
	}
	// Cross-task: a receipt signed for this task cannot lock another one, and
	// the task id is under the signature.
	cross := signReceipt(t, c.key, base)
	cross.TaskId = bytes32(0x77)
	_, err := c.rescue(15, cross)
	require.Error(t, err, "a receipt moved to an unknown task")
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_UPLOAD, c.lock(t).Phase, "nothing was locked")
	// A revoked Task Builder key signs nothing.
	hub := c.hub
	hub.snapshot.Status = hubtypes.ServiceKeyStatusRevoked
	hub.snapshot.RevokedHeight = 15
	c.setHub(hub)
	_, err = c.rescue(15, signReceipt(t, c.key, base))
	requireCode(t, err, codes.PermissionDenied, "revoked key")
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_UPLOAD, c.lock(t).Phase)
}

func TestV1C4SelfRescueAcceptsTheRotatedKeyOnlyBeforeItRetired(t *testing.T) {
	c := newC4Fixture(t)
	c.sample(t)
	old := c.key
	fresh := c4PrivateKey("c4 rotated builder key")
	hub := c.hub
	hub.snapshot.PreviousServicePubkey = old.PubKey().SerializeCompressed()
	hub.snapshot.PreviousAuthorizationNonce = c4Nonce
	hub.snapshot.PreviousRetiredHeight = 15
	hub.snapshot.ServicePubkey = hex.EncodeToString(fresh.PubKey().SerializeCompressed())
	hub.snapshot.AuthorizationNonce = c4Nonce + 1
	c.setHub(hub)
	// Received at 15, the height the old key retired: refused.
	_, err := c.rescue(16, signReceipt(t, old, c.receipt(15, 0xa1, false)))
	requireCode(t, err, codes.PermissionDenied, "signed at the retirement height")
	// Received at 14, while the old key was current: accepted.
	mutation, err := c.rescue(16, signReceipt(t, old, c.receipt(14, 0xa1, false)))
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, mutation)
}

// ---- the two phases (C2 §6.2) -----------------------------------------------

func TestV1C4SelfRescueTwoPhaseRules(t *testing.T) {
	c := newC4Fixture(t)
	c.sample(t)
	// A re-upload receipt before any re-upload was requested.
	_, err := c.rescue(15, signReceipt(t, c.key, c.receipt(14, 0xa1, true)))
	requireCode(t, err, codes.FailedPrecondition, "re-upload receipt in the first-upload phase")
	first := signReceipt(t, c.key, c.receipt(14, 0xa1, false))
	_, err = c.rescue(15, first)
	require.NoError(t, err)

	reupload := types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_CORRUPT_REUPLOAD
	require.NoError(t, c.dispute(20, reupload, bytes32(0xa1), 3, bytes32(0x4b)))
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_REUPLOAD, c.lock(t).Phase)
	require.Equal(t, uint64(20), c.lock(t).ReuploadRequestedHeight)

	// The first-upload receipt replayed in the re-upload phase.
	_, err = c.rescue(22, first)
	requireCode(t, err, codes.InvalidArgument, "first-upload receipt replayed in the re-upload phase")
	// A fresh first-upload receipt in the re-upload phase.
	_, err = c.rescue(22, signReceipt(t, c.key, c.receipt(21, 0xa2, false)))
	requireCode(t, err, codes.InvalidArgument, "first-upload receipt in the re-upload phase")
	// Height lower bound: received at or before the re-upload request.
	for _, hint := range []uint64{19, 20} {
		_, err = c.rescue(22, signReceipt(t, c.key, c.receipt(hint, 0xa2, true)))
		requireCode(t, err, codes.InvalidArgument, "re-upload receipt not newer than the request")
	}
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_REUPLOAD, c.lock(t).Phase)
	// Received after the request: accepted once.
	good := signReceipt(t, c.key, c.receipt(21, 0xa2, true))
	mutation, err := c.rescue(22, good)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, mutation)
	lock := c.lock(t)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, lock.Phase)
	require.Equal(t, bytes32(0xa2), lock.BundleHash)
	mutation, err = c.rescue(23, good)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, mutation)
	_, err = c.rescue(23, signReceipt(t, c.key, c.receipt(22, 0xa3, true)))
	requireCode(t, err, codes.AlreadyExists, "a different re-upload")
	c.requireC2Conserved(t)
}

func TestV1C4SelfRescueInTheLateWindowLiftsThePause(t *testing.T) {
	c := newC4Fixture(t)
	c.sample(t)
	due := c.lock(t).DueHeight
	c.blocks(t, 14, due)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE, c.lock(t).Phase)
	require.True(t, c.pausedFor(hubtypes.WorkerPauseReasonLateSubmission))
	mutation, err := c.rescue(due+40, signReceipt(t, c.key, c.receipt(due+39, 0xb1, false)))
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, mutation)
	lock := c.lock(t)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, lock.Phase)
	require.True(t, lock.ReuploadUsed, "after a late window only one verify window is left")
	require.False(t, c.pausedFor(hubtypes.WorkerPauseReasonLateSubmission))
	c.requireC2Conserved(t)
}

func TestV1C4SelfRescueNeedsAV1Task(t *testing.T) {
	f := newAnchorOnlyFixture(t, 1_000_000, false)
	key := c4PrivateKey("c4 task builder service key")
	receipt := types.SignedMaterialReceiptV1{
		SchemaVersion: 1, ChainId: sdk.UnwrapSDKContext(f.ctx).ChainID(), TaskId: append([]byte(nil), f.taskID...),
		MaterialBundleHash: bytes32(0xa1), MaterialSizeBytes: 1, ReceivedHeightHint: 10, BuilderOperatorAddress: f.builders[0],
		ServiceAuthorizationNonce: 1, AuditKeyFingerprint: bytes32(0x4b),
	}
	_, err := f.server.SubmitSignedMaterialReceipt(f.at(11), &types.MsgSubmitSignedMaterialReceipt{
		Receipt: signReceipt(t, key, receipt), SubmitterAddress: f.worker,
	})
	require.ErrorIs(t, err, types.ErrV1ProtocolDisabled)
}

// ---- self-rescue gas: recorded only for APPLIED, paid from the task's own
// tx fee reserve, funds conserved --------------------------------------------

func (c *c4Fixture) fundTxFeeReserve(t *testing.T, reserve uint64) {
	t.Helper()
	budget, err := c.keeper.TaskBudget.Get(c.ctx, c.taskKey)
	require.NoError(t, err)
	budget.TxFeeReserveRemaining = shared.NewAmount(reserve)
	budget.MaxReimbursableFeePerGasSnapshot = types.FeePerGasRateV1{Numerator: 1, Denominator: 1}
	budget.MaxReimbursementPerTxSnapshot = shared.NewAmount(reserve)
	budget.MaxReimbursementPerTaskSnapshot = shared.NewAmount(reserve)
	require.NoError(t, c.keeper.TaskBudget.Set(c.ctx, c.taskKey, budget))
}

func (c *c4Fixture) rescueInTx(t *testing.T, height uint64, tx string, receipt types.SignedMaterialReceiptV1, fee uint64) (shared.MutationStatusV1, error) {
	t.Helper()
	sdkCtx := sdk.UnwrapSDKContext(c.ctx).WithBlockHeight(int64(height)).WithTxBytes([]byte(tx))
	ctx := sdk.WrapSDKContext(sdkCtx)
	response, err := c.server.SubmitSignedMaterialReceipt(ctx, &types.MsgSubmitSignedMaterialReceipt{Receipt: receipt, SubmitterAddress: c.service})
	if err != nil {
		return shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, err
	}
	txHash := sha256.Sum256([]byte(tx))
	require.NoError(t, c.keeper.ApplyTaskGasReimbursementIntents(ctx, txHash[:], c.service, fee, fee))
	return response.Status, nil
}

func (c *c4Fixture) selfRescueReimbursements(t *testing.T) []types.TaskGasReimbursementV1 {
	t.Helper()
	items, err := c.keeper.collectTaskGasReimbursements(c.ctx, c.taskKey)
	require.NoError(t, err)
	var out []types.TaskGasReimbursementV1
	for _, item := range items {
		if item.ReimbursementKind == types.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_MATERIAL_SELF_RESCUE {
			out = append(out, item)
		}
	}
	return out
}

func TestV1C4SelfRescueGasIsReimbursedOnceFromTheTaskReserve(t *testing.T) {
	c := newC4Fixture(t)
	c.fundTxFeeReserve(t, 40)
	c.sample(t)
	good := signReceipt(t, c.key, c.receipt(14, 0xa1, false))
	mutation, err := c.rescueInTx(t, 15, "c4-rescue-1", good, 25)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, mutation)
	items := c.selfRescueReimbursements(t)
	require.Len(t, items, 1)
	require.Equal(t, c.service, items[0].FeePayer)
	require.Equal(t, shared.NewAmount(25), items[0].ReimbursedAmount)
	budget, err := c.keeper.TaskBudget.Get(c.ctx, c.taskKey)
	require.NoError(t, err)
	require.Equal(t, shared.NewAmount(15), budget.TxFeeReserveRemaining)

	// A NOOP replay in another transaction records nothing.
	mutation, err = c.rescueInTx(t, 16, "c4-rescue-2", good, 25)
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, mutation)
	require.Len(t, c.selfRescueReimbursements(t), 1, "a NOOP is never reimbursed")
	// A refused receipt fails the transaction and records nothing either.
	_, err = c.rescueInTx(t, 16, "c4-rescue-3", signReceipt(t, c.key, c.receipt(15, 0xa2, false)), 25)
	require.Error(t, err)
	require.Len(t, c.selfRescueReimbursements(t), 1)
	c.requireC2Conserved(t)
}

// The reimbursement is capped by the task's remaining tx fee reserve: the user
// never pays more than it reserved.
func TestV1C4SelfRescueGasIsCappedByTheReserve(t *testing.T) {
	c := newC4Fixture(t)
	c.fundTxFeeReserve(t, 10)
	c.sample(t)
	_, err := c.rescueInTx(t, 15, "c4-rescue-cap", signReceipt(t, c.key, c.receipt(14, 0xa1, false)), 1000)
	require.NoError(t, err)
	items := c.selfRescueReimbursements(t)
	require.Len(t, items, 1)
	require.Equal(t, shared.NewAmount(10), items[0].ReimbursedAmount)
	c.requireC2Conserved(t)
}

// Funds: self-rescue gas flows through settlement like any other recorded
// reimbursement; the supply, the escrow and the audit pool stay balanced for
// a passing task and for a refunded one.
func TestV1C4SelfRescueFundsAreConservedThroughSettlement(t *testing.T) {
	for _, conclusion := range []types.AuditConclusionV1{
		types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS,
		types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT,
		types.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT,
	} {
		t.Run(conclusion.String(), func(t *testing.T) {
			c := newC4Fixture(t)
			c.fundTxFeeReserve(t, 40)
			c.sample(t)
			_, err := c.rescueInTx(t, 15, "c4-rescue-funds", signReceipt(t, c.key, c.receipt(14, 0xa1, false)), 25)
			require.NoError(t, err)
			require.Len(t, c.selfRescueReimbursements(t), 1)
			outcome := V1AuditOutcome{Conclusion: conclusion}
			if conclusion != types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT {
				outcome.Fees = c.seatFees()
			}
			require.NoError(t, c.conclude(t, 60, outcome))
			require.Equal(t, conclusion, c.meta(t).Conclusion)
			c.requireC2Conserved(t)
		})
	}
}

// ---- queries ---------------------------------------------------------------

func TestV1C4AuditMaterialQuery(t *testing.T) {
	c := newC4Fixture(t)
	q := &queryServer{k: c.keeper}
	_, err := q.V1AuditMaterial(c.ctx, &types.QueryV1AuditMaterialRequest{TaskId: []byte{1}})
	requireCode(t, err, codes.InvalidArgument, "short task id")
	_, err = q.V1AuditMaterial(c.ctx, &types.QueryV1AuditMaterialRequest{TaskId: bytes32(0x77)})
	requireCode(t, err, codes.NotFound, "unknown task")

	c.sample(t)
	response, err := q.V1AuditMaterial(c.ctx, &types.QueryV1AuditMaterialRequest{TaskId: c.taskID})
	require.NoError(t, err)
	view := response.View
	require.True(t, view.AuditKnown)
	require.True(t, view.Sampled)
	require.Equal(t, c.meta(t).DrawHeight, view.DrawHeight)
	require.Equal(t, c.worker, view.Worker)
	require.True(t, view.MaterialKnown)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_UPLOAD, view.Material.Phase)

	// A drawn height's row is pruned once nothing is pending there; a
	// collecting one is served as stored.
	row := types.DrawHeightSeedState{AnchorHeight: 4242, PendingCount: 2, H1: 4244, Rand1: bytes32(0x51)}
	require.NoError(t, c.keeper.V1.DrawHeight.Set(c.ctx, 4242, row))
	seed, err := q.V1DrawHeightSeed(c.ctx, &types.QueryV1DrawHeightSeedRequest{AnchorHeight: 4242})
	require.NoError(t, err)
	require.Equal(t, row, *seed.Seed)
	_, err = q.V1DrawHeightSeed(c.ctx, &types.QueryV1DrawHeightSeedRequest{AnchorHeight: 0})
	requireCode(t, err, codes.InvalidArgument, "zero height")
	_, err = q.V1DrawHeightSeed(c.ctx, &types.QueryV1DrawHeightSeedRequest{AnchorHeight: 99_999})
	requireCode(t, err, codes.NotFound, "no seed")
}

// ---- code audit round 1 ----------------------------------------------------

// S2: with V1 on, a model must be registered as delivering audit material.
func TestV1C4DispatchAdmissionNeedsTheMaterialSupportFlag(t *testing.T) {
	c := newC4Fixture(t)
	requireRejected := func(msg string) {
		t.Helper()
		code, ok := dispatchRejectionCode(c.keeper.v1AdmitModelAudit(c.ctx, c.modelID, shared.TaskType_TASK_TYPE_CHAT))
		require.True(t, ok, msg)
		require.Equal(t, types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_MODEL_V1_AUDIT_UNSUPPORTED, code, msg)
	}
	delete(c.st.configs, string(c.modelID))
	requireRejected("a model without an audit configuration")
	c.st.configs[string(c.modelID)] = hubtypes.ModelAuditConfigState{ModelId: c.modelID}
	requireRejected("a model whose configuration does not set the flag")
	c.st.configs[string(c.modelID)] = hubtypes.ModelAuditConfigState{ModelId: c.modelID, V1AuditMaterialSupported: true}
	require.NoError(t, c.keeper.v1AdmitModelAudit(c.ctx, c.modelID, shared.TaskType_TASK_TYPE_CHAT))
	other := bytes32(0x99)
	code, ok := dispatchRejectionCode(c.keeper.v1AdmitModelAudit(c.ctx, other, shared.TaskType_TASK_TYPE_CHAT))
	require.True(t, ok)
	require.Equal(t, types.DispatchRejectCodeV1_DISPATCH_REJECT_CODE_V1_MODEL_V1_AUDIT_UNSUPPORTED, code, "another model")
}

// M1: a receipt received before the timed-out window closed is on time even
// when it reaches the chain later; one received after it is late.
func TestV1C4ReceiptReceivedBeforeTheWindowClosedIsOnTime(t *testing.T) {
	for _, late := range []bool{false, true} {
		c := newC4Fixture(t)
		c.sample(t)
		due := c.lock(t).DueHeight
		c.blocks(t, 14, due)
		lock := c.lock(t)
		require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE, lock.Phase)
		opened := lock.LateOpenedHeight
		require.NotZero(t, opened)
		hint := opened
		if late {
			hint = opened + 1
		}
		mutation, err := c.rescue(opened+30, signReceipt(t, c.key, c.receipt(hint, 0xb1, false)))
		require.NoError(t, err)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, mutation)
		lock = c.lock(t)
		require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED, lock.Phase)
		require.False(t, c.pausedFor(hubtypes.WorkerPauseReasonLateSubmission))
		ledger, err := c.keeper.V1C2.LateLedger.Get(c.ctx, c.workerKey(t))
		if late {
			require.True(t, lock.ReuploadUsed && lock.LateRecoveryUsed, "a late receipt leaves only the last verify window")
			require.NoError(t, err)
			require.Len(t, ledger.LatePeriods, 1)
		} else {
			require.False(t, lock.ReuploadUsed || lock.LateRecoveryUsed, "an on-time receipt keeps the re-upload chance")
			require.Zero(t, lock.LateOpenedHeight)
			require.True(t, err != nil || len(ledger.LatePeriods) == 0, "no late period booked")
			has, err := c.keeper.V1C2.RecentLate.Has(c.ctx, types.NewDeadlineIndexKey(opened, c.taskKey))
			require.NoError(t, err)
			require.False(t, has)
		}
		c.requireC2Conserved(t)
	}
}

// M1 applies to timed-out windows only: a late window opened because the
// re-upload was unusable is not undone by any re-upload receipt.
func TestV1C4LateWindowAfterAnUnusableReuploadStaysLate(t *testing.T) {
	c := newC4Fixture(t)
	c.sample(t)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, c.attest(t, 15, 0xa1, false))
	reupload := types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_OBJECT_CORRUPT_REUPLOAD
	require.NoError(t, c.dispute(20, reupload, bytes32(0xa1), 3, bytes32(0x4b)))
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, c.attest(t, 22, 0xa2, true))
	require.NoError(t, c.dispute(30, reupload, bytes32(0xa2), 2, bytes32(0x4b)))
	lock := c.lock(t)
	require.Equal(t, types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_AWAITING_LATE, lock.Phase)
	require.Equal(t, lock.ReuploadRequestedHeight, lock.LateOpenedHeight)
	mutation, err := c.rescue(32, signReceipt(t, c.key, c.receipt(31, 0xa3, true)))
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, mutation)
	lock = c.lock(t)
	require.True(t, lock.LateRecoveryUsed && lock.ReuploadUsed, "the late window stays")
}

// M2: a generation retired by a revocation signs no material receipt.
func TestV1C4SelfRescueRefusesARevokedThenRotatedKey(t *testing.T) {
	c := newC4Fixture(t)
	c.sample(t)
	old := c.key
	fresh := c4PrivateKey("c4 rotated builder key")
	hub := c.hub
	hub.snapshot.PreviousServicePubkey = old.PubKey().SerializeCompressed()
	hub.snapshot.PreviousAuthorizationNonce = c4Nonce
	hub.snapshot.PreviousRetiredHeight = 15
	hub.snapshot.PreviousRevoked = true
	hub.snapshot.ServicePubkey = hex.EncodeToString(fresh.PubKey().SerializeCompressed())
	hub.snapshot.AuthorizationNonce = c4Nonce + 1
	c.setHub(hub)
	_, err := c.rescue(16, signReceipt(t, old, c.receipt(14, 0xa1, false)))
	requireCode(t, err, codes.PermissionDenied, "previous generation retired by a revocation")
}

// L1: the self-rescue gas comes out of the user's reserve only when the
// Worker is paid; otherwise it goes back to the reserve before settlement.
func TestV1C4SelfRescueGasThroughTheConclusion(t *testing.T) {
	for _, tc := range []struct {
		conclusion types.AuditConclusionV1
		amount     uint64
	}{
		{types.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, 25},
		{types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT, 25},
		{types.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT, 0},
		{types.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY, 0},
	} {
		t.Run(tc.conclusion.String(), func(t *testing.T) {
			c := newC4Fixture(t)
			c.fundTxFeeReserve(t, 40)
			c.sample(t)
			_, err := c.rescueInTx(t, 15, "c4-rescue-conclusion", signReceipt(t, c.key, c.receipt(14, 0xa1, false)), 25)
			require.NoError(t, err)
			outcome := V1AuditOutcome{Conclusion: tc.conclusion}
			if tc.conclusion != types.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT {
				outcome.Fees = c.seatFees()
			}
			require.NoError(t, c.conclude(t, 60, outcome))
			items := c.selfRescueReimbursements(t)
			require.Len(t, items, 1)
			require.Equal(t, shared.NewAmount(tc.amount), items[0].ReimbursedAmount)
			c.requireC2Conserved(t)
		})
	}
}

// The material view carries the C3 panel and the reference Verifiers of its
// model and environment class, which the Task Builder's download
// authorization reads.
func TestV1C4AuditMaterialQueryCarriesThePanel(t *testing.T) {
	c := newC4Fixture(t)
	c.sample(t)
	q := &queryServer{k: c.keeper}
	panel := types.V1PanelAssignmentState{TaskId: append([]byte(nil), c.taskID...), ModelId: c.modelID, RequiredEnvClassId: "env-a",
		SeatOccupants: []string{c.verifiers[0], c.verifiers[1], c.verifiers[2]}, AwaitingReferenceArb: true}
	require.NoError(t, c.keeper.V1C3.Panel.Set(c.ctx, c.taskKey, panel))
	refs := []types.ReferenceVerifierState{
		{OperatorAddress: v1TestAddress(0xa1), Active: true, ModelIds: [][]byte{c.modelID}, EnvClassIds: []string{"env-a"}},
		{OperatorAddress: v1TestAddress(0xa2), Active: false, ModelIds: [][]byte{c.modelID}, EnvClassIds: []string{"env-a"}},
		{OperatorAddress: v1TestAddress(0xa3), Active: true, ModelIds: [][]byte{bytes32(0x77)}, EnvClassIds: []string{"env-a"}},
		{OperatorAddress: v1TestAddress(0xa4), Active: true, ModelIds: [][]byte{c.modelID}, EnvClassIds: []string{"env-b"}},
	}
	for _, ref := range refs {
		key, err := c.keeper.sessionAddressToStore("reference", ref.OperatorAddress)
		require.NoError(t, err)
		require.NoError(t, c.keeper.V1C3.Reference.Set(c.ctx, key, ref))
	}
	response, err := q.V1AuditMaterial(c.ctx, &types.QueryV1AuditMaterialRequest{TaskId: c.taskID})
	require.NoError(t, err)
	require.NotNil(t, response.View.Panel)
	require.True(t, response.View.Panel.AwaitingReferenceArb)
	require.Equal(t, panel.SeatOccupants, response.View.Panel.SeatOccupants)
	require.Equal(t, []string{v1TestAddress(0xa1)}, response.View.ReferenceVerifiers)
}

// ---- C4 code audit round 2 N1: the chain names the holding Task Builder ----

func (c *c4Fixture) attestAs(t *testing.T, submitter string, height uint64, bundle byte) shared.MutationStatusV1 {
	t.Helper()
	response, err := c.server.BatchAttestMaterialReceipts(c.at(int64(height)), &types.MsgBatchAttestMaterialReceipts{
		SubmitterAddress: submitter,
		Items: []types.MaterialReceiptAttestationV1{{
			TaskId: c.taskID, MaterialBundleHash: bytes32(bundle), MaterialSizeBytes: 1024, LockedAtHeight: height,
			AuditKeyFingerprint: bytes32(0x4b),
		}},
	})
	require.NoError(t, err)
	return response.Results[0].Status
}

func (c *c4Fixture) ruleAs(submitter string, height uint64, outcome types.MaterialDisputeOutcomeV1) error {
	if err := c.ensureReport(height, c.verifiers[0]); err != nil {
		return err
	}
	_, err := c.server.ResolveMaterialDispute(c.at(int64(height)), &types.MsgResolveMaterialDispute{
		TaskId: c.taskID, ReporterVerifier: c.verifiers[0], Outcome: outcome, SubmitterAddress: submitter,
	})
	return err
}

// The batch submitter's Task Builder is recorded as the holder, and only it
// rules on the locked material.
func TestV1C4BatchLockRecordsTheHoldingTaskBuilder(t *testing.T) {
	c := newC4Fixture(t)
	c.sample(t)
	require.Len(t, c.builders, 2)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, c.attestAs(t, c.builders[1], 15, 0xa1))
	require.Equal(t, c.builders[1], c.lock(t).HolderBuilder)
	// The same material reported again by the other Task Builder is a NOOP
	// and leaves the holder.
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, c.attestAs(t, c.builders[0], 16, 0xa1))
	require.Equal(t, c.builders[1], c.lock(t).HolderBuilder)

	infra := types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_INFRA_OUTAGE_EXTEND
	requireCode(t, c.ruleAs(c.builders[0], 17, infra), codes.PermissionDenied, "a Task Builder that does not hold the material")
	require.NoError(t, c.ruleAs(c.builders[1], 17, infra))
}

// Split upload: the Worker hands bundle a to the selected Task Builder A and
// bundle b to the dispatching Task Builder B, then self-rescues a's receipt.
// The chain locks a with A as the holder; B's later receipt for b is refused,
// and B cannot rule the material away as an infrastructure fault.
func TestV1C4SplitUploadToTwoTaskBuildersNamesTheHolder(t *testing.T) {
	c := newC4Fixture(t)
	c.sample(t)
	holderA, otherB := c.builders[0], c.builders[1]
	mutation, err := c.rescue(15, signReceipt(t, c.key, c.receipt(14, 0xa1, false)))
	require.NoError(t, err)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, mutation)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, c.attestAs(t, otherB, 16, 0xb2))
	lock := c.lock(t)
	require.Equal(t, holderA, lock.HolderBuilder)
	require.Equal(t, bytes32(0xa1), lock.BundleHash)

	infra := types.MaterialDisputeOutcomeV1_MATERIAL_DISPUTE_OUTCOME_V1_INFRA_OUTAGE_EXTEND
	requireCode(t, c.ruleAs(otherB, 17, infra), codes.PermissionDenied, "B never held the locked material")

	// The material view names A, so a Verifier downloads from A.
	q := &queryServer{k: c.keeper}
	response, err := q.V1AuditMaterial(c.at(17), &types.QueryV1AuditMaterialRequest{TaskId: c.taskID})
	require.NoError(t, err)
	require.Equal(t, holderA, response.View.Material.HolderBuilder)
}

// ---- C4 code audit round 2 N2: the outage clock is readable ----------------

// Task Builder A declares an outage; Task Builder B lifts the single manual
// switch. The query shows the lift, which is what A's sender polls for.
func TestV1C4OutageClockQueryShowsALiftByAnotherBuilder(t *testing.T) {
	c := newC4Fixture(t)
	q := &queryServer{k: c.keeper}
	_, err := q.V1OutageClock(c.ctx, nil)
	requireCode(t, err, codes.InvalidArgument, "nil request")

	_, err = c.setOutage(40, types.MsgSetInfraOutage{
		Active: true, MaxDurationBlocks: 100, SubmitterAddress: c.builders[0], Reason: "store down",
	})
	require.NoError(t, err)
	got, err := q.V1OutageClock(c.at(41), &types.QueryV1OutageClockRequest{})
	require.NoError(t, err)
	require.True(t, got.Known)
	require.True(t, got.ManualOutageInForce)
	require.Equal(t, uint64(140), got.Clock.ManualOutageExpiresHeight)
	require.Equal(t, uint64(41), got.Height)
	// Past the expiry height the answer says it is no longer in force even
	// before a BeginBlock cleared the flag.
	got, err = q.V1OutageClock(c.at(140), &types.QueryV1OutageClockRequest{})
	require.NoError(t, err)
	require.False(t, got.ManualOutageInForce)

	// Package B (第 10 项): B's lift lifts only B's own declaration; A's row
	// stays in force and is listed. A's own lift ends it.
	_, err = c.setOutage(42, types.MsgSetInfraOutage{Active: false, SubmitterAddress: c.builders[1], Reason: "RECOVERED"})
	require.NoError(t, err)
	got, err = q.V1OutageClock(c.at(43), &types.QueryV1OutageClockRequest{})
	require.NoError(t, err)
	require.True(t, got.Known)
	require.True(t, got.ManualOutageInForce)
	require.Len(t, got.Declarations, 1)
	require.Equal(t, c.builders[0], got.Declarations[0].Declarer)
	_, err = c.setOutage(44, types.MsgSetInfraOutage{Active: false, SubmitterAddress: c.builders[0], Reason: "RECOVERED"})
	require.NoError(t, err)
	got, err = q.V1OutageClock(c.at(45), &types.QueryV1OutageClockRequest{})
	require.NoError(t, err)
	require.False(t, got.ManualOutageInForce)
	require.Empty(t, got.Declarations)
}
