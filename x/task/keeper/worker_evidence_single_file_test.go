package keeper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// A single-file output (image, speech) is delivered to the user before its
// receipt is on chain. Its receipt has one output leaf and output_hash is the
// file's SHA-256, so a Worker that put its service signature on
// OutputChunkDigest(chain, task_hash, ticket_hash, seq 0, sha256(A)) while the
// accepted receipt commits sha256(B) has equivocated, and
// MsgSubmitWorkerEvidence must accept exactly that as objective evidence.
//
// The Task keeper runs here on its real message servers (receipt acceptance,
// then the evidence message); the Hub side is the stub below, which records
// what Task hands over. The Hub's own half (liability slash, jail) is covered
// by x/hub/keeper/worker_objective_evidence_test.go.

type workerEvidenceHub struct {
	v1HubStub
	worker  string
	pubKey  []byte
	applied *[]shared.WorkerObjectiveEvidenceFactV1
	// noKey makes the proof-key lookup fail, as it does for a task whose
	// receipt never reserved the Worker's output-evidence responsibility.
	noKey *bool
}

func (h workerEvidenceHub) GetWorkerEvidenceProofKey(_ context.Context, _, _, operator string) (hubtypes.CurrentServiceKeySnapshot, error) {
	if *h.noKey || operator != h.worker {
		return hubtypes.CurrentServiceKeySnapshot{}, types.ErrInvariantBroken
	}
	return hubtypes.CurrentServiceKeySnapshot{
		ParticipantType: shared.ParticipantTypeCortexNode, OperatorAddress: operator,
		ServicePubkey: hex.EncodeToString(h.pubKey), AuthorizationNonce: 7, Status: hubtypes.ServiceKeyStatusActive,
	}, nil
}

func (h workerEvidenceHub) ApplyWorkerObjectiveEvidence(ctx context.Context, fact shared.WorkerObjectiveEvidenceFactV1) (hubtypes.RoleFaultState, error) {
	*h.applied = append(*h.applied, fact)
	faultID := sha256.Sum256(append(append([]byte("fault"), fact.TaskId...), []byte(fact.WorkerOperatorAddress)...))
	return hubtypes.RoleFaultState{
		FaultId: faultID[:], TaskId: append([]byte(nil), fact.TaskId...), OperatorAddress: fact.WorkerOperatorAddress,
		Duty: shared.Duty_DUTY_WORKER, FaultClass: shared.FaultKind_FAULT_KIND_EQUIVOCATION,
		ClassificationSource: shared.FailureClassificationSource_FAILURE_CLASSIFICATION_SOURCE_OBJECTIVE_EVIDENCE,
		EvidenceDigest:       append([]byte(nil), fact.EvidenceDigest...),
		RecordedHeight:       uint64(sdk.UnwrapSDKContext(ctx).BlockHeight()),
		Status:               hubtypes.RoleFaultStatus_ROLE_FAULT_STATUS_CONFIRMED,
	}, nil
}

type singleFileEvidenceFixture struct {
	*v1Fixture
	priv    *secp256k1.PrivKey
	applied *[]shared.WorkerObjectiveEvidenceFactV1
	noKey   *bool
	receipt types.InferReceiptState
	core    types.TaskCoreState
	ticket  []byte
}

// newSingleFileEvidenceFixture stages a V1 task of taskType on an
// image/video/speech Profile and has its one-leaf receipt accepted through the
// Task Builder batch, the way it is on a live chain.
func newSingleFileEvidenceFixture(t *testing.T, taskType shared.TaskType) *singleFileEvidenceFixture {
	t.Helper()
	f := newV1SpeechFixture(t, taskType)
	f.seedPriorReceipt(t, 0, types.RecommendedDefaultFloorTierAmount)
	f.dispatch(t, 5)
	priv := secp256k1.GenPrivKey()
	applied, noKey := &[]shared.WorkerObjectiveEvidenceFactV1{}, new(bool)
	f.keeper.hubKeeper = workerEvidenceHub{v1HubStub: f.keeper.hubKeeper.(v1HubStub), worker: f.worker,
		pubKey: priv.PubKey().Bytes(), applied: applied, noKey: noKey}
	f.server = msgServer{k: f.keeper}

	units := c6SpeechWorkUnits
	if taskType != shared.TaskType_TASK_TYPE_IMAGE_GENERATION {
		units = c6SpeechMs
	}
	verified := types.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, f.speechBatch(t, 10, units, verified, units).Status)

	receipt, err := f.keeper.ReadInferReceipt(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.Equal(t, uint64(1), receipt.OutputLeafCount, "a single-file receipt has one output leaf")
	core, err := f.keeper.TaskCore.Get(f.ctx, f.taskKey)
	require.NoError(t, err)
	require.Equal(t, taskType, core.TaskType)
	// The testnet's frozen rate (30 bps); the fixture's task was staged without one.
	core.ObjectiveForgerySlashBpsSnapshot = 30
	require.NoError(t, f.keeper.TaskCore.Set(f.ctx, f.taskKey, core))
	assignment, err := f.keeper.ReadTaskAssignment(f.ctx, f.taskKey)
	require.NoError(t, err)

	// Accepting the receipt reserved the Worker's output-evidence
	// responsibility for this task, whatever its type.
	var reserved bool
	for _, r := range f.hub.responsibilities {
		if r.ResponsibilityKind == hubtypes.ServiceKeyResponsibilityKind_SERVICE_KEY_RESPONSIBILITY_KIND_WORKER_OUTPUT_EVIDENCE &&
			r.OperatorAddress == f.worker && string(r.TaskId) == string(core.TaskId) {
			reserved = true
		}
	}
	require.True(t, reserved, "receipt acceptance must reserve the Worker output-evidence responsibility")
	return &singleFileEvidenceFixture{v1Fixture: f, priv: priv, applied: applied, noKey: noKey, receipt: receipt, core: core,
		ticket: assignment.DispatchTicketHash}
}

// evidence builds the evidence bytes for a Worker signature by priv over
// signedHash, presented against the accepted receipt.
func (f *singleFileEvidenceFixture) evidence(t *testing.T, priv *secp256k1.PrivKey, chainID string, signedHash, peak []byte) []byte {
	t.Helper()
	digest, err := types.OutputChunkSigningDigest(chainID, f.core.AcceptedTaskHash, f.ticket, 0, signedHash)
	require.NoError(t, err)
	sig, err := types.SignSecp256k1DigestForTest(priv, digest[:])
	require.NoError(t, err)
	wire := types.WorkerEvidenceV1{SchemaVersion: types.WorkerEvidenceSchemaVersionV1,
		Evidence: &types.WorkerEvidenceV1_OutputChunkEquivocation{OutputChunkEquivocation: &types.OutputChunkEquivocationV1{
			TaskId: f.core.TaskId, AcceptedInferReceiptHash: f.receipt.InferReceiptHash, Seq: 0,
			StreamedMmrRoot: signedHash, WorkerSignature: sig,
			// One leaf: the only prefix peak is the accepted root itself, with an empty path.
			PrefixPeakProofs: []types.OutputMMRPeakProofV1{{PeakHash: peak}},
		}}}
	raw, err := wire.Marshal()
	require.NoError(t, err)
	return raw
}

func (f *singleFileEvidenceFixture) submit(height int64, submitter string, raw []byte) (*types.MsgSubmitWorkerEvidenceResponse, error) {
	return f.server.SubmitWorkerEvidence(f.at(height), &types.MsgSubmitWorkerEvidence{SubmitterAddress: submitter, EvidenceBytes: raw})
}

func TestWorkerEvidenceSingleFileOutput(t *testing.T) {
	fileA := sha256.Sum256([]byte("the file the user was handed"))
	for _, taskType := range []shared.TaskType{shared.TaskType_TASK_TYPE_IMAGE_GENERATION, shared.TaskType_TASK_TYPE_SPEECH_GENERATION} {
		t.Run(taskType.String(), func(t *testing.T) {
			f := newSingleFileEvidenceFixture(t, taskType)
			chainID := sdkChainID(f.ctx)
			accepted := f.receipt.OutputHash
			anyone := v1TestAddress(0x99) // not the user, the Worker, a Builder or a Verifier

			// Same hash on both sides: there is no conflict to prove.
			_, err := f.submit(20, anyone, f.evidence(t, f.priv, chainID, accepted, accepted))
			require.ErrorContains(t, err, "signed prefix root equals the accepted prefix root")

			// A signature that is not the Worker's service key.
			_, err = f.submit(20, anyone, f.evidence(t, secp256k1.GenPrivKey(), chainID, fileA[:], accepted))
			require.ErrorIs(t, err, types.ErrInvalidAssignment)

			// The Worker's signature, but for another chain.
			_, err = f.submit(20, anyone, f.evidence(t, f.priv, "another-chain", fileA[:], accepted))
			require.ErrorIs(t, err, types.ErrInvalidAssignment)

			// A peak that is not the accepted output hash does not rebuild the receipt's root.
			_, err = f.submit(20, anyone, f.evidence(t, f.priv, chainID, fileA[:], fileA[:]))
			require.ErrorContains(t, err, "does not reconstruct the accepted final root")

			// A receipt hash that is not the accepted one.
			wrongReceipt := f.receipt
			f.receipt.InferReceiptHash = bytes32(0x0f)
			_, err = f.submit(20, anyone, f.evidence(t, f.priv, chainID, fileA[:], accepted))
			require.ErrorContains(t, err, "accepted InferReceipt does not match")
			f.receipt = wrongReceipt

			// No reserved proof key for the task: refused, nothing applied.
			*f.noKey = true
			_, err = f.submit(20, anyone, f.evidence(t, f.priv, chainID, fileA[:], accepted))
			require.ErrorContains(t, err, "proof key is unavailable")
			*f.noKey = false
			require.Empty(t, *f.applied, "no rejected evidence may reach the Hub")

			// The real thing, from an address with no role: accepted, and the Hub
			// is handed the task's frozen slash rate.
			raw := f.evidence(t, f.priv, chainID, fileA[:], accepted)
			response, err := f.submit(20, anyone, raw)
			require.NoError(t, err)
			require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Status)
			require.Equal(t, f.worker, response.WorkerOperatorAddress)
			require.Len(t, *f.applied, 1)
			fact := (*f.applied)[0]
			require.Equal(t, f.worker, fact.WorkerOperatorAddress)
			require.Equal(t, f.core.TaskId, fact.TaskId)
			require.Equal(t, uint32(30), fact.FrozenSlashBps)
			stored, err := f.keeper.ReadWorkerEvidenceReceipt(f.ctx, types.NewWorkerEvidenceReceiptKey(f.taskKey, f.worker,
				types.WorkerEvidenceKindV1_WORKER_EVIDENCE_KIND_V1_OUTPUT_CHUNK_EQUIVOCATION, 0))
			require.NoError(t, err)
			require.Equal(t, response.FaultId, stored.FaultId)

			// Submitting it again changes nothing and slashes nothing twice.
			again, err := f.submit(21, v1TestAddress(0x98), raw)
			require.NoError(t, err)
			require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_NOOP, again.Status)
			require.Len(t, *f.applied, 1)
		})
	}
}

// Evidence is accepted while the task is not final and, once it is, until
// task_finality_height + evidence_retention_blocks_snapshot; not after.
func TestWorkerEvidenceSingleFileRetentionWindow(t *testing.T) {
	fileA := sha256.Sum256([]byte("the file the user was handed"))
	for _, tc := range []struct {
		name     string
		height   int64
		accepted bool
	}{
		{"last block of the window", 30 + 1000 - 1, true},
		{"first block after the window", 30 + 1000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSingleFileEvidenceFixture(t, shared.TaskType_TASK_TYPE_IMAGE_GENERATION)
			core := f.core
			core.FinalityStatus = shared.TaskFinalityStatusV1_TASK_FINALITY_STATUS_V1_FINAL
			core.XTaskFinalityHeight = &types.TaskCoreState_TaskFinalityHeight{TaskFinalityHeight: 30}
			core.EvidenceRetentionBlocksSnapshot = 1000
			require.NoError(t, f.keeper.TaskCore.Set(f.ctx, f.taskKey, core))
			_, err := f.submit(tc.height, v1TestAddress(0x99), f.evidence(t, f.priv, sdkChainID(f.ctx), fileA[:], f.receipt.OutputHash))
			if tc.accepted {
				require.NoError(t, err)
				require.Len(t, *f.applied, 1)
				return
			}
			require.ErrorContains(t, err, "retention window is closed")
			require.Empty(t, *f.applied)
		})
	}
}
