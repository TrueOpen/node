package cmd

// V1 chain integration test (integ/v1-chain): the V1 audit protocol of C1
// (draw, tiered rate, audit pool), C2 (consequences, material lock, cheat
// effects) and C3 (panel, reference group, schema 4 reveals, Verifier
// penalties) on one application built by nodeapp.New, with the real Hub,
// bank, staking and beacon. The C5 probe messages are not exercised. Every
// state change goes through the application's message router (the handler a
// transaction reaches) or through blocks run by FinalizeBlock; the test reads
// state only to build messages and to check results.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	"github.com/TrueOpen/wire/dispatch"
	abci "github.com/cometbft/cometbft/abci/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	"github.com/cosmos/gogoproto/proto"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/stretchr/testify/require"

	nodeapp "github.com/TrueOpen/node/app"
	"github.com/TrueOpen/node/internal/testutil/sessionfixture"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

const (
	v1cEnv             = "gpu.h100-sxm.vllm-031"
	v1cPeriod          = uint64(1_000)
	v1cPublication     = uint64(100)
	v1cHeartbeat       = uint64(5)
	v1cSilent          = uint64(20)
	v1cUpload          = uint64(40)
	v1cReupload        = uint64(20)
	v1cVerify          = uint64(100)
	v1cPrimaryCommit   = uint64(40)
	v1cBackupCommit    = uint64(30)
	v1cReference       = uint64(30)
	v1cOutageExt       = uint64(100)
	v1cLateWindow      = uint64(100)
	v1cLifecycle       = uint64(1_000)
	v1cEscalation      = uint64(400)
	v1cGenerated       = uint64(20)
	v1cMaxTokens       = uint64(256)
	v1cPriceBid        = uint64(100_000_000) // 100 per generated token
	v1cMaxFee          = uint64(150_000)
	v1cSessionDeposit  = uint64(5_000_000)
	v1cUserFunds       = uint64(1_000_000_000)
	v1cPassMean        = uint32(1_000)
	v1cHardRejectMean  = uint32(400_000)
	v1cDeviationTolLog = uint32(50_000)
	// v1cPanelRatio fixes the panel's verification ratio: left at zero it
	// would be verify_ratio / tier-3 rate, which the 1 bps test rate inflates.
	v1cPanelRatio = uint32(1_000)
)

// v1cUser is an account with an Ethereum secp256k1 key: the order signature
// is EIP-712 and the chain recovers the signer from it.
type v1cUser struct {
	key     *secp.PrivateKey
	address string
}

func newV1cUser(index int) v1cUser {
	secret := sha256.Sum256([]byte(fmt.Sprintf("v1-chain-user-%d", index)))
	key := secp.PrivKeyFromBytes(secret[:])
	raw := shared.EVMAddressFromSecp256k1PublicKey(key.PubKey())
	return v1cUser{key: key, address: sdk.AccAddress(raw[:]).String()}
}

type v1Chain struct {
	*realPanelChain
	builderKeys map[string]realOperator
	builderVrf  map[string]ed25519.PrivateKey
	workers     []realOperator
	verifiers   []realOperator
	references  []realOperator
	users       []v1cUser
	authority   string
	// lastHeartbeat is the height of the last Builder heartbeat.
	lastHeartbeat int64
	// total is the business-denom supply at boot: nothing may mint or burn it.
	total string
}

func v1cOperatorSecp(op realOperator) *secp.PrivateKey { return secp.PrivKeyFromBytes(op.priv.Key) }

// bootV1Chain boots a single-validator chain whose genesis switches the V1
// protocol on: Task parameters at schema 3 with the Recommended V1 values (the
// windows shortened to test length), Hub parameters at schema 3, verifiable
// proposer VRF from height 1, and an operator layout of three Workers, three
// independent Verifiers and three reference Verifiers.
func bootV1Chain(t *testing.T) *v1Chain {
	t.Helper()
	c, err := bootV1ChainWith(t, nil)
	require.NoError(t, err)
	return c
}

// v1GenesisHook changes the tuned Task and Hub genesis before InitChain.
type v1GenesisHook func(task *tasktypes.GenesisState, hub *hubtypes.GenesisState)

func bootV1ChainWith(t *testing.T, hook v1GenesisHook) (*v1Chain, error) {
	t.Helper()
	return bootV1ChainSeeded(t, nil, hook)
}

// bootV1ChainSeeded is bootV1ChainWith with seedHook changing the genesis
// seed once the operators are laid out, before it is applied.
func bootV1ChainSeeded(t *testing.T, seedHook func(*v1Chain, *genesisSeed), hook v1GenesisHook) (*v1Chain, error) {
	t.Helper()
	database := dbm.NewMemDB()
	t.Cleanup(func() { _ = database.Close() })
	logger := log.NewNopLogger()
	if os.Getenv("V1CHAIN_DEBUG") != "" {
		logger = log.NewTestLoggerInfo(t)
	}
	application := nodeapp.New(logger, database, nil, true,
		simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()}, baseapp.SetChainID(realPanelChainID))
	validatorSet, err := simtestutil.CreateRandomValidatorSet()
	require.NoError(t, err)

	users := []v1cUser{newV1cUser(0), newV1cUser(1)}
	var accounts []authtypes.GenesisAccount
	var balances []banktypes.Balance
	for i, user := range users {
		raw := sdk.MustAccAddressFromBech32(user.address)
		accounts = append(accounts, authtypes.NewBaseAccount(raw, &ethsecp256k1.PubKey{Key: user.key.PubKey().SerializeCompressed()}, uint64(100+i), 0))
		balances = append(balances, banktypes.Balance{Address: user.address, Coins: sdk.NewCoins(
			sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(1_000_000_000)), sdk.NewCoin(realDenom, sdkmath.NewIntFromUint64(v1cUserFunds)))})
	}
	appState, err := simtestutil.GenesisStateWithValSet(application.AppCodec(), application.DefaultGenesis(), validatorSet, accounts, balances...)
	require.NoError(t, err)
	appStateJSON, err := json.Marshal(appState)
	require.NoError(t, err)
	genesisDocument, err := json.Marshal(map[string]any{"chain_id": realPanelChainID, "initial_height": "1", "app_state": json.RawMessage(appStateJSON)})
	require.NoError(t, err)

	seed, err := readGenesisSeed(filepath.Join("..", "..", "..", "config", "localnet_genesis_seed.json"))
	require.NoError(t, err)
	vrfSecret := sha256.Sum256([]byte("v1-chain-validator-vrf"))
	vrfPriv := ed25519.NewKeyFromSeed(vrfSecret[:])
	proposer := validatorSet.Validators[0].Address.Bytes()
	seed.VrfKeys = append(seed.VrfKeys, genesisSeedVrfKey{
		ParticipantType: shared.ParticipantType_PARTICIPANT_TYPE_VALIDATOR.String(),
		OperatorAddress: sdk.AccAddress(proposer).String(), VrfPubkey: hex.EncodeToString(vrfPriv.Public().(ed25519.PublicKey)),
	})
	c := &v1Chain{
		realPanelChain: &realPanelChain{t: t, app: application, valHash: validatorSet.Hash(), proposer: proposer, vrfKey: vrfPriv},
		builderKeys:    map[string]realOperator{}, builderVrf: map[string]ed25519.PrivateKey{}, users: users,
		authority: authtypes.NewModuleAddress(govtypes.ModuleName).String(),
	}
	// Three Builders whose service and VRF keys the test holds.
	builderTemplate := seed.Builders[0]
	seed.Builders = nil
	for i := 0; i < 3; i++ {
		operator := newRealOperator(500 + i)
		builder := builderTemplate
		builder.Address, builder.ServiceAddress = operator.address, operator.address
		builder.ServicePubKey = hex.EncodeToString(operator.priv.PubKey().Bytes())
		seed.Builders = append(seed.Builders, builder)
		c.builders = append(c.builders, operator.address)
		c.builderKeys[operator.address] = operator
		secret := sha256.Sum256([]byte(fmt.Sprintf("v1-chain-builder-vrf-%d", i)))
		c.builderVrf[operator.address] = ed25519.NewKeyFromSeed(secret[:])
		seed.VrfKeys = append(seed.VrfKeys, genesisSeedVrfKey{
			ParticipantType: shared.ParticipantType_PARTICIPANT_TYPE_BUILDER.String(), OperatorAddress: operator.address,
			VrfPubkey: hex.EncodeToString(c.builderVrf[operator.address].Public().(ed25519.PublicKey)),
		})
	}
	// Fifteen Cortex nodes: Workers 0-5, independent Verifiers 6-10,
	// references 11-14.
	template := seed.CortexNodes[0]
	seed.CortexNodes = nil
	for i := 0; i < 15; i++ {
		operator := newRealOperator(i)
		c.operators = append(c.operators, operator)
		node := template
		node.OperatorAddress, node.ServiceAddress = operator.address, operator.address
		node.ServicePubKey = hex.EncodeToString(operator.priv.PubKey().Bytes())
		seed.CortexNodes = append(seed.CortexNodes, node)
		switch {
		case i < 6:
			c.workers = append(c.workers, operator)
		case i < 11:
			c.verifiers = append(c.verifiers, operator)
		default:
			c.references = append(c.references, operator)
		}
	}
	// The model registrant is a reference operator, so that its model
	// revenue does not mix with a Worker's or a Verifier's balance.
	seed.Models[0].ProposerAddress = c.references[2].address
	if seedHook != nil {
		seedHook(c, &seed)
	}

	seededDocument, err := applyGenesisSeed(application.AppCodec(), genesisDocument, seed)
	require.NoError(t, err)
	var decoded struct {
		AppState json.RawMessage `json:"app_state"`
	}
	require.NoError(t, json.Unmarshal(seededDocument, &decoded))
	decoded.AppState = tuneV1Genesis(t, application, decoded.AppState, hook)
	if _, err = application.InitChain(&abci.RequestInitChain{ChainId: realPanelChainID, ConsensusParams: simtestutil.DefaultConsensusParams, AppStateBytes: decoded.AppState}); err != nil {
		return nil, err
	}
	c.modelID, err = genesisSeedModelID(realPanelChainID, seed.Models[0])
	require.NoError(t, err)
	c.user = sdk.MustAccAddressFromBech32(users[0].address)
	c.advance(2)
	c.total = c.supply()
	return c, nil
}

// tuneV1Genesis switches the V1 protocol on in the Task and Hub genesis and
// gives every Cortex node the verification capability of the model.
func tuneV1Genesis(t *testing.T, application *nodeapp.App, raw json.RawMessage, hook v1GenesisHook) json.RawMessage {
	t.Helper()
	cdc := application.AppCodec()
	var state map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &state))

	var task tasktypes.GenesisState
	require.NoError(t, cdc.UnmarshalJSON(state[tasktypes.ModuleName], &task))
	task.Params.Verification.BatchSettlementPeriodBlocks = v1cPeriod
	task.Params = task.Params.WithV1Recommended(1)
	v := &task.Params.Verification
	v.BatchSettlementPeriodBlocks = v1cPeriod
	// Every order past the first of its period is audited at 1 bps, so a
	// task the test expects unsampled is unsampled.
	v.Tier2AuditRateBps, v.Tier3AuditRateBps = 1, 1
	v.BuilderHeartbeatIntervalBlocks, v.BuilderSilentOutageThresholdBlocks = v1cHeartbeat, v1cSilent
	v.UploadWindowBlocks, v.ReuploadWindowBlocks, v.VerifyWindowBlocks = v1cUpload, v1cReupload, v1cVerify
	v.PrimaryCommitWindowBlocks, v.BackupCommitWindowBlocks, v.ReferenceWindowBlocks = v1cPrimaryCommit, v1cBackupCommit, v1cReference
	v.OutageExtensionMaxBlocks, v.AnchorLateWindowBlocks, v.MaxAuditLifecycleBlocks = v1cOutageExt, v1cLateWindow, v1cLifecycle
	v.BatchPublicationWindowBlocks = v1cPublication
	v.EscalationWindowBlocks, v.EscalationSupplementBlocks = v1cEscalation, v1cEscalation
	require.NoError(t, task.Params.Validate())
	state[tasktypes.ModuleName] = cdc.MustMarshalJSON(&task)

	var hub hubtypes.GenesisState
	require.NoError(t, cdc.UnmarshalJSON(state[hubtypes.ModuleName], &hub))
	hub.Params = hub.Params.WithV1C3Recommended()
	hub.Params.Beacon.VrfRequiredFromHeight = 1
	s := &hub.Params.Service
	s.ServiceUnbondingPeriodBlocks = max(s.ServiceUnbondingPeriodBlocks, v1cPeriod+v1cPublication)
	s.StopDispatchOnUnbondRequest, s.UnbondRequiresNoOpenTasks, s.MinValidatorSeparation = true, true, true
	hub.Params.DispatchWeight.StakelessAdmission = false
	for i := range hub.ModelCapabilities {
		hub.ModelCapabilities[i].VerificationCapability = true
		hub.ModelCapabilities[i].AuditCapability = true
	}
	if hook != nil {
		hook(&task, &hub)
		state[tasktypes.ModuleName] = cdc.MustMarshalJSON(&task)
	}
	state[hubtypes.ModuleName] = cdc.MustMarshalJSON(&hub)
	out, err := json.Marshal(state)
	require.NoError(t, err)
	return out
}

// exec sends msg to the handler the application's router holds for its type,
// on the state of the block being built, and keeps its writes only if it
// succeeds, as a transaction would.
func (c *v1Chain) exec(msg sdk.Msg) (*sdk.Result, error) {
	c.requireSigner(msg)
	var result *sdk.Result
	err := c.deliver(func(ctx sdk.Context) error {
		handler := c.app.MsgServiceRouter().Handler(msg)
		if handler == nil {
			return fmt.Errorf("the router has no handler for %s", sdk.MsgTypeURL(msg))
		}
		var err error
		result, err = handler(ctx, msg)
		return err
	})
	return result, err
}

// v1Signers maps a message type to the field its transaction signer must
// equal: a handler that trusts its address field relies on the signer
// annotation in the wire descriptor, which only a real transaction checks.
var v1Signers = map[string]func(sdk.Msg) string{
	"/task.v1.MsgBuilderHeartbeat":            func(m sdk.Msg) string { return m.(*tasktypes.MsgBuilderHeartbeat).BuilderAddress },
	"/task.v1.MsgDeclareOperatorEnvClass":     func(m sdk.Msg) string { return m.(*tasktypes.MsgDeclareOperatorEnvClass).OperatorAddress },
	"/task.v1.MsgSubmitReferenceVerdict":      func(m sdk.Msg) string { return m.(*tasktypes.MsgSubmitReferenceVerdict).ReferenceOperator },
	"/task.v1.MsgBatchSubmitInferReceipts":    func(m sdk.Msg) string { return m.(*tasktypes.MsgBatchSubmitInferReceipts).SubmitterAddress },
	"/task.v1.MsgBatchAttestMaterialReceipts": func(m sdk.Msg) string { return m.(*tasktypes.MsgBatchAttestMaterialReceipts).SubmitterAddress },
	"/task.v1.MsgBatchSubmitVerifyCommit":     func(m sdk.Msg) string { return m.(*tasktypes.MsgBatchSubmitVerifyCommit).SubmitterAddress },
	"/task.v1.MsgBatchSubmitVerifyResult":     func(m sdk.Msg) string { return m.(*tasktypes.MsgBatchSubmitVerifyResult).SubmitterAddress },
	"/task.v1.MsgRecordDispatch":              func(m sdk.Msg) string { return m.(*tasktypes.MsgRecordDispatch).SubmitterAddress },
	"/task.v1.MsgCreateSession":               func(m sdk.Msg) string { return m.(*tasktypes.MsgCreateSession).SignerAddress },
	"/task.v1.MsgSetReferenceVerifiers":       func(m sdk.Msg) string { return m.(*tasktypes.MsgSetReferenceVerifiers).Authority },
	"/task.v1.MsgUpdateTaskParams":            func(m sdk.Msg) string { return m.(*tasktypes.MsgUpdateTaskParams).Authority },
	"/task.v1.MsgSubmitSignedMaterialReceipt": func(m sdk.Msg) string { return m.(*tasktypes.MsgSubmitSignedMaterialReceipt).SubmitterAddress },
	"/task.v1.MsgResolveMaterialDispute":      func(m sdk.Msg) string { return m.(*tasktypes.MsgResolveMaterialDispute).SubmitterAddress },
	"/task.v1.MsgAttestSlowReceipts":          func(m sdk.Msg) string { return m.(*tasktypes.MsgAttestSlowReceipts).SubmitterAddress },
	"/task.v1.MsgSubmitInferReceipt":          func(m sdk.Msg) string { return m.(*tasktypes.MsgSubmitInferReceipt).SubmitterAddress },
	"/task.v1.MsgReportProbeRefusal":          func(m sdk.Msg) string { return m.(*tasktypes.MsgReportProbeRefusal).SubmitterAddress },
	"/task.v1.MsgCommitProbeBatchRoot":        func(m sdk.Msg) string { return m.(*tasktypes.MsgCommitProbeBatchRoot).SubmitterAddress },
	"/task.v1.MsgRevealProbeTask":             func(m sdk.Msg) string { return m.(*tasktypes.MsgRevealProbeTask).SubmitterAddress },
	"/task.v1.MsgReportDataUnavailable":       func(m sdk.Msg) string { return m.(*tasktypes.MsgReportDataUnavailable).SubmitterAddress },
	"/task.v1.MsgSetInfraOutage":              func(m sdk.Msg) string { return m.(*tasktypes.MsgSetInfraOutage).SubmitterAddress },
	"/task.v1.MsgWithdrawSession":             func(m sdk.Msg) string { return m.(*tasktypes.MsgWithdrawSession).SignerAddress },
	"/task.v1.MsgDeclareProbeBatch":           func(m sdk.Msg) string { return m.(*tasktypes.MsgDeclareProbeBatch).SubmitterAddress },
	"/hub.v1.MsgSwitchServiceRoleLock":        func(m sdk.Msg) string { return m.(*hubtypes.MsgSwitchServiceRoleLock).OperatorAddress },
	"/hub.v1.MsgSetModelAuditConfig":          func(m sdk.Msg) string { return m.(*hubtypes.MsgSetModelAuditConfig).Authority },
}

// requireSigner checks that the message's transaction signer, as the
// application's codec resolves it from the wire descriptor, is the address
// the handler acts for.
func (c *v1Chain) requireSigner(msg sdk.Msg) {
	c.t.Helper()
	url := sdk.MsgTypeURL(msg)
	signers, _, err := c.app.AppCodec().GetMsgV1Signers(msg)
	require.NoErrorf(c.t, err, "signers of %s", url)
	require.Lenf(c.t, signers, 1, "%s has one signer", url)
	field, ok := v1Signers[url]
	require.Truef(c.t, ok, "the test does not know the signer field of %s", url)
	require.Equalf(c.t, sdk.MustAccAddressFromBech32(field(msg)).String(), sdk.AccAddress(signers[0]).String(), "the signer of %s", url)
}

// mustExec sends msg and decodes its response into response (may be nil).
func (c *v1Chain) mustExec(msg sdk.Msg, response proto.Message) {
	c.t.Helper()
	result, err := c.exec(msg)
	require.NoErrorf(c.t, err, "%s at height %d", sdk.MsgTypeURL(msg), c.height+1)
	if response != nil {
		require.NotEmpty(c.t, result.MsgResponses)
		require.NoError(c.t, proto.Unmarshal(result.MsgResponses[0].Value, response))
	}
}

// heartbeat sends the Builders' heartbeat when one is due, so the V1 outage
// clock keeps running while the test advances.
func (c *v1Chain) heartbeat() {
	c.t.Helper()
	if c.lastHeartbeat != 0 && c.height+1-c.lastHeartbeat < int64(v1cHeartbeat) {
		return
	}
	c.mustExec(&tasktypes.MsgBuilderHeartbeat{BuilderAddress: c.builders[0], ClientHeight: uint64(c.height)}, nil)
	c.lastHeartbeat = c.height + 1
}

// run advances n blocks with heartbeats.
func (c *v1Chain) run(n int) {
	c.t.Helper()
	for i := 0; i < n; i++ {
		c.heartbeat()
		c.advance(1)
	}
}

// runUntil advances with heartbeats until done, at most limit blocks.
func (c *v1Chain) runUntil(limit int, what string, done func() bool) {
	c.t.Helper()
	for i := 0; i < limit; i++ {
		if done() {
			return
		}
		c.run(1)
	}
	require.True(c.t, done(), "%s did not happen within %d blocks (height %d)", what, limit, c.height)
}

// restart exports the committed state and boots a fresh application from it
// (every module's genesis validation, InitGenesis and InitChain's
// cross-module check run on the exported V1 rows), then goes on from there.
func (c *v1Chain) restart() {
	c.t.Helper()
	// The heartbeat history is part of the exported state, so the next
	// heartbeat keeps its spacing from the last one sent before the export.
	c.realPanelChain = c.realPanelChain.restart()
	c.requireSound()
}

// ---- registration -------------------------------------------------------------

// register configures the model's V1 audit, the reference group and the
// operators' roles and environment classes through their messages, then
// re-submits the Task parameters so the full V1 switch check of
// MsgUpdateTaskParams runs on the genesis state.
func (c *v1Chain) register() {
	t := c.t
	t.Helper()
	c.mustExec(&hubtypes.MsgSetModelAuditConfig{Authority: c.authority, Config: hubtypes.ModelAuditConfigState{
		ModelId: c.modelID, OverrideFloorTier: true, FloorTierAmount: shared.NewAmount(0), PanelVerifyRatioBps: v1cPanelRatio,
		V1AuditMaterialSupported: true,
		AllowedEnvClassIds:       []string{v1cEnv},
		DeviationConfig: &hubtypes.VerifierDeviationConfigV1{TolMeanLogprobDiffFp_1E6: v1cDeviationTolLog, TolRankDeltaRateFp_1E6: 50_000,
			TolTopkJaccardMeanFp_1E6: 50_000},
	}}, nil)
	var entries []tasktypes.ReferenceVerifierEntry
	for _, reference := range c.references {
		entries = append(entries, tasktypes.ReferenceVerifierEntry{OperatorAddress: reference.address, Active: true,
			ModelIds: [][]byte{c.modelID}, EnvClassIds: []string{v1cEnv}})
	}
	c.mustExec(&tasktypes.MsgSetReferenceVerifiers{Authority: c.authority, Entries: entries}, nil)
	for _, verifier := range c.verifiers {
		c.mustExec(&hubtypes.MsgSwitchServiceRoleLock{OperatorAddress: verifier.address, NewRole: hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER}, nil)
	}
	for _, worker := range c.workers {
		c.mustExec(&hubtypes.MsgSwitchServiceRoleLock{OperatorAddress: worker.address, NewRole: hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_WORKER}, nil)
	}
	for _, operator := range append(append([]realOperator(nil), c.workers...), c.verifiers...) {
		c.mustExec(&tasktypes.MsgDeclareOperatorEnvClass{OperatorAddress: operator.address, EnvClassId: v1cEnv, ModelId: c.modelID}, nil)
	}
	ctx := c.ctx()
	params, err := c.app.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	meta, err := c.app.TaskKeeper.GetTaskParamsMeta(ctx)
	require.NoError(t, err)
	c.mustExec(&tasktypes.MsgUpdateTaskParams{Authority: c.authority, ExpectedVersion: meta.ParamsVersion, Params: params}, nil)
}

// ---- sessions, dispatch, receipt --------------------------------------------------

func (c *v1Chain) openSessionFor(user v1cUser) []byte {
	c.t.Helper()
	var response tasktypes.MsgCreateSessionResponse
	c.mustExec(&tasktypes.MsgCreateSession{SignerAddress: user.address, InitialBuilder: c.builders[0],
		InitialDeposit: shared.NewAmount(v1cSessionDeposit)}, &response)
	return response.SessionId
}

type v1Task struct {
	*realTask
	user v1cUser
}

func signDispatchMaterial(t *testing.T, name string, message interface{ Marshal() ([]byte, error) }, key *secp.PrivateKey, set func([]byte)) {
	t.Helper()
	set(make([]byte, 64))
	raw, err := message.Marshal()
	require.NoError(t, err)
	digest, err := dispatch.SigningDigest(name, raw)
	require.NoError(t, err)
	set(dispatch.SignDigest(key, digest))
}

func dispatchDigest(t *testing.T, name string, message interface{ Marshal() ([]byte, error) }) [32]byte {
	t.Helper()
	raw, err := message.Marshal()
	require.NoError(t, err)
	digest, err := dispatch.SigningDigest(name, raw)
	require.NoError(t, err)
	return digest
}

// dispatchTask builds the complete dispatch of the session's next order to
// worker — the user's EIP-712 order, the Builder's VRF proof over the epoch
// beacon, the winner ticket, the Worker's accept and the dispatch record —
// and records it through MsgRecordDispatch.
func (c *v1Chain) dispatchTask(user v1cUser, session []byte, worker realOperator) *v1Task {
	c.t.Helper()
	task, result := c.dispatchTaskResult(user, session, worker)
	require.Equalf(c.t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, result.Status, "dispatch result %+v", result)
	return task
}

// dispatchTaskResult records the dispatch and returns the item's result,
// applied or not.
func (c *v1Chain) dispatchTaskResult(user v1cUser, session []byte, worker realOperator) (*v1Task, *tasktypes.BatchItemResultV1) {
	c.t.Helper()
	stream, err := c.app.TaskKeeper.ReadStream(c.ctx(), tasktypes.NewSessionStoreKey(session))
	require.NoError(c.t, err)
	sequence := stream.NextExpectedSequence
	d := c.buildDispatch(user, session, worker, sequence, uint64(c.height+1), realHash(fmt.Sprintf("v1-input-%d", sequence), session), nil)
	return c.recordDispatch(user, d)
}

// v1Dispatch is the dispatch material of one order.
type v1Dispatch struct {
	signed   tasktypes.SignedOrderV2
	ticket   *tasktypes.DispatchTicketV1
	accept   *tasktypes.DispatchAcceptV1
	record   *tasktypes.DispatchRecordV1
	taskID   [32]byte
	taskHash [32]byte
	worker   realOperator
	session  []byte
}

// buildDispatch signs the order of sequence issued at earliest, with the
// given input hash, and the Builder's and the Worker's dispatch material for
// it. rootDigest, when set, is the handraise root digest the ticket names.
func (c *v1Chain) buildDispatch(user v1cUser, session []byte, worker realOperator, sequence, earliest uint64, input, rootDigest []byte) *v1Dispatch {
	t := c.t
	t.Helper()
	ctx := c.ctx()
	height := earliest
	tk, hub := c.app.TaskKeeper, c.app.HubKeeper
	builder := c.builders[0]
	builderKey := v1cOperatorSecp(c.builderKeys[builder])
	stream, err := tk.ReadStream(ctx, tasktypes.NewSessionStoreKey(session))
	require.NoError(t, err)
	params, err := tk.Params.Get(ctx)
	require.NoError(t, err)
	hubParams := hub.GetHubParams(ctx)
	set, err := hub.GetBuilderSetForHeight(ctx, height)
	require.NoError(t, err)

	order := sessionfixture.CoreOrder(t)
	order.ChainId, order.UserAddress, order.SessionId, order.OrderSequence = realPanelChainID, user.address, bytes.Clone(session), sequence
	order.ModelId, order.ProfileVersion, order.TaskType = bytes.Clone(c.modelID), 1, shared.TaskType_TASK_TYPE_CHAT
	order.InputHash = bytes.Clone(input)
	order.GenerationParams.MaxOutputTokens = v1cMaxTokens
	order.PriceBid, order.MaxFee = shared.NewAmount(v1cPriceBid), shared.NewAmount(v1cMaxFee)
	order.EarliestSubmitHeight = height
	order.OrderExpireHeight = height + params.Dispatch.MaxOrderLifetimeBlocks
	order.SessionAnchorHeight = height
	order.BuilderSetId, order.BuilderSetHash = set.BuilderSetId, bytes.Clone(set.BuilderSetHash)
	order.TimeoutBucketVersion = 1
	taskHash, err := tasktypes.TaskOrderHash(order)
	require.NoError(t, err)
	eip712, err := tasktypes.BuildTaskOrderEIP712Digest(1, hubParams.BusinessDenom, order, taskHash[:])
	require.NoError(t, err)
	compact := ecdsa.SignCompact(user.key, eip712.SigningDigest[:], false)
	signed := tasktypes.SignedOrderV2{Order: order, SignatureScheme: tasktypes.SignatureSchemeEIP712, SignatureChainId: 1,
		UserSignature: append(append([]byte(nil), compact[1:]...), compact[0])}
	taskID, err := tasktypes.DeriveTaskIDFromRawSession(session, sequence)
	require.NoError(t, err)

	epochLength := hubParams.EpochLengthBlocks
	epoch := height / epochLength
	reference := epoch * epochLength
	beacon, found := hub.GetBeaconForDomain(ctx, shared.DomainDispatchVRFInputV1, int64(reference))
	require.True(t, found, "epoch-start beacon at %d", reference)
	alpha := dispatchDigest(t, "task.v1.DispatchVrfInputV1", &tasktypes.DispatchVrfInputV1{ChainId: realPanelChainID, Epoch: epoch,
		EpochSeed: beacon.Randomness, SessionId: session, OrderSequence: sequence})
	proof, randomness, err := dispatch.ProveDispatchVRF(c.builderVrf[builder], alpha[:])
	require.NoError(t, err)
	pool, err := hub.CurrentCandidatePool.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, epoch, pool.Epoch, "the current candidate pool is the order's epoch pool")
	slot, err := hub.ReadOperatorCandidateSlot(ctx, worker.address)
	require.NoError(t, err)
	builderBinding, err := hub.GetCurrentServiceKey(ctx, shared.ParticipantTypeBuilder, builder)
	require.NoError(t, err)
	workerNonce := c.nonce(ctx, worker)
	member := &tasktypes.CandidateMemberRefV1{CandidatePoolSnapshotId: bytes.Clone(pool.SnapshotId), Slot: slot.Slot, SlotVersion: slot.SlotVersion, OperatorAddress: worker.address}
	ticket := &tasktypes.DispatchTicketV1{ServiceAuthorizationNonce: builderBinding.AuthorizationNonce, SchemaVersion: 1, ChainId: realPanelChainID,
		TaskId: taskID[:], TaskHash: taskHash[:], SessionId: session, OrderSequence: sequence, BuilderAddress: builder, ReferenceHeight: reference,
		CandidatePoolSnapshotId: member.CandidatePoolSnapshotId, VrfEpoch: epoch, VrfOutput: randomness[:], VrfProof: proof,
		RandomnessScheme: tasktypes.DispatchRandomnessSchemeV1_DISPATCH_RANDOMNESS_SCHEME_V1_BUILDER_VRF,
		RosterHash:       realHash("roster", taskID[:]), HandraiseRootDigest: rootDigest, DispatchRound: 0, Rank: 0,
		Target: member, AcceptDeadlineMs: 1000, InputHash: order.InputHash, BoundChangeHeight: stream.BoundChangeHeight,
		StickyAnchorSequence: sequence, StickyRunCount: 1}
	if ticket.HandraiseRootDigest == nil {
		ticket.HandraiseRootDigest = realHash("handraise-root", taskID[:])
	}
	signDispatchMaterial(t, "task.v1.DispatchTicketV1", ticket, builderKey, func(s []byte) { ticket.BuilderServiceSignature = s })
	ticketHash := dispatchDigest(t, "task.v1.DispatchTicketV1", ticket)
	accept := &tasktypes.DispatchAcceptV1{SchemaVersion: 1, ChainId: realPanelChainID, TaskId: taskID[:], TaskHash: taskHash[:],
		DispatchTicketHash: ticketHash[:], Member: member, ServiceAuthorizationNonce: workerNonce}
	signDispatchMaterial(t, "task.v1.DispatchAcceptV1", accept, v1cOperatorSecp(worker), func(s []byte) { accept.ServiceSignature = s })
	record := &tasktypes.DispatchRecordV1{ServiceAuthorizationNonce: builderBinding.AuthorizationNonce, SchemaVersion: 1, ChainId: realPanelChainID,
		TaskId: taskID[:], TaskHash: taskHash[:], SessionId: session, OrderSequence: sequence, BuilderAddress: builder, ReferenceHeight: reference,
		CandidatePoolSnapshotId: member.CandidatePoolSnapshotId, VrfEpoch: epoch, VrfOutput: randomness[:], VrfProof: proof,
		RandomnessScheme: ticket.RandomnessScheme, BoundChangeHeight: ticket.BoundChangeHeight, StickyAnchorSequence: sequence, StickyRunCount: 1,
		DispatchTicketHash: ticketHash[:], Rounds: []*tasktypes.DispatchRoundV1{{DispatchRound: 0, HandraiseRootDigest: ticket.HandraiseRootDigest,
			RosterHash: ticket.RosterHash, Attempts: []*tasktypes.DispatchAttemptV1{{DispatchTicketHash: ticketHash[:], Rank: 0, Member: member,
				Outcome: tasktypes.DispatchAttemptOutcomeV1_DISPATCH_ATTEMPT_OUTCOME_V1_ACCEPTED, RejectDigestOrZero32: make([]byte, 32)}}}}}
	signDispatchMaterial(t, "task.v1.DispatchRecordV1", record, builderKey, func(s []byte) { record.BuilderServiceSignature = s })

	return &v1Dispatch{signed: signed, ticket: ticket, accept: accept, record: record, taskID: taskID, taskHash: taskHash, worker: worker, session: session}
}

// recordDispatch sends the dispatch through MsgRecordDispatch.
func (c *v1Chain) recordDispatch(user v1cUser, d *v1Dispatch) (*v1Task, *tasktypes.BatchItemResultV1) {
	c.t.Helper()
	var response tasktypes.MsgRecordDispatchResponse
	c.mustExec(&tasktypes.MsgRecordDispatch{SubmitterAddress: c.builders[0], Entries: []*tasktypes.DispatchRecordEntryV1{{
		Entry: &tasktypes.DispatchRecordEntryV1_Dispatch{Dispatch: &tasktypes.DispatchEntryV1{SignedOrder: &d.signed, Record: d.record, WinnerTicket: d.ticket, Accept: d.accept}},
	}}}, &response)
	require.Len(c.t, response.Results, 1)
	return &v1Task{realTask: &realTask{id: d.taskID[:], key: tasktypes.NewTaskKey(d.taskID[:]), worker: d.worker, session: d.session}, user: user}, response.Results[0]
}

// receipt sends the Worker's signed receipt in the Builder's V1 receipt batch.
func (c *v1Chain) receipt(task *v1Task) { c.receiptWith(task, false) }

// receiptWith sends the receipt; opsForce asks the draw to audit the task.
func (c *v1Chain) receiptWith(task *v1Task, opsForce bool) {
	c.receiptBilling(task, opsForce, tasktypes.BillingCheckStatusV1_BILLING_CHECK_STATUS_V1_VERIFIED, v1cGenerated)
}

// signedReceipt is the Worker's signed inference receipt of the task.
func (c *v1Chain) signedReceipt(task *v1Task) tasktypes.InferReceiptV3 {
	t := c.t
	t.Helper()
	ctx := c.ctx()
	core, err := c.app.TaskKeeper.TaskCore.Get(ctx, task.key)
	require.NoError(t, err)
	assignment, err := c.app.TaskKeeper.ReadTaskAssignment(ctx, task.key)
	require.NoError(t, err)
	receipt := tasktypes.InferReceiptV3{
		SchemaVersion: 3, ChainId: realPanelChainID, TaskId: task.id, TaskHash: core.AcceptedTaskHash,
		WorkerOperatorAddress: task.worker.address, ServiceAuthorizationNonce: c.nonce(ctx, task.worker),
		GenerationParamsDigest: assignment.GenerationParamsDigest, OutputHash: realHash("output", task.id), OutputSizeBytes: 4,
		RequiredEvidenceCommitments: []tasktypes.EvidenceCommitmentV1{
			{EvidenceKind: shared.EvidenceKind_EVIDENCE_KIND_WORKER_VALUE_OPENING, EvidenceHashOrRoot: realHash("values", task.id), EncodedSizeBytes: 100},
			{EvidenceKind: shared.EvidenceKind_EVIDENCE_KIND_WORKER_TOKEN_OPENING, EvidenceHashOrRoot: realHash("tokens", task.id),
				EncodedSizeBytes: 8 + 4*(5+v1cGenerated)},
		},
		ExpiryHeight: uint64(c.height) + 50, GeneratedTokenCount: v1cGenerated, OutputLeafCount: 2,
		OutputKeyCommitment: make([]byte, 32), WorkerTokenKeyCommitment: make([]byte, 32),
		WorkerValueKeyCommitment: make([]byte, 32), CiphertextOutputRoot: make([]byte, 32),
		DispatchTicketHash: assignment.DispatchTicketHash,
	}
	digest, err := tasktypes.InferReceiptSigningDigest(receipt)
	require.NoError(t, err)
	receipt.ServiceSignature = c.sign(task.worker, digest)
	return receipt
}

// receiptBilling sends the receipt in the Builder's batch with the given
// billing check status.
func (c *v1Chain) receiptBilling(task *v1Task, opsForce bool, billing tasktypes.BillingCheckStatusV1, units uint64) {
	t := c.t
	t.Helper()
	var response tasktypes.MsgBatchSubmitInferReceiptsResponse
	c.mustExec(&tasktypes.MsgBatchSubmitInferReceipts{SubmitterAddress: c.builders[0], Entries: []tasktypes.BatchReceiptEntryV1{{
		Receipt: c.signedReceipt(task), OpsForceAudit: opsForce, BillingStatus: billing, AttestedBillingUnits: units,
	}}}, &response)
	require.Len(t, response.Results, 1)
	require.Equalf(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Results[0].Status, "receipt result %+v", response.Results[0])
}

func (c *v1Chain) meta(task *v1Task) tasktypes.TaskAuditMetaState {
	c.t.Helper()
	meta, err := c.app.TaskKeeper.V1.AuditMeta.Get(c.ctx(), task.key)
	require.NoError(c.t, err)
	return meta
}

func (c *v1Chain) hasPanel(task *v1Task) bool {
	has, err := c.app.TaskKeeper.V1C3.Panel.Has(c.ctx(), task.key)
	require.NoError(c.t, err)
	return has
}

func (c *v1Chain) panel(task *v1Task) tasktypes.V1PanelAssignmentState {
	c.t.Helper()
	panel, err := c.app.TaskKeeper.V1C3.Panel.Get(c.ctx(), task.key)
	require.NoError(c.t, err)
	return panel
}

func (c *v1Chain) concluded(task *v1Task) bool {
	meta, err := c.app.TaskKeeper.V1.AuditMeta.Get(c.ctx(), task.key)
	if err != nil {
		// The audit record goes with the task's detail cleanup.
		return false
	}
	return meta.Conclusion != tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED
}

// drawn runs blocks until the task's draw seed is fixed and the draw is done.
func (c *v1Chain) drawn(task *v1Task) tasktypes.TaskAuditMetaState {
	c.t.Helper()
	c.runUntil(400, "the V1 draw", func() bool {
		meta := c.meta(task)
		return meta.Sampled || meta.Conclusion != tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSPECIFIED
	})
	return c.meta(task)
}

// attest locks the task's audit material through the Builder's batch.
func (c *v1Chain) attest(task *v1Task) {
	c.t.Helper()
	var response tasktypes.MsgBatchAttestMaterialReceiptsResponse
	c.mustExec(&tasktypes.MsgBatchAttestMaterialReceipts{SubmitterAddress: c.builders[0], Items: []tasktypes.MaterialReceiptAttestationV1{{
		TaskId: task.id, MaterialBundleHash: realHash("material", task.id), MaterialSizeBytes: 4096, LockedAtHeight: uint64(c.height),
		AuditKeyFingerprint: realHash("audit-key", task.id),
	}}}, &response)
	require.Len(c.t, response.Results, 1)
	require.Equalf(c.t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Results[0].Status, "material result %+v", response.Results[0])
}

// ---- votes --------------------------------------------------------------------------

type v1Vote struct {
	mean    uint32
	billing tasktypes.BillingCheckVerdictV1
	units   uint64
}

func v1PassVote() v1Vote {
	return v1Vote{mean: v1cPassMean, billing: tasktypes.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, units: v1cGenerated}
}

func v1HardRejectVote() v1Vote {
	return v1Vote{mean: v1cHardRejectMean, billing: tasktypes.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, units: v1cGenerated}
}

func (v v1Vote) summary() tasktypes.MetricSummaryV1 {
	return tasktypes.MetricSummaryV1{
		FiniteCount: uint32(v1cGenerated), MeanAbsLogprobDiffFp_1E6: v.mean, AbsLogprobDiffP95Fp_1E6: v.mean, AbsLogprobDiffP99Fp_1E6: v.mean,
		XTopkJaccardMeanFp_1E6: &tasktypes.MetricSummaryV1_TopkJaccardMeanFp_1E6{TopkJaccardMeanFp_1E6: 1_000_000},
		XUnionJsP99Fp_1E6:      &tasktypes.MetricSummaryV1_UnionJsP99Fp_1E6{UnionJsP99Fp_1E6: 0},
		ComparedTopkCount:      uint32(v1cGenerated), ComparedRankCount: uint32(v1cGenerated),
	}
}

// revealMsg is operator's schema 4 reveal of vote.
func (c *v1Chain) revealMsg(ctx sdk.Context, task *v1Task, operator realOperator, vote v1Vote) tasktypes.ResultReceiptV3 {
	t := c.t
	t.Helper()
	root, err := tasktypes.V1PanelValueRoot(tasktypes.V1PanelResultInput{
		ChainID: realPanelChainID, TaskID: task.id, VerifyRound: 1, VerifierOperatorAddress: operator.address,
		MetricSummary: vote.summary(), BillingCheckVerdict: vote.billing, VerifiedBillingUnits: vote.units,
	})
	require.NoError(t, err)
	assignment, err := c.app.TaskKeeper.ReadTaskAssignment(ctx, task.key)
	require.NoError(t, err)
	receipt := tasktypes.ResultReceiptV3{
		SchemaVersion: tasktypes.ResultReceiptSchemaVersionV1Panel, ChainId: realPanelChainID, TaskId: task.id, VerifyRound: 1,
		VerifierOperatorAddress: operator.address, ServiceAuthorizationNonce: c.nonce(ctx, operator),
		GenerationParamsDigest: assignment.GenerationParamsDigest, MetricRoot: realHash("metric-root", task.id), MetricSummary: vote.summary(),
		AggregateProofHash: realHash("aggregate", task.id), VerifierEvidenceBundleHash: realHash("bundle-"+operator.address, task.id),
		VerifierEvidenceManifestSizeBytes: 1, Salt: realHash("salt-"+operator.address, task.id), ExpiryHeight: uint64(ctx.BlockHeight()) + 1_000,
		VerifierValueRoot: root[:], MetricLeafCount: uint32(v1cGenerated), VerifierEvidenceKeyCommitment: make([]byte, 32),
		BillingCheckVerdict: vote.billing, VerifiedBillingUnits: vote.units,
	}
	digest, err := tasktypes.ResultReceiptSigningDigest(receipt)
	require.NoError(t, err)
	receipt.ServiceSignature = c.sign(operator, digest)
	return receipt
}

func (c *v1Chain) commitVote(task *v1Task, operator realOperator, vote v1Vote) error {
	return c.deliver(func(ctx sdk.Context) error {
		receipt := c.revealMsg(ctx, task, operator, vote)
		core, err := c.app.TaskKeeper.TaskCore.Get(ctx, task.key)
		require.NoError(c.t, err)
		hash, err := tasktypes.ResultCommitmentHash(realPanelChainID, task.id, core.AcceptedTaskHash, 1, operator.address, receipt.VerifierValueRoot, receipt.Salt)
		require.NoError(c.t, err)
		commit := tasktypes.VerifyCommitV1{SchemaVersion: 1, ChainId: realPanelChainID, TaskId: task.id, VerifyRound: 1,
			VerifierOperatorAddress: operator.address, ServiceAuthorizationNonce: c.nonce(ctx, operator), CommitHash: hash[:],
			ExpiryHeight: uint64(ctx.BlockHeight()) + 1_000}
		digest, err := tasktypes.VerifyCommitSigningDigest(commit)
		require.NoError(c.t, err)
		commit.ServiceSignature = c.sign(operator, digest)
		msg := &tasktypes.MsgBatchSubmitVerifyCommit{SubmitterAddress: c.builders[0], Commits: []tasktypes.VerifyCommitV1{commit}}
		c.requireSigner(msg)
		_, err = c.app.MsgServiceRouter().Handler(msg)(ctx, msg)
		return err
	})
}

func (c *v1Chain) revealVote(task *v1Task, operator realOperator, vote v1Vote) error {
	return c.deliver(func(ctx sdk.Context) error {
		msg := &tasktypes.MsgBatchSubmitVerifyResult{SubmitterAddress: c.builders[0], Receipts: []tasktypes.ResultReceiptV3{c.revealMsg(ctx, task, operator, vote)}}
		c.requireSigner(msg)
		_, err := c.app.MsgServiceRouter().Handler(msg)(ctx, msg)
		return err
	})
}

func (c *v1Chain) operatorByAddress(address string) realOperator {
	c.t.Helper()
	for _, operator := range c.operators {
		if operator.address == address {
			return operator
		}
	}
	c.t.Fatalf("unknown operator %s", address)
	return realOperator{}
}

// votePanel has every primary member commit its vote, then reveal it.
func (c *v1Chain) votePanel(task *v1Task, votes map[string]v1Vote) {
	t := c.t
	t.Helper()
	panel := c.panel(task)
	require.Len(t, panel.PrimaryVerifiers, 3)
	for _, member := range panel.PrimaryVerifiers {
		require.NoErrorf(t, c.commitVote(task, c.operatorByAddress(member), votes[member]), "commit of %s", member)
	}
	c.run(1)
	require.True(t, c.panel(task).EarlyRevealOpen, "the third commitment opens the reveal")
	for _, member := range panel.PrimaryVerifiers {
		if c.concluded(task) {
			break
		}
		require.NoErrorf(t, c.revealVote(task, c.operatorByAddress(member), votes[member]), "reveal of %s", member)
	}
}

// ---- money --------------------------------------------------------------------------

func (c *v1Chain) moduleBalance(module string) uint64 {
	return c.balance(authtypes.NewModuleAddress(module).String())
}

// requireConserved checks that the business denom was neither minted nor
// burnt, that the escrow holds exactly the sessions' balances, that the audit
// pool ledger equals its account, and every module invariant.
func (c *v1Chain) requireConserved(sessions ...[]byte) {
	t := c.t
	t.Helper()
	require.Equal(t, c.total, c.supply(), "the business-denom supply is unchanged")
	c.requireSound()
	ctx := c.ctx()
	require.NoError(t, c.app.TaskKeeper.EnsureAuditPoolCustodyInvariant(ctx, true))
	sum := uint64(0)
	for _, session := range sessions {
		stream, err := c.app.TaskKeeper.ReadStream(ctx, tasktypes.NewSessionStoreKey(session))
		require.NoError(t, err)
		balance, err := shared.ParseAmount(stream.Balance)
		require.NoError(t, err)
		sum += balance
	}
	require.Equal(t, sum, c.moduleBalance(tasktypes.EscrowModuleName), "the escrow holds exactly the sessions' balances")
}

func (c *v1Chain) sessionBalance(session []byte) uint64 {
	c.t.Helper()
	stream, err := c.app.TaskKeeper.ReadStream(c.ctx(), tasktypes.NewSessionStoreKey(session))
	require.NoError(c.t, err)
	balance, err := shared.ParseAmount(stream.Balance)
	require.NoError(c.t, err)
	return balance
}

// ---- the test ------------------------------------------------------------------------

func TestV1ChainIntegration(t *testing.T) {
	c := bootV1Chain(t)
	ctx := c.ctx()
	params, err := c.app.TaskKeeper.Params.Get(ctx)
	require.NoError(t, err)
	require.True(t, params.Verification.V1ProtocolEnabled, "the genesis switches V1 on")
	require.Equal(t, tasktypes.TaskParamsSchemaVersionV3, params.SchemaVersion)
	require.True(t, params.Verification.ForceReferenceMajority, "force_reference_majority stays on")
	require.True(t, c.app.TaskKeeper.V1AuditWired(), "the app wires C2 and C3 before InitChain")
	hubParams, err := c.app.HubKeeper.V1HubParams(ctx)
	require.NoError(t, err)
	require.Equal(t, hubtypes.HubParamsSchemaVersionV3, hubParams.SchemaVersion)

	c.run(1)
	c.register()
	t.Logf("registered at height %d", c.height)

	// The first dispatch needs the epoch-1 candidate pool and beacon.
	epochLength := c.app.HubKeeper.GetHubParams(c.ctx()).EpochLengthBlocks
	c.runUntil(int(2*epochLength), "the first epoch with a candidate pool", func() bool {
		pool, err := c.app.HubKeeper.CurrentCandidatePool.Get(c.ctx())
		return err == nil && pool.Epoch >= 1 && uint64(c.height+1) > pool.Epoch*epochLength
	})
	t.Logf("epoch 1 at height %d", c.height)

	sessionA := c.openSessionFor(c.users[0])
	sessionB := c.openSessionFor(c.users[1])
	c.run(1)
	c.requireConserved(sessionA, sessionB)

	// ---- 1. honest task, sampled (first order of the period), PASS ----
	honest := c.dispatchTask(c.users[0], sessionA, c.workers[0])
	require.Equal(t, uint64(1), c.meta(honest).DispatchSeq, "the dispatch record opens the task's V1 audit record")
	c.run(1)
	c.receipt(honest)
	meta := c.drawn(honest)
	require.True(t, meta.Sampled, "the first order of the Worker's period is always audited")
	c.runUntil(10, "the panel", func() bool { return c.hasPanel(honest) })
	panel := c.panel(honest)
	require.True(t, panel.IsReferenceMajority, "force_reference_majority gives a reference-majority panel")
	require.Equal(t, []bool{true, true, false}, panel.PrimaryIsReference)
	require.NotContains(t, panel.PrimaryVerifiers, c.workers[0].address, "the audited Worker is never on its panel")
	t.Logf("honest panel %v (reference %v), sampled at %d", panel.PrimaryVerifiers, panel.PrimaryIsReference, panel.SampledHeight)
	c.attest(honest)
	require.NotZero(t, c.panel(honest).PrimaryCommitDeadlineHeight, "the material lock opens the commit window")
	earnedBefore := map[string]uint64{}
	for _, member := range panel.PrimaryVerifiers {
		earnedBefore[member] = c.earned(member)
	}
	arrearsBefore := c.arrearsCount()
	poolBefore := c.moduleBalance(tasktypes.AuditPoolModuleName)
	// Export and import with the panel's material locked and its commit
	// window open: the V1 audit record, the C2 material lock and the C3
	// panel, seats and indexes go through genesis.
	c.restart()
	require.Equal(t, panel.PrimaryVerifiers, c.panel(honest).PrimaryVerifiers, "the panel survives export and import")
	c.votePanel(honest, map[string]v1Vote{panel.PrimaryVerifiers[0]: v1PassVote(), panel.PrimaryVerifiers[1]: v1PassVote(), panel.PrimaryVerifiers[2]: v1PassVote()})
	c.runUntil(20, "the conclusion", func() bool { return c.concluded(honest) })
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, c.meta(honest).Conclusion)
	require.False(t, c.hasPanel(honest), "the panel is released at the conclusion")
	_, settled := c.settlement(honest.realTask)
	require.True(t, settled, "a PASS settles the task")
	paidSeats := 0
	for _, member := range panel.PrimaryVerifiers {
		if c.earned(member) > earnedBefore[member] {
			paidSeats++
		}
	}
	t.Logf("verifier fees: %d seat(s) paid, %d new arrears row(s), audit pool %d -> %d",
		paidSeats, c.arrearsCount()-arrearsBefore, poolBefore, c.moduleBalance(tasktypes.AuditPoolModuleName))
	require.Equal(t, 3, paidSeats+(c.arrearsCount()-arrearsBefore), "every revealing seat is paid or owed its fee")
	c.run(2)
	c.requireConserved(sessionA, sessionB)

	// ---- 2. honest task, not sampled (tier 3 at 1 bps), settles in the draw block ----
	unsampled := c.dispatchTask(c.users[0], sessionA, c.workers[0])
	c.run(1)
	c.receipt(unsampled)
	meta = c.drawn(unsampled)
	require.False(t, meta.Sampled, "a later order of the period is drawn at the tier rate")
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNSELECTED_PASS, meta.Conclusion)
	require.False(t, c.hasPanel(unsampled), "an unsampled task gets no panel")
	_, settled = c.settlement(unsampled.realTask)
	require.True(t, settled, "an unsampled task settles in its draw block")
	c.requireConserved(sessionA, sessionB)

	// ---- 3. the reference group times out: closed unverified, paid as usual ----
	timeout := c.dispatchTask(c.users[0], sessionA, c.workers[1])
	c.run(1)
	c.receipt(timeout)
	require.True(t, c.drawn(timeout).Sampled)
	c.runUntil(10, "the panel", func() bool { return c.hasPanel(timeout) })
	panel = c.panel(timeout)
	c.attest(timeout)
	// The two reference seats disagree beyond the deviation tolerance: no
	// two-thirds agreement, so the reference group must arbitrate.
	votes := map[string]v1Vote{}
	for i, member := range panel.PrimaryVerifiers {
		votes[member] = v1PassVote()
		if i == 1 {
			votes[member] = v1Vote{mean: 200_000, billing: tasktypes.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, units: v1cGenerated}
		}
	}
	c.votePanel(timeout, votes)
	c.run(1)
	require.False(t, c.concluded(timeout))
	arb := c.panel(timeout)
	require.True(t, arb.AwaitingReferenceArb, "a split panel goes to the reference group")
	t.Logf("reference arbitration requested at %d, reason %s, deadline %d", arb.ReferenceRequestedHeight, arb.ReferenceArbReason, arb.ReferenceArbDeadlineHeight)
	backlog := c.backlog()
	require.Equal(t, uint64(1), backlog.RefArbInflight)
	c.runUntil(int(v1cReference)+20, "the reference timeout", func() bool { return c.concluded(timeout) })
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_UNVERIFIED_TIMEOUT, c.meta(timeout).Conclusion)
	_, settled = c.settlement(timeout.realTask)
	require.True(t, settled, "a reference timeout settles the task as usual")
	require.Zero(t, c.backlog().RefArbInflight)
	require.Empty(t, c.pendingVerifierPenalties(), "a reference timeout judges nobody")
	t.Logf("backlog after the timeout %+v", c.backlog())
	c.requireConserved(sessionA, sessionB)
	timeoutPanel := panel

	// ---- 3b. an independent seat votes against both references: PASS, and the wrong vote is slashed after the publication window ----
	wrong := c.dispatchTask(c.users[0], sessionA, c.workers[1])
	c.run(1)
	c.receiptWith(wrong, true)
	wrongMeta := c.drawn(wrong)
	require.True(t, wrongMeta.Sampled, "an operations-forced audit is always drawn")
	require.Equal(t, tasktypes.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_OPS_FORCE, wrongMeta.TriggerKind)
	c.runUntil(10, "the panel", func() bool { return c.hasPanel(wrong) })
	panel = c.panel(wrong)
	c.attest(wrong)
	votes = c.allVotes(wrong, v1PassVote())
	var wrongVoter string
	for i, member := range panel.PrimaryVerifiers {
		if !panel.PrimaryIsReference[i] {
			wrongVoter = member
			votes[member] = v1HardRejectVote()
		}
	}
	require.NotEmpty(t, wrongVoter)
	wrongBondBefore := c.bond(wrongVoter)
	c.votePanel(wrong, votes)
	c.runUntil(20, "the conclusion", func() bool { return c.concluded(wrong) })
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, c.meta(wrong).Conclusion, "the two agreeing references conclude")
	penalties := c.pendingVerifierPenalties()
	require.Len(t, penalties, 1, "the independent seat that deviated from both references voted wrongly")
	require.Equal(t, wrongVoter, penalties[0].Verifier)
	t.Logf("pending verifier penalty %+v", penalties[0])
	require.Equal(t, wrongBondBefore.ActiveBond, c.bond(wrongVoter).ActiveBond, "the wrong-vote slash waits for the publication window")
	c.requireConserved(sessionA, sessionB)

	// ---- 3c. the reference group arbitrates in time ----
	arbitrated := c.dispatchTask(c.users[0], sessionA, c.workers[1])
	c.run(1)
	c.receiptWith(arbitrated, true)
	require.True(t, c.drawn(arbitrated).Sampled)
	c.runUntil(10, "the panel", func() bool { return c.hasPanel(arbitrated) })
	panel = c.panel(arbitrated)
	c.attest(arbitrated)
	votes = c.allVotes(arbitrated, v1PassVote())
	votes[panel.PrimaryVerifiers[1]] = v1Vote{mean: 200_000, billing: tasktypes.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, units: v1cGenerated}
	c.votePanel(arbitrated, votes)
	c.run(1)
	require.True(t, c.panel(arbitrated).AwaitingReferenceArb)
	referee := c.references[2]
	refereeEarned := c.earned(referee.address)
	c.mustExec(&tasktypes.MsgSubmitReferenceVerdict{TaskId: arbitrated.id, ReferenceOperator: referee.address,
		MetricSummary: v1PassVote().summary(), BillingCheckVerdict: tasktypes.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED,
		VerifiedBillingUnits: v1cGenerated, EvidenceDigest: realHash("reference-evidence", arbitrated.id)}, nil)
	require.True(t, c.concluded(arbitrated), "the first valid reference verdict concludes")
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_PASS, c.meta(arbitrated).Conclusion)
	c.run(2)
	t.Logf("referee earned %d -> %d", refereeEarned, c.earned(referee.address))
	require.Greater(t, c.earned(referee.address), refereeEarned, "the reference group is paid its arbitration fee")
	c.requireConserved(sessionA, sessionB)

	// ---- 3d. a consistent gray verdict: refunded, not settled ----
	gray := c.dispatchTask(c.users[0], sessionA, c.workers[1])
	c.run(1)
	c.receiptWith(gray, true)
	require.True(t, c.drawn(gray).Sampled)
	c.runUntil(10, "the panel", func() bool { return c.hasPanel(gray) })
	c.attest(gray)
	balanceBeforeGray := c.sessionBalance(sessionA)
	earnedBeforeGray := c.earned(c.workers[1].address)
	grayVote := v1Vote{mean: 150_000, billing: tasktypes.BillingCheckVerdictV1_BILLING_CHECK_VERDICT_V1_PASSED, units: v1cGenerated}
	c.votePanel(gray, c.allVotes(gray, grayVote))
	c.runUntil(20, "the conclusion", func() bool { return c.concluded(gray) })
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_GRAY, c.meta(gray).Conclusion)
	require.Equal(t, balanceBeforeGray, c.sessionBalance(sessionA), "a gray verdict refunds the user in full")
	require.Equal(t, earnedBeforeGray, c.earned(c.workers[1].address), "a gray verdict pays the Worker nothing")
	c.requireConserved(sessionA, sessionB)

	// ---- 4. a cheating Worker: hard reject, escalation, second session, slash after publication ----
	cheater := c.workers[2]
	bondBefore := c.bond(cheater.address)
	first := c.dispatchTask(c.users[0], sessionA, cheater)
	c.run(1)
	c.receipt(first)
	require.True(t, c.drawn(first).Sampled)
	c.runUntil(10, "the panel", func() bool { return c.hasPanel(first) })
	c.attest(first)
	balanceBeforeReject := c.sessionBalance(sessionA)
	c.votePanel(first, c.allVotes(first, v1HardRejectVote()))
	c.runUntil(20, "the conclusion", func() bool { return c.concluded(first) })
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT, c.meta(first).Conclusion)
	t.Logf("session A balance across the hard reject: %d -> %d", balanceBeforeReject, c.sessionBalance(sessionA))
	escalation, err := c.app.TaskKeeper.V1C2.Escalation.Get(c.ctx(), tasktypes.AddrKey(sdk.MustAccAddressFromBech32(cheater.address)))
	require.NoError(t, err)
	require.True(t, escalation.Active, "the first hard reject opens an escalation")
	require.Equal(t, bondBefore.ActiveBond, c.bond(cheater.address).ActiveBond, "one hard reject slashes nothing")
	c.requireConserved(sessionA, sessionB)

	second := c.dispatchTask(c.users[1], sessionB, cheater)
	c.run(1)
	c.receipt(second)
	secondMeta := c.drawn(second)
	require.True(t, secondMeta.Sampled, "an escalation audits the Worker's next orders")
	require.Equal(t, tasktypes.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_ESCALATION, secondMeta.TriggerKind)
	c.runUntil(10, "the panel", func() bool { return c.hasPanel(second) })
	c.attest(second)
	c.votePanel(second, c.allVotes(second, v1HardRejectVote()))
	c.runUntil(20, "the conclusion", func() bool { return c.concluded(second) })
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT, c.meta(second).Conclusion)
	effects := c.pendingCheatEffects(cheater.address)
	require.Len(t, effects, 1, "a second hard reject from another session confirms the cheat")
	effect := effects[0]
	t.Logf("pending cheat effect %+v", effect)
	require.Equal(t, uint32(500), effect.SlashBps, "the first confirmed cheat is the 5%% step")
	require.Greater(t, effect.ExecuteAtHeight, uint64(c.height), "the slash waits for the publication window")
	require.False(t, effect.BrakeWithheld, "the model brake does not withhold the first case")
	require.Equal(t, bondBefore.ActiveBond, c.bond(cheater.address).ActiveBond, "nothing is slashed inside the publication window")
	require.NotZero(t, c.bond(cheater.address).PauseReasons&8, "a pending cheat pauses the Worker's dispatch at once")
	_, refused := c.dispatchTaskResult(c.users[0], sessionA, cheater)
	t.Logf("dispatch to the paused cheater: %+v", refused)
	require.NotEqual(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, refused.Status, "a paused Worker cannot win a dispatch")
	fundBefore := c.moduleBalance(hubtypes.SecurityFundModuleName)
	// Export and import with the cheat effect pending and the batch held.
	c.restart()
	require.Len(t, c.pendingCheatEffects(cheater.address), 1, "the pending cheat effect survives export and import")
	c.runUntil(int(effect.ExecuteAtHeight-uint64(c.height))+20, "the cheat effect", func() bool {
		return len(c.pendingCheatEffects(cheater.address)) == 0
	})
	bondAfter := c.bond(cheater.address)
	t.Logf("cheater bond %d -> %d, security fund %d -> %d", bondBefore.ActiveBond, bondAfter.ActiveBond, fundBefore, c.moduleBalance(hubtypes.SecurityFundModuleName))
	require.Less(t, bondAfter.ActiveBond, bondBefore.ActiveBond, "the confirmed cheat is slashed after the publication window")
	require.Greater(t, c.moduleBalance(hubtypes.SecurityFundModuleName), fundBefore, "the slash goes to the security fund")
	c.requireConserved(sessionA, sessionB)

	// ---- 5. the honest Worker's batch is paid after its period and publication window ----
	c.runUntil(int(2*v1cPeriod), "the honest Worker's batch payout", func() bool { return c.earned(c.workers[0].address) > 0 })
	t.Logf("honest Worker earned %d by height %d; verifier arrears rows left %d; audit pool %d",
		c.earned(c.workers[0].address), c.height, c.arrearsCount(), c.moduleBalance(tasktypes.AuditPoolModuleName))
	for _, member := range timeoutPanel.PrimaryVerifiers {
		t.Logf("timed-out panel member %s earned %d", member, c.earned(member))
		require.NotZero(t, c.earned(member), "a seat that revealed is paid even when the reference group times out")
	}
	require.Empty(t, c.pendingVerifierPenalties(), "the wrong-vote slash has run")
	t.Logf("wrong voter %s bond %d -> %d", wrongVoter, wrongBondBefore.ActiveBond, c.bond(wrongVoter).ActiveBond)
	require.Less(t, c.bond(wrongVoter).ActiveBond, wrongBondBefore.ActiveBond, "the wrong vote is slashed after the publication window")
	require.Zero(t, c.arrearsCount(), "the verifier arrears are paid once the audit pool holds the fees")
	c.requireConserved(sessionA, sessionB)
}

// A genesis that switches the V1 protocol on is held to the switch check of
// MsgUpdateTaskParams and its Hub counterpart: InitChain refuses one the
// messages would refuse.
func TestV1ChainGenesisSwitchCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		hook v1GenesisHook
		want string
	}{
		{"Hub schema 2", func(_ *tasktypes.GenesisState, hub *hubtypes.GenesisState) {
			hub.Params.SchemaVersion = 2
			hub.Params.Service.EnforceThirdPartyValidatorMinerSep = false
			hub.Params.Service.VerifierPauseCooldownBlocks = 0
			hub.Params.Service.MaxOperatorsPerEntity = 0
		}, "Hub schema_version 3"},
		{"proposer VRF not yet required", func(_ *tasktypes.GenesisState, hub *hubtypes.GenesisState) {
			hub.Params.Beacon.VrfRequiredFromHeight = 1_000
		}, "vrf_required_from_height to be in force"},
		{"proposer VRF never required", func(_ *tasktypes.GenesisState, hub *hubtypes.GenesisState) {
			hub.Params.Beacon.VrfRequiredFromHeight = 0
		}, "vrf_required_from_height cannot be cleared"},
		{"unbonding shorter than period and publication", func(_ *tasktypes.GenesisState, hub *hubtypes.GenesisState) {
			hub.Params.Service.ServiceUnbondingPeriodBlocks = v1cPeriod + v1cPublication - 1
		}, "service_unbonding_period_blocks must cover"},
		{"stop-dispatch-on-unbond off", func(_ *tasktypes.GenesisState, hub *hubtypes.GenesisState) {
			hub.Params.Service.StopDispatchOnUnbondRequest = false
		}, "stop_dispatch_on_unbond_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := bootV1ChainWith(t, tc.hook)
			require.Error(t, err, "InitChain refuses the V1 genesis")
			require.ErrorContains(t, err, "V1 protocol switch")
			require.ErrorContains(t, err, tc.want)
		})
	}
	// With the V1 protocol off the same Hub genesis boots: the check adds
	// nothing to a chain without V1.
	t.Run("V1 off with Hub schema 2", func(t *testing.T) {
		_, err := bootV1ChainWith(t, func(task *tasktypes.GenesisState, hub *hubtypes.GenesisState) {
			task.Params.Verification.V1ProtocolEnabled = false
			hub.Params.SchemaVersion = 2
			hub.Params.Service.EnforceThirdPartyValidatorMinerSep = false
			hub.Params.Service.VerifierPauseCooldownBlocks = 0
			hub.Params.Service.MaxOperatorsPerEntity = 0
			hub.Params.Beacon.VrfRequiredFromHeight = 0
		})
		require.NoError(t, err)
	})
}

func (c *v1Chain) allVotes(task *v1Task, vote v1Vote) map[string]v1Vote {
	votes := map[string]v1Vote{}
	for _, member := range c.panel(task).PrimaryVerifiers {
		votes[member] = vote
	}
	return votes
}

func (c *v1Chain) arrearsCount() int {
	c.t.Helper()
	count := 0
	require.NoError(c.t, c.app.TaskKeeper.V1.Arrears.Walk(c.ctx(), nil, func(uint64, tasktypes.VerifierArrearsState) (bool, error) {
		count++
		return false, nil
	}))
	return count
}

func (c *v1Chain) backlog() tasktypes.ModelEnvVerifyBacklogState {
	c.t.Helper()
	state, err := c.app.TaskKeeper.V1C3.Backlog.Get(c.ctx(), collections.Join(tasktypes.Hash32Key(c.modelID), tasktypes.Hash32Key(tasktypes.V1EnvClassHash(v1cEnv))))
	require.NoError(c.t, err)
	return state
}

func (c *v1Chain) pendingVerifierPenalties() []tasktypes.V1VerifierPendingPenaltyState {
	c.t.Helper()
	var out []tasktypes.V1VerifierPendingPenaltyState
	require.NoError(c.t, c.app.TaskKeeper.V1C3.Penalty.Walk(c.ctx(), nil, func(_ uint64, v tasktypes.V1VerifierPendingPenaltyState) (bool, error) {
		out = append(out, v)
		return false, nil
	}))
	return out
}

func (c *v1Chain) pendingCheatEffects(worker string) []tasktypes.PendingCheatEffectState {
	c.t.Helper()
	var out []tasktypes.PendingCheatEffectState
	require.NoError(c.t, c.app.TaskKeeper.V1C2.PendingEffect.Walk(c.ctx(), nil, func(_ uint64, v tasktypes.PendingCheatEffectState) (bool, error) {
		if v.Worker == worker && !v.ExecutionFailed {
			out = append(out, v)
		}
		return false, nil
	}))
	return out
}
