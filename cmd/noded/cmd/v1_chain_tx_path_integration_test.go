package cmd

// V1 chain integration test, CHAINFIX1: the batch messages sent as real
// transactions. Every other V1 chain test hands its messages to the router,
// which skips the ante handler and the post handler that records the gas
// reimbursements; the receipt batch failed on a real chain exactly there
// (every entry keyed its reimbursement intent at item index 0, and the post
// handler refused the repeat). Here the batches are signed, simulated, and
// delivered in FinalizeBlock: ante handler, message, post handler.

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/crypto/tmhash"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	nodeapp "github.com/TrueOpen/node/app"
	nodeante "github.com/TrueOpen/node/app/ante"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	taskkeeper "github.com/TrueOpen/node/x/task/keeper"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// v1TxFee is the fee every test transaction pays, in the business denom.
const v1TxFee = uint64(20_000)

// signTx signs msgs as one SIGN_MODE_DIRECT transaction of key's account.
func (c *v1Chain) signTx(key *ethsecp256k1.PrivKey, gas uint64, msgs ...sdk.Msg) []byte {
	t := c.t
	t.Helper()
	ctx := c.ctx()
	address := sdk.AccAddress(key.PubKey().Address())
	account := c.app.AuthKeeper.GetAccount(ctx, address)
	require.NotNil(t, account, "account %s", address)
	denom := c.app.HubKeeper.GetHubParams(ctx).BusinessDenom
	builder := c.app.TxConfig().NewTxBuilder()
	require.NoError(t, builder.SetMsgs(msgs...))
	builder.SetFeeAmount(sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(v1TxFee))))
	builder.SetGasLimit(gas)
	empty := signing.SignatureV2{PubKey: key.PubKey(), Data: &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT},
		Sequence: account.GetSequence()}
	require.NoError(t, builder.SetSignatures(empty))
	signBytes, err := authsigning.GetSignBytesAdapter(ctx, c.app.TxConfig().SignModeHandler(), signing.SignMode_SIGN_MODE_DIRECT,
		authsigning.SignerData{Address: address.String(), ChainID: realPanelChainID, AccountNumber: account.GetAccountNumber(),
			Sequence: account.GetSequence(), PubKey: key.PubKey()}, builder.GetTx())
	require.NoError(t, err)
	signature, err := key.Sign(signBytes)
	require.NoError(t, err)
	require.NoError(t, builder.SetSignatures(signing.SignatureV2{PubKey: key.PubKey(),
		Data: &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT, Signature: signature[:64]}, Sequence: account.GetSequence()}))
	raw, err := c.app.TxConfig().TxEncoder()(builder.GetTx())
	require.NoError(t, err)
	return raw
}

// simulate runs the transaction in simulation mode on the committed state.
func (c *v1Chain) simulate(raw []byte) (sdk.GasInfo, error) {
	info, _, err := c.app.Simulate(raw)
	return info, err
}

// blockWith runs one block that carries txs after the proposer's beacon
// sentinel, and returns their results.
func (c *v1Chain) blockWith(txs ...[]byte) []*abci.ExecTxResult {
	t := c.t
	t.Helper()
	c.heartbeat()
	input, err := c.app.HubKeeper.BeaconVRFInputBytes(c.ctx(), uint64(c.height+1), c.proposer)
	require.NoError(t, err)
	proof, randomness, err := nodeante.Prove(c.vrfKey, input)
	require.NoError(t, err)
	sentinel, err := nodeapp.EncodeBeaconSentinel(&hubtypes.BeaconCarrier{
		Height: uint64(c.height + 1), RandomnessHex: hex.EncodeToString(randomness), ProofHex: hex.EncodeToString(proof),
		ProposerConsensusAddress: sdk.ConsAddress(c.proposer).String(), SourceTag: hubtypes.BeaconSourceProposerVRFV1,
		ProofCodec: nodeante.BeaconProofCodecECVRFEdwards25519SHA512ELL2V1,
	})
	require.NoError(t, err)
	c.height++
	hash := tmhash.Sum([]byte{byte(c.height), byte(c.height >> 8), byte(c.height >> 16)})
	response, err := c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: c.height, Hash: hash, NextValidatorsHash: c.valHash, ProposerAddress: c.proposer, Txs: append([][]byte{sentinel}, txs...),
	})
	require.NoError(t, err)
	_, err = c.app.Commit()
	require.NoError(t, err)
	require.Len(t, response.TxResults, len(txs)+1)
	return response.TxResults[1:]
}

// sendTx simulates raw (it must pass), delivers it in a block and requires
// code 0; it returns the first message response.
func (c *v1Chain) sendTx(raw []byte, response proto.Message) {
	t := c.t
	t.Helper()
	_, err := c.simulate(raw)
	require.NoError(t, err, "simulation")
	results := c.blockWith(raw)
	require.Zerof(t, results[0].Code, "DeliverTx code %d: %s", results[0].Code, results[0].Log)
	if response != nil {
		var data sdk.TxMsgData
		require.NoError(t, proto.Unmarshal(results[0].Data, &data))
		require.Len(t, data.MsgResponses, 1)
		require.NoError(t, proto.Unmarshal(data.MsgResponses[0].Value, response))
	}
}

func v1TxKey(op realOperator) *ethsecp256k1.PrivKey { return &ethsecp256k1.PrivKey{Key: op.priv.Key} }

func v1UserTxKey(user v1cUser) *ethsecp256k1.PrivKey {
	return &ethsecp256k1.PrivKey{Key: user.key.Serialize()}
}

// gasReimbursement reads the task's reimbursement row of the transaction's
// item.
func (c *v1Chain) gasReimbursement(task *v1Task, raw []byte, item uint32) (tasktypes.TaskGasReimbursementV1, bool) {
	txHash := sha256.Sum256(raw)
	row, err := c.app.TaskKeeper.ReadGasReimbursement(c.ctx(), tasktypes.NewTaskGasReimbursementKey(task.key, txHash[:], item))
	if err != nil {
		return tasktypes.TaskGasReimbursementV1{}, false
	}
	return row, true
}

// bootV1TxChain boots the V1 chain, registers it, waits for the first epoch
// with a candidate pool and funds the first Task Builder's account through a
// real bank transfer so it can pay its own transactions.
func bootV1TxChain(t *testing.T) *v1Chain {
	t.Helper()
	c := bootV1Chain(t)
	c.run(1)
	c.register()
	epochLength := c.app.HubKeeper.GetHubParams(c.ctx()).EpochLengthBlocks
	c.runUntil(int(2*epochLength), "the first epoch with a candidate pool", func() bool {
		pool, err := c.app.HubKeeper.CurrentCandidatePool.Get(c.ctx())
		return err == nil && pool.Epoch >= 1 && uint64(c.height+1) > pool.Epoch*epochLength
	})
	builderKey := v1TxKey(c.builderKeys[c.builders[0]])
	require.Equal(t, c.builders[0], sdk.AccAddress(builderKey.PubKey().Address()).String(), "the Builder's service key signs its account")
	denom := c.app.HubKeeper.GetHubParams(c.ctx()).BusinessDenom
	funder := v1UserTxKey(c.users[1])
	c.sendTx(c.signTx(funder, 200_000, &banktypes.MsgSend{FromAddress: c.users[1].address, ToAddress: c.builders[0],
		Amount: sdk.NewCoins(sdk.NewCoin(denom, sdkmath.NewIntFromUint64(10_000_000)))}), nil)
	return c
}

// A V1 receipt batch of three entries, a dispatch record of two entries and a
// material batch of two items go through the whole transaction path: each
// simulates, each is delivered with code 0, every entry is applied, and every
// applied entry has its own reimbursement row, keyed by its index.
func TestV1ChainTxPathBatchesOfSeveralItems(t *testing.T) {
	c := bootV1TxChain(t)
	builderKey := v1TxKey(c.builderKeys[c.builders[0]])
	sessionA := c.openSessionFor(c.users[0])
	sessionB := c.openSessionFor(c.users[1])
	c.run(1)

	// ---- MsgRecordDispatch with two entries ----
	stream := func(session []byte) uint64 {
		s, err := c.app.TaskKeeper.ReadStream(c.ctx(), tasktypes.NewSessionStoreKey(session))
		require.NoError(t, err)
		return s.NextExpectedSequence
	}
	at := uint64(c.height + 1)
	da := c.buildDispatch(c.users[0], sessionA, c.workers[0], stream(sessionA), at, realHash("cf1-input-a", sessionA), nil)
	db := c.buildDispatch(c.users[1], sessionB, c.workers[1], stream(sessionB), at, realHash("cf1-input-b", sessionB), nil)
	entry := func(d *v1Dispatch) *tasktypes.DispatchRecordEntryV1 {
		return &tasktypes.DispatchRecordEntryV1{Entry: &tasktypes.DispatchRecordEntryV1_Dispatch{Dispatch: &tasktypes.DispatchEntryV1{
			SignedOrder: &d.signed, Record: d.record, WinnerTicket: d.ticket, Accept: d.accept}}}
	}
	record := c.signTx(builderKey, 4_000_000, &tasktypes.MsgRecordDispatch{SubmitterAddress: c.builders[0],
		Entries: []*tasktypes.DispatchRecordEntryV1{entry(da), entry(db)}})
	var recorded tasktypes.MsgRecordDispatchResponse
	c.sendTx(record, &recorded)
	require.Len(t, recorded.Results, 2)
	for i, result := range recorded.Results {
		require.Equalf(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, result.Status, "dispatch entry %d: %+v", i, result)
	}
	taskA := &v1Task{realTask: &realTask{id: da.taskID[:], key: tasktypes.NewTaskKey(da.taskID[:]), worker: da.worker, session: sessionA}, user: c.users[0]}
	taskB := &v1Task{realTask: &realTask{id: db.taskID[:], key: tasktypes.NewTaskKey(db.taskID[:]), worker: db.worker, session: sessionB}, user: c.users[1]}
	for i, task := range []*v1Task{taskA, taskB} {
		row, found := c.gasReimbursement(task, record, uint32(i))
		require.Truef(t, found, "dispatch entry %d has its reimbursement row", i)
		require.Equal(t, tasktypes.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_DISPATCH_RECORD, row.ReimbursementKind)
		require.Equal(t, c.builders[0], row.FeePayer)
	}
	taskC := c.dispatchTask(c.users[0], sessionA, c.workers[2])
	c.run(1)
	tasks := []*v1Task{taskA, taskB, taskC}

	// ---- MsgBatchSubmitInferReceipts: one non-conforming entry, then three ----
	// Entry 0 is a PENDING billing check without its anomaly class (the C1-era
	// shape the C6 contract refuses): it is refused alone (V1CHAIN report 3,
	// item 2) and the three receipts after it apply, each with its
	// reimbursement row at its own entry index.
	entries := []tasktypes.BatchReceiptEntryV1{{Receipt: c.signedReceipt(taskA),
		BillingStatus: tasktypes.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_PENDING, AttestedBillingUnits: v1cGenerated - 1}}
	for _, task := range tasks {
		entries = append(entries, tasktypes.BatchReceiptEntryV1{Receipt: c.signedReceipt(task),
			BillingStatus: tasktypes.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, AttestedBillingUnits: v1cGenerated})
	}
	receipts := c.signTx(builderKey, 6_000_000, &tasktypes.MsgBatchSubmitInferReceipts{SubmitterAddress: c.builders[0], Entries: entries})
	var receipted tasktypes.MsgBatchSubmitInferReceiptsResponse
	c.sendTx(receipts, &receipted)
	require.Len(t, receipted.Results, 4)
	require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_REJECTED, receipted.Results[0].Status, "the non-conforming entry alone is refused")
	for i, task := range tasks {
		index := uint32(i + 1)
		require.Equalf(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, receipted.Results[index].Status, "receipt entry %d", index)
		row, found := c.gasReimbursement(task, receipts, index)
		require.Truef(t, found, "receipt entry %d has its reimbursement row at its own index", index)
		require.Equal(t, tasktypes.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_INFER_RECEIPT, row.ReimbursementKind)
		require.Equal(t, index, row.ItemIndex)
		require.Equal(t, c.builders[0], row.FeePayer)
		meta := c.meta(task)
		require.True(t, meta.HasBuilderAttestation)
		require.Equal(t, tasktypes.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, meta.BillingStatus)
	}
	_, found := c.gasReimbursement(taskA, receipts, 0)
	require.False(t, found, "the refused entry records no reimbursement")

	// The same receipts replayed: simulation and delivery pass, every entry
	// is a NOOP and no new reimbursement is recorded.
	replay := c.signTx(builderKey, 6_000_000, &tasktypes.MsgBatchSubmitInferReceipts{SubmitterAddress: c.builders[0], Entries: entries[1:]})
	var replayed tasktypes.MsgBatchSubmitInferReceiptsResponse
	c.sendTx(replay, &replayed)
	for i := range tasks {
		require.NotEqual(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, replayed.Results[i].Status)
		_, found := c.gasReimbursement(tasks[i], replay, uint32(i))
		require.False(t, found)
	}

	// ---- MsgBatchAttestMaterialReceipts with two items ----
	for _, task := range tasks {
		require.True(t, c.drawn(task).Sampled, "the first order of each Worker's period is audited")
	}
	var items []tasktypes.MaterialReceiptAttestationV1
	for _, task := range tasks[:2] {
		items = append(items, tasktypes.MaterialReceiptAttestationV1{TaskId: task.id, MaterialBundleHash: realHash("material", task.id),
			MaterialSizeBytes: 4096, LockedAtHeight: uint64(c.height), AuditKeyFingerprint: realHash("audit-key", task.id)})
	}
	material := c.signTx(builderKey, 6_000_000, &tasktypes.MsgBatchAttestMaterialReceipts{SubmitterAddress: c.builders[0], Items: items})
	var attested tasktypes.MsgBatchAttestMaterialReceiptsResponse
	c.sendTx(material, &attested)
	require.Len(t, attested.Results, 2)
	for i := range items {
		require.Equalf(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, attested.Results[i].Status, "material item %d", i)
		// CHAINFIX1 round 1 (ruling 2): the Task Builder's gas for each item
		// that changed the lock is reimbursed at the item's own index.
		row, found := c.gasReimbursement(tasks[i], material, uint32(i))
		require.Truef(t, found, "material item %d has its reimbursement row at its own index", i)
		require.Equal(t, tasktypes.TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_MATERIAL_ATTEST, row.ReimbursementKind)
		require.Equal(t, uint32(i), row.ItemIndex)
		require.Equal(t, c.builders[0], row.FeePayer)
	}
	// The same items again: NOOPs, no reimbursement.
	again := c.signTx(builderKey, 6_000_000, &tasktypes.MsgBatchAttestMaterialReceipts{SubmitterAddress: c.builders[0], Items: items})
	var replayedMaterial tasktypes.MsgBatchAttestMaterialReceiptsResponse
	c.sendTx(again, &replayedMaterial)
	for i := range items {
		require.NotEqual(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, replayedMaterial.Results[i].Status)
		_, found := c.gasReimbursement(tasks[i], again, uint32(i))
		require.False(t, found)
	}

	// Every task is readable through Query/Task in every block until it is
	// concluded and settled (package A: Internal on concluded V1 tasks).
	q := taskkeeper.NewQueryServerImpl(c.app.TaskKeeper)
	for i := 0; i < 1_500; i++ {
		all := true
		for _, task := range tasks {
			_, err := q.Task(c.ctx(), &tasktypes.QueryTaskRequest{TaskId: task.id})
			require.NotEqualf(t, codes.Internal, status.Code(err), "Query/Task of %x at height %d: %v", task.id, c.height, err)
			require.NoError(t, err)
			all = all && c.concluded(task)
		}
		if all {
			break
		}
		c.run(1)
	}
	for _, task := range tasks {
		require.True(t, c.concluded(task), "task %x concludes", task.id)
	}
	for i := 0; i < 20; i++ {
		for _, task := range tasks {
			_, err := q.Task(c.ctx(), &tasktypes.QueryTaskRequest{TaskId: task.id})
			require.NoError(t, err)
		}
		c.run(1)
	}
	c.requireSound()
}

// A model audit configuration whose step slot cannot judge a reported failure
// REJECT (hard_reject_min above 1e6) is refused while the V1 protocol is on.
func TestV1ChainTxPathStepHardRejectAboveTheFailureValueIsRefused(t *testing.T) {
	c := bootV1Chain(t)
	c.run(1)
	c.register()
	config := func(hard uint32) *hubtypes.MsgSetModelAuditConfig {
		return &hubtypes.MsgSetModelAuditConfig{Authority: c.authority, Config: hubtypes.ModelAuditConfigState{
			ModelId: c.modelID, OverrideFloorTier: true, FloorTierAmount: shared.NewAmount(0), PanelVerifyRatioBps: v1cPanelRatio,
			V1AuditMaterialSupported: true, AllowedEnvClassIds: []string{v1cEnv},
			StepSlotThresholds: []hubtypes.StepSlotThresholdV1{{SlotIndex: 0, MetricName: "clip_distance", PassMaxFp_1E6: 100_000, HardRejectMinFp_1E6: hard}},
			DeviationConfig:    &hubtypes.VerifierDeviationConfigV1{StepPrimaryTolerancesFp_1E6: []uint32{50_000}},
		}}
	}
	_, err := c.exec(config(hubtypes.V1StepRejectMetricFp1e6 + 1))
	require.ErrorContains(t, err, "hard_reject_min_fp_1e6 must be at most")
	c.mustExec(config(hubtypes.V1StepRejectMetricFp1e6), nil)
	got, found, err := c.app.HubKeeper.GetModelAuditConfig(c.ctx(), c.modelID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, hubtypes.V1StepRejectMetricFp1e6, got.StepSlotThresholds[0].HardRejectMinFp_1E6)
}

func init() {
	v1Signers["/hub.v1.MsgWithdrawModelSupport"] = func(m sdk.Msg) string { return m.(*hubtypes.MsgWithdrawModelSupport).SubmitterAddress }
}

// CHAINFIX1 (package C round 3 R1): a Verifier withdraws its support of the
// model while it holds a panel seat. The seat and its obligation stand and
// the panel concludes with its vote; from then on it is never drawn again.
func TestV1ChainWithdrawnSupportStopsTheDrawNotTheSeat(t *testing.T) {
	c := bootV1Chain(t)
	c.run(1)
	c.register()
	epochLength := c.app.HubKeeper.GetHubParams(c.ctx()).EpochLengthBlocks
	c.runUntil(int(2*epochLength), "the first epoch with a candidate pool", func() bool {
		pool, err := c.app.HubKeeper.CurrentCandidatePool.Get(c.ctx())
		return err == nil && pool.Epoch >= 1 && uint64(c.height+1) > pool.Epoch*epochLength
	})
	session := c.openSessionFor(c.users[0])
	c.run(1)

	first := c.sampledWithPanel(session, c.workers[0], false)
	c.attest(first)
	panel := c.panel(first)
	var seated string
	for i, member := range panel.PrimaryVerifiers {
		if !panel.PrimaryIsReference[i] {
			seated = member
		}
	}
	require.NotEmpty(t, seated, "the panel has an independent seat")

	// Another node cannot withdraw it.
	var stranger string
	for _, verifier := range c.verifiers {
		if verifier.address != seated {
			stranger = verifier.address
			break
		}
	}
	_, err := c.exec(&hubtypes.MsgWithdrawModelSupport{SubmitterAddress: stranger, OperatorAddress: seated, ModelId: c.modelID})
	require.ErrorIs(t, err, hubtypes.ErrInvalidSigner)

	// Every independent Verifier but one withdraws.
	withdrawn := map[string]bool{}
	for _, verifier := range c.verifiers[:len(c.verifiers)-1] {
		var response hubtypes.MsgWithdrawModelSupportResponse
		c.mustExec(&hubtypes.MsgWithdrawModelSupport{SubmitterAddress: verifier.address, OperatorAddress: verifier.address, ModelId: c.modelID}, &response)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Status)
		withdrawn[verifier.address] = true
	}
	if !withdrawn[seated] {
		var response hubtypes.MsgWithdrawModelSupportResponse
		c.mustExec(&hubtypes.MsgWithdrawModelSupport{SubmitterAddress: seated, OperatorAddress: seated, ModelId: c.modelID}, &response)
		withdrawn[seated] = true
	}
	open, err := c.app.TaskKeeper.WorkerHasOpenObligations(c.ctx(), seated)
	require.NoError(t, err)
	require.True(t, open, "the seat stays an obligation after the withdrawal")
	c.passAll(first)
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, c.meta(first).Conclusion, "the seated member still votes")

	// The next panels draw none of the withdrawn Verifiers.
	for i, worker := range []realOperator{c.workers[1], c.workers[2]} {
		task := c.sampledWithPanel(session, worker, false)
		next := c.panel(task)
		members := append(append(append([]string(nil), next.PrimaryVerifiers...), next.BackupIndependentVerifiers...), next.BackupReferenceVerifier)
		for _, member := range members {
			require.Falsef(t, withdrawn[member], "panel %d draws %s, which withdrew its support", i, member)
		}
		t.Logf("panel %d after the withdrawals: %v (reference %v), backups %v", i, next.PrimaryVerifiers, next.PrimaryIsReference, next.BackupIndependentVerifiers)
	}
}

// Round 1 H1: the model audit rules of the V1 switch (hard_reject_min, no
// media input under the material flag) are not on the start-up path. A
// flagged model with a media-input profile row (registered before the rule,
// or by any other way) neither stops the node's cross-module check nor
// blocks a later Task parameter update; the V1 dispatch still refuses its
// media-input tasks.
func TestV1ChainMediaProfileUnderTheFlagDoesNotStopTheNode(t *testing.T) {
	c := bootV1Chain(t)
	c.run(1)
	c.register()
	ctx := c.ctx()
	key := hubtypes.NewProfileStateKey(c.modelID, 1)
	profile, err := c.app.HubKeeper.Profile.Get(ctx, key)
	require.NoError(t, err)
	original := profile
	profile.TaskTypes = []shared.TaskType{shared.TaskType_TASK_TYPE_CHAT, shared.TaskType_TASK_TYPE_MULTIMODAL}
	require.NoError(t, c.app.HubKeeper.Profile.Set(ctx, key, profile))
	config, found, err := c.app.HubKeeper.GetModelAuditConfig(ctx, c.modelID)
	require.NoError(t, err)
	require.True(t, found && config.V1AuditMaterialSupported)

	require.NoError(t, c.app.EnsureCrossModuleReferences(c.ctx()), "the start-up check does not read model audit rules")
	params, err := c.app.TaskKeeper.Params.Get(c.ctx())
	require.NoError(t, err)
	meta, err := c.app.TaskKeeper.GetTaskParamsMeta(c.ctx())
	require.NoError(t, err)
	c.mustExec(&tasktypes.MsgUpdateTaskParams{Authority: c.authority, ExpectedVersion: meta.ParamsVersion, Params: params}, nil)
	// SetModelAuditConfig still holds the rule while the V1 protocol is on.
	_, err = c.exec(&hubtypes.MsgSetModelAuditConfig{Authority: c.authority, Config: config})
	require.ErrorContains(t, err, "TASK_TYPE_MULTIMODAL")
	require.NoError(t, c.app.HubKeeper.Profile.Set(c.ctx(), key, original))
}
