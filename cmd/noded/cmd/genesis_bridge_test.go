package cmd

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	storetypes "cosmossdk.io/store/types"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/crypto/ed25519"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	sdked25519 "github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	"github.com/cosmos/cosmos-sdk/runtime"
	"github.com/cosmos/cosmos-sdk/testutil"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	dcrsecp256k1 "github.com/decred/dcrd/dcrec/secp256k1/v4"
	dcrecdsa "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/stretchr/testify/require"

	"github.com/bcp-innovations/hyperlane-cosmos/util"
	ismtypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/01_interchain_security/types"
	pdtypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/02_post_dispatch/types"
	corekeeper "github.com/bcp-innovations/hyperlane-cosmos/x/core/keeper"
	coretypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/types"
	warpkeeper "github.com/bcp-innovations/hyperlane-cosmos/x/warp/keeper"
	warptypes "github.com/bcp-innovations/hyperlane-cosmos/x/warp/types"

	nodeapp "github.com/TrueOpen/node/app"
	hubkeeper "github.com/TrueOpen/node/x/hub/keeper"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

const genesisBridgeTestChainID = "trueopen-bridge-genesis-test"

// The fixed IDs are what the EVM deployer enrolls before the TrueOpen Genesis
// exists, so their exact bytes are pinned here as well as derived.
func TestGenesisBridgeObjectIDsAreFixed(t *testing.T) {
	ids := newGenesisBridgeObjectIDs()
	require.Equal(t, "0x68797065726c616e650000000000000000000000000000000000000000000000", ids.Mailbox.String())
	require.Equal(t, "0x726f757465725f69736d00000000000000000000000000050000000000000000", ids.ISM.String())
	require.Equal(t, "0x726f757465725f706f73745f6469737061746368000000030000000000000000", ids.MerkleTreeHook.String())
	require.Equal(t, "0x726f757465725f706f73745f6469737061746368000000000000000000000001", ids.DefaultHook.String())
	require.Equal(t, "0x726f757465725f61707000000000000000000000000000020000000000000000", ids.WarpToken.String())
}

// TestGenesisBridgeObjectIDsMatchUpstreamAllocation creates the same objects
// through the pinned upstream keepers on an empty store. If upstream ever
// changes a router name, type number or sequence rule, the Genesis IDs would
// stop being the ones InitChain and later governance allocation agree on, and
// this fails first.
func TestGenesisBridgeObjectIDsMatchUpstreamAllocation(t *testing.T) {
	application := newGenesisBridgeTestApp(t, genesisBridgeTestChainID)
	cdc := application.AppCodec()
	coreKey := storetypes.NewKVStoreKey(coretypes.ModuleName)
	warpKey := storetypes.NewKVStoreKey(warptypes.ModuleName)
	ctx := testutil.DefaultContextWithKeys(
		map[string]*storetypes.KVStoreKey{coretypes.ModuleName: coreKey, warptypes.ModuleName: warpKey}, nil, nil)
	accountCodec := addresscodec.NewBech32Codec(nodeapp.AccountAddressPrefix)
	gov := sdk.AccAddress(authtypes.NewModuleAddress(govtypes.ModuleName)).String()
	core := corekeeper.NewKeeper(cdc, accountCodec, runtime.NewKVStoreService(coreKey), gov, nil)
	warp := warpkeeper.NewKeeper(cdc, accountCodec, runtime.NewKVStoreService(warpKey), gov, nil, &core,
		[]int32{int32(warptypes.HYP_TOKEN_TYPE_SYNTHETIC)})

	ids := newGenesisBridgeObjectIDs()
	ism, err := core.IsmKeeper.CreateMessageIdMultisigIsm(ctx, &ismtypes.MsgCreateMessageIdMultisigIsm{
		Creator: gov, Validators: []string{"0x0000000000000000000000000000000000000001"}, Threshold: 1,
	})
	require.NoError(t, err)
	require.Equal(t, ids.ISM, ism)
	mailbox, err := core.CreateMailbox(ctx, &coretypes.MsgCreateMailbox{Owner: gov, LocalDomain: 1, DefaultIsm: ism})
	require.NoError(t, err)
	require.Equal(t, ids.Mailbox, mailbox)
	merkle, err := core.PostDispatchKeeper.CreateMerkleTreeHook(ctx, &pdtypes.MsgCreateMerkleTreeHook{Owner: gov, MailboxId: mailbox})
	require.NoError(t, err)
	require.Equal(t, ids.MerkleTreeHook, merkle)
	noop, err := core.PostDispatchKeeper.CreateNoopHook(ctx, &pdtypes.MsgCreateNoopHook{Owner: gov})
	require.NoError(t, err)
	require.Equal(t, ids.DefaultHook, noop)
	token, err := warpkeeper.NewMsgServerImpl(warp).CreateSyntheticToken(ctx, &warptypes.MsgCreateSyntheticToken{Owner: gov, OriginMailbox: mailbox})
	require.NoError(t, err)
	require.Equal(t, ids.WarpToken, token.Id)

	exported, err := core.ExportGenesis(ctx)
	require.NoError(t, err)
	require.Equal(t, genesisBridgeISMSequence, exported.IsmSequence)
	require.Equal(t, genesisBridgePostDispatchSequence, exported.PostDispatchSequence)
	require.Equal(t, genesisBridgeAppSequence, exported.AppSequence)
}

func TestApplyGenesisBridgePrintIDsNeedsNoInput(t *testing.T) {
	command := newApplyGenesisBridgeCmd()
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetArgs([]string{"--print-ids"})
	require.NoError(t, command.Execute())
	var report genesisBridgeReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	require.Equal(t, newGenesisBridgeIDReport(newGenesisBridgeObjectIDs()), report)
}

// TestApplyGenesisBridgeBootsActiveBridge is the acceptance path: a generated
// Genesis goes through the real app InitChainer, which runs the Hub import and
// ValidateBridgeUpstream against the imported Hyperlane objects, then produces
// blocks and answers BridgeStatus with the values the tool reported.
func TestApplyGenesisBridgeBootsActiveBridge(t *testing.T) {
	fixture := newGenesisBridgeFixture(t, genesisBridgeTestChainID)
	updated, report, err := applyGenesisBridge(fixture.app.AppCodec(), fixture.app.TxConfig().TxJSONDecoder(), fixture.genesis, fixture.input)
	require.NoError(t, err)
	require.Equal(t, uint32(4), report.SignerCount)
	require.Equal(t, uint32(3), report.Threshold)

	var decoded struct {
		AppState json.RawMessage `json:"app_state"`
	}
	require.NoError(t, json.Unmarshal(updated, &decoded))
	// Every module's own ValidateGenesis, as `noded genesis validate` runs it.
	var generated map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(decoded.AppState, &generated))
	basics := module.NewBasicManagerFromManager(fixture.app.ModuleManager, nil)
	require.NoError(t, basics.ValidateGenesis(fixture.app.AppCodec(), fixture.app.TxConfig(), generated))

	_, err = fixture.app.InitChain(&abci.RequestInitChain{
		ChainId:         genesisBridgeTestChainID,
		ConsensusParams: simtestutil.DefaultConsensusParams,
		AppStateBytes:   decoded.AppState,
	})
	require.NoError(t, err)
	for height := int64(1); height <= 3; height++ {
		_, err = fixture.app.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height:             height,
			Hash:               bytes.Repeat([]byte{byte(height)}, 32),
			NextValidatorsHash: fixture.validators.Hash(),
		})
		require.NoError(t, err)
		_, err = fixture.app.Commit()
		require.NoError(t, err)
	}

	ctx := fixture.app.NewContextLegacy(true, cmtproto.Header{ChainID: genesisBridgeTestChainID, Height: 4})
	status, err := hubkeeper.NewQueryServerImpl(fixture.app.HubKeeper).BridgeStatus(ctx, &hubtypes.QueryBridgeStatusRequest{})
	require.NoError(t, err)
	view := status.Status
	ids := newGenesisBridgeObjectIDs()
	require.Equal(t, hubtypes.BridgeLifecycleV1_BRIDGE_LIFECYCLE_V1_ACTIVE, view.Lifecycle)
	require.False(t, view.Frozen)
	require.Equal(t, report.USDCRouteID, util.EncodeEthHex(view.UsdcRouteId))
	require.Equal(t, fixture.input.HyperlaneLocalDomain, view.HyperlaneLocalDomain)
	require.Equal(t, fixture.input.Origin.Domain, view.OriginDomain)
	require.Equal(t, ids.Mailbox.Bytes(), view.LocalMailboxId)
	require.Equal(t, ids.WarpToken.Bytes(), view.LocalWarpTokenId)
	require.Equal(t, ids.ISM.Bytes(), view.LocalIsmId)
	require.Equal(t, "uusdc", view.BusinessDenom)
	require.Equal(t, report.SignerSetHash, util.EncodeEthHex(view.LocalSignerSetHash))
	require.Equal(t, view.LocalSignerSetHash, view.ConfirmedEvmSignerSetHash)
	require.Equal(t, fixture.input.Origin.ISMAddress, util.EncodeEthHex(view.ConfirmedEvmIsmAddress))
	require.Equal(t, uint32(3), view.Threshold)
	require.Equal(t, uint32(4), view.SignerCount)
	require.Equal(t, report.DeploymentManifestHash, util.EncodeEthHex(view.DeploymentManifestHash))
	require.Equal(t, fixture.input.Limits.InboundLimitPerEpoch, view.ActiveInboundLimitPerEpoch.AtomicUnits)
	require.Equal(t, "0", view.GenesisAllocated.AtomicUnits)
	require.Equal(t, "0", view.CurrentBankSupply.AtomicUnits)
	require.Equal(t, hubtypes.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_ARMED, view.BootstrapMode)
	require.Equal(t, fixture.input.Bootstrap.MessageID, util.EncodeEthHex(view.GetBootstrapMessageId()))
	require.Equal(t, view.UsdcRouteId, view.GetBootstrapRouteId())
	require.Equal(t, fixture.input.Bootstrap.FeePayer, view.GetBootstrapFeePayer())

	// The ISM the Mailbox defaults to must carry exactly the registered signer
	// addresses at the derived threshold, read back through the upstream query.
	request, err := (&ismtypes.QueryIsmRequest{Id: ids.ISM.String()}).Marshal()
	require.NoError(t, err)
	answer, err := fixture.app.Query(ctx, &abci.RequestQuery{Path: "/hyperlane.core.interchain_security.v1.Query/Ism", Data: request})
	require.NoError(t, err)
	require.Zero(t, answer.Code, answer.Log)
	var ismResponse ismtypes.QueryIsmResponse
	require.NoError(t, ismResponse.Unmarshal(answer.Value))
	var ism ismtypes.MessageIdMultisigISM
	require.NoError(t, ism.Unmarshal(ismResponse.Ism.Value))
	require.Equal(t, uint32(3), ism.Threshold)
	require.Equal(t, report.ISMValidators, ism.Validators)
	require.Equal(t, sdk.AccAddress(authtypes.NewModuleAddress(govtypes.ModuleName)).String(), ism.Owner)
	signers := make(map[string]struct{}, len(fixture.input.Signers))
	for _, signer := range fixture.input.Signers {
		signers[signer.SignerAddress] = struct{}{}
	}
	for _, validator := range ism.Validators {
		require.Contains(t, signers, validator)
	}

	// The enrolled router is stored in the bytes32 form warp matches senders
	// against, and the generated document has to round-trip through it.
	var appState map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(decoded.AppState, &appState))
	var warp warptypes.GenesisState
	require.NoError(t, fixture.app.AppCodec().UnmarshalJSON(appState[warptypes.ModuleName], &warp))
	require.Len(t, warp.RemoteRouters, 1)
	require.Equal(t, "0x000000000000000000000000"+fixture.input.Origin.WarpRouterAddress[2:], warp.RemoteRouters[0].RemoteRouter.ReceiverContract)
	require.Equal(t, report.RemoteRouterContract, warp.RemoteRouters[0].RemoteRouter.ReceiverContract)
}

func TestApplyGenesisBridgeRefusesUnsafeInput(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, fixture *genesisBridgeFixture)
		want   string
	}{
		{
			name: "PoP signed for another chain-id",
			mutate: func(t *testing.T, fixture *genesisBridgeFixture) {
				key := genesisBridgeTestSignerKey(0)
				fixture.input.Signers[0].PopSignature = genesisBridgeTestPoP(t, key, "another-chain", fixture.input.Signers[0].OperatorAddress)
			},
			want: "PoP",
		},
		{
			name: "non-zero business denom balance",
			mutate: func(t *testing.T, fixture *genesisBridgeFixture) {
				fixture.mutateAppState(t, func(appState map[string]json.RawMessage) {
					var bank banktypes.GenesisState
					require.NoError(t, fixture.app.AppCodec().UnmarshalJSON(appState[banktypes.ModuleName], &bank))
					coin := sdk.NewCoin("uusdc", sdkmath.NewInt(1))
					bank.Balances[0].Coins = bank.Balances[0].Coins.Add(coin)
					bank.Supply = bank.Supply.Add(coin)
					encoded, err := fixture.app.AppCodec().MarshalJSON(&bank)
					require.NoError(t, err)
					appState[banktypes.ModuleName] = encoded
				})
			},
			want: "must hold zero uusdc",
		},
		{
			name: "fewer than four signers",
			mutate: func(t *testing.T, fixture *genesisBridgeFixture) {
				fixture.input.Signers = fixture.input.Signers[:3]
			},
			want: "at least 4 signers",
		},
		{
			name: "signer operator is not a genesis validator",
			mutate: func(t *testing.T, fixture *genesisBridgeFixture) {
				stranger := sdk.AccAddress(bytes.Repeat([]byte{0x66}, 20)).String()
				fixture.input.Signers[0].OperatorAddress = stranger
				fixture.input.Signers[0].PopSignature = genesisBridgeTestPoP(t, genesisBridgeTestSignerKey(0), genesisBridgeTestChainID, stranger)
			},
			want: "is not a genesis validator",
		},
		{
			name: "genesis validator without a signer",
			mutate: func(t *testing.T, fixture *genesisBridgeFixture) {
				fixture.addValidator(t)
			},
			want: "5 validators but 4 bridge signers",
		},
		{
			name: "duplicate signer address",
			mutate: func(t *testing.T, fixture *genesisBridgeFixture) {
				key := genesisBridgeTestSignerKey(0)
				fixture.input.Signers[1].SignerAddress = fixture.input.Signers[0].SignerAddress
				fixture.input.Signers[1].PopSignature = genesisBridgeTestPoP(t, key, genesisBridgeTestChainID, fixture.input.Signers[1].OperatorAddress)
			},
			want: "listed twice",
		},
		{
			name: "key version other than one",
			mutate: func(t *testing.T, fixture *genesisBridgeFixture) {
				fixture.input.Signers[0].KeyVersion = 2
			},
			want: "key_version 1",
		},
		{
			name: "missing bootstrap",
			mutate: func(t *testing.T, fixture *genesisBridgeFixture) {
				fixture.input.Bootstrap = nil
			},
			want: "bootstrap is required",
		},
		{
			name: "bootstrap above the first epoch inbound limit",
			mutate: func(t *testing.T, fixture *genesisBridgeFixture) {
				fixture.input.Bootstrap.Amount = "1000000001"
			},
			want: "within the first epoch inbound limit",
		},
		{
			name: "fee payer without an auth account",
			mutate: func(t *testing.T, fixture *genesisBridgeFixture) {
				fixture.input.Bootstrap.FeePayer = sdk.AccAddress(bytes.Repeat([]byte{0x67}, 20)).String()
			},
			want: "has no genesis auth account",
		},
		{
			name: "limits disagree with hub params",
			mutate: func(t *testing.T, fixture *genesisBridgeFixture) {
				fixture.input.Limits.OutboundLimitPerEpoch = "5"
			},
			want: "does not equal hub params",
		},
		{
			name: "existing hyperlane object",
			mutate: func(t *testing.T, fixture *genesisBridgeFixture) {
				fixture.mutateAppState(t, func(appState map[string]json.RawMessage) {
					var core coretypes.GenesisState
					require.NoError(t, fixture.app.AppCodec().UnmarshalJSON(appState[coretypes.ModuleName], &core))
					core.IsmSequence = 1
					encoded, err := fixture.app.AppCodec().MarshalJSON(&core)
					require.NoError(t, err)
					appState[coretypes.ModuleName] = encoded
				})
			},
			want: "fixed object IDs assume an empty module",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newGenesisBridgeFixture(t, genesisBridgeTestChainID)
			tc.mutate(t, fixture)
			_, _, err := applyGenesisBridge(fixture.app.AppCodec(), fixture.app.TxConfig().TxJSONDecoder(), fixture.genesis, fixture.input)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestApplyGenesisBridgeFileDryRunLeavesGenesisUntouched(t *testing.T) {
	fixture := newGenesisBridgeFixture(t, genesisBridgeTestChainID)
	dir := t.TempDir()
	genesisPath := filepath.Join(dir, "genesis.json")
	inputPath := filepath.Join(dir, "bridge.json")
	require.NoError(t, os.WriteFile(genesisPath, fixture.genesis, 0o600))
	encodedInput, err := json.Marshal(fixture.input)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(inputPath, encodedInput, 0o600))

	decodeTx := fixture.app.TxConfig().TxJSONDecoder()
	dryReport, err := applyGenesisBridgeFile(fixture.app.AppCodec(), decodeTx, genesisPath, inputPath, true)
	require.NoError(t, err)
	unchanged, err := os.ReadFile(genesisPath)
	require.NoError(t, err)
	require.Equal(t, fixture.genesis, unchanged)

	report, err := applyGenesisBridgeFile(fixture.app.AppCodec(), decodeTx, genesisPath, inputPath, false)
	require.NoError(t, err)
	require.Equal(t, dryReport, report)
	// A second run must refuse instead of stacking a second bridge.
	_, err = applyGenesisBridgeFile(fixture.app.AppCodec(), decodeTx, genesisPath, inputPath, false)
	require.ErrorContains(t, err, "already carries a bridge")
}

// A document fresh from collect-gentxs has no staking validators yet; the
// signer/validator pairing must read them from the gentxs instead.
func TestGenesisValidatorOperatorsReadsGentxs(t *testing.T) {
	application := newGenesisBridgeTestApp(t, genesisBridgeTestChainID)
	operator := sdk.ValAddress(bytes.Repeat([]byte{0x42}, 20))
	create, err := stakingtypes.NewMsgCreateValidator(operator.String(), sdked25519.GenPrivKey().PubKey(),
		sdk.NewCoin(sdk.DefaultBondDenom, sdk.DefaultPowerReduction), stakingtypes.Description{Moniker: "v"},
		stakingtypes.NewCommissionRates(sdkmath.LegacyZeroDec(), sdkmath.LegacyZeroDec(), sdkmath.LegacyZeroDec()), sdkmath.OneInt())
	require.NoError(t, err)
	builder := application.TxConfig().NewTxBuilder()
	require.NoError(t, builder.SetMsgs(create))
	gentx, err := application.TxConfig().TxJSONEncoder()(builder.GetTx())
	require.NoError(t, err)

	appState := application.DefaultGenesis()
	appState[genutiltypes.ModuleName], err = application.AppCodec().MarshalJSON(&genutiltypes.GenesisState{GenTxs: []json.RawMessage{gentx}})
	require.NoError(t, err)
	operators, err := genesisValidatorOperators(application.AppCodec(), application.TxConfig().TxJSONDecoder(), appState)
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{string(operator): {}}, operators)

	_, err = genesisValidatorOperators(application.AppCodec(), nil, appState)
	require.ErrorContains(t, err, "no transaction decoder")
}

type genesisBridgeFixture struct {
	app         *nodeapp.App
	payerKey    *ethsecp256k1.PrivKey
	genesis     []byte
	input       genesisBridgeInput
	validators  *cmttypes.ValidatorSet
	extraSigner genesisBridgeSigner
}

func newGenesisBridgeTestApp(t *testing.T, chainID string) *nodeapp.App {
	t.Helper()
	database := dbm.NewMemDB()
	t.Cleanup(func() { _ = database.Close() })
	return nodeapp.New(log.NewNopLogger(), database, nil, true,
		simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()}, baseapp.SetChainID(chainID))
}

// newGenesisBridgeFixture builds a four-validator Genesis with no uusdc and a
// bridge input whose signers are one-to-one with those validators.
func newGenesisBridgeFixture(t *testing.T, chainID string) *genesisBridgeFixture {
	t.Helper()
	application := newGenesisBridgeTestApp(t, chainID)
	validators := make([]*cmttypes.Validator, 0, 4)
	for range 4 {
		validators = append(validators, cmttypes.NewValidator(ed25519.GenPrivKey().PubKey(), 1))
	}
	validatorSet := cmttypes.NewValidatorSet(validators)
	// TrueOpen accepts only eth_secp256k1 signers, and the end-to-end test
	// signs real transactions with this key.
	payerKey, err := ethsecp256k1.GenerateKey()
	require.NoError(t, err)
	payer := authtypes.NewBaseAccount(payerKey.PubKey().Address().Bytes(), payerKey.PubKey(), 0, 0)
	appState, err := simtestutil.GenesisStateWithValSet(application.AppCodec(), application.DefaultGenesis(), validatorSet,
		[]authtypes.GenesisAccount{payer}, banktypes.Balance{
			Address: payer.GetAddress().String(),
			Coins:   sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(100_000_000_000_000))),
		})
	require.NoError(t, err)
	// GenesisStateWithValSet counts every validator's bond in the supply but
	// credits the bonded pool with only one, which bank rejects for n > 1.
	var bank banktypes.GenesisState
	require.NoError(t, application.AppCodec().UnmarshalJSON(appState[banktypes.ModuleName], &bank))
	bondedPool := authtypes.NewModuleAddress(stakingtypes.BondedPoolName).String()
	for index := range bank.Balances {
		if bank.Balances[index].Address == bondedPool {
			bank.Balances[index].Coins = sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom,
				sdk.DefaultPowerReduction.MulRaw(int64(len(validators)))))
		}
	}
	appState[banktypes.ModuleName], err = application.AppCodec().MarshalJSON(&bank)
	require.NoError(t, err)
	appStateJSON, err := json.Marshal(appState)
	require.NoError(t, err)
	document, err := json.Marshal(map[string]any{
		"chain_id": chainID, "initial_height": "1", "app_state": json.RawMessage(appStateJSON),
	})
	require.NoError(t, err)

	signers := make([]genesisBridgeSigner, 0, len(validatorSet.Validators))
	for index, validator := range validatorSet.Validators {
		operator := sdk.AccAddress(validator.Address).String()
		signers = append(signers, genesisBridgeTestSigner(t, chainID, index, operator))
	}
	fixture := &genesisBridgeFixture{
		app: application, payerKey: payerKey, genesis: document, validators: validatorSet,
		extraSigner: genesisBridgeTestSigner(t, chainID, 4, sdk.AccAddress(bytes.Repeat([]byte{0x77}, 20)).String()),
		input: genesisBridgeInput{
			Version:              genesisBridgeInputVersion,
			HyperlaneLocalDomain: 4242,
			Origin: genesisBridgeOrigin{
				EIP155ChainID:     11155111,
				Domain:            11155111,
				TokenAddress:      genesisBridgeTestHex(0xa1, 20),
				WarpRouterAddress: genesisBridgeTestHex(0xa2, 20),
				MailboxAddress:    genesisBridgeTestHex(0xa3, 20),
				ISMAddress:        genesisBridgeTestHex(0xa4, 20),
				Decimals:          6,
			},
			RemoteRouterGas: "200000",
			Limits:          genesisBridgeLimits{InboundLimitPerEpoch: "1000000000", OutboundLimitPerEpoch: "1000000000"},
			Signers:         signers,
			Bootstrap: &genesisBridgeBootstrap{
				MessageID: genesisBridgeTestHex(0xb1, 32),
				Recipient: payer.GetAddress().String(),
				Amount:    "25000000",
				FeePayer:  payer.GetAddress().String(),
				MaxGas:    2_000_000,
			},
			Manifest: genesisBridgeManifest{
				EvmOwnerOrProxyAdmin:              genesisBridgeTestHex(0xc1, 20),
				FinalitySource:                    "BRIDGE_ORIGIN_FINALITY_SOURCE_V1_FINALIZED_RPC",
				Relayers:                          []string{payer.GetAddress().String()},
				EvmMailboxCodeHash:                genesisBridgeTestHex(0xd1, 32),
				EvmWarpRouterCodeHash:             genesisBridgeTestHex(0xd2, 32),
				EvmISMCodeHash:                    genesisBridgeTestHex(0xd3, 32),
				EvmDeploymentTxHash:               genesisBridgeTestHex(0xd4, 32),
				EvmDeploymentBlockNumber:          7_000_000,
				EvmDeploymentBlockHash:            genesisBridgeTestHex(0xd5, 32),
				EvmIngressPauseController:         genesisBridgeTestHex(0xc2, 20),
				EvmIngressPauseControllerCodeHash: genesisBridgeTestHex(0xd6, 32),
			},
		},
	}
	return fixture
}

func (f *genesisBridgeFixture) mutateAppState(t *testing.T, mutate func(map[string]json.RawMessage)) {
	t.Helper()
	var document map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(f.genesis, &document))
	var appState map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(document["app_state"], &appState))
	mutate(appState)
	encoded, err := json.Marshal(appState)
	require.NoError(t, err)
	document["app_state"] = encoded
	f.genesis, err = json.Marshal(document)
	require.NoError(t, err)
}

// addValidator appends a staking validator for the extra signer's operator,
// so a test can drop that signer and leave a validator uncovered.
func (f *genesisBridgeFixture) addValidator(t *testing.T) {
	t.Helper()
	f.mutateAppState(t, func(appState map[string]json.RawMessage) {
		var staking map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(appState["staking"], &staking))
		var validators []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(staking["validators"], &validators))
		operator, err := sdk.AccAddressFromBech32(f.extraSigner.OperatorAddress)
		require.NoError(t, err)
		clone := make(map[string]json.RawMessage, len(validators[0]))
		for key, value := range validators[0] {
			clone[key] = value
		}
		clone["operator_address"], err = json.Marshal(sdk.ValAddress(operator).String())
		require.NoError(t, err)
		validators = append(validators, clone)
		staking["validators"], err = json.Marshal(validators)
		require.NoError(t, err)
		appState["staking"], err = json.Marshal(staking)
		require.NoError(t, err)
	})
}

func genesisBridgeTestSignerKey(index int) *dcrsecp256k1.PrivateKey {
	return dcrsecp256k1.PrivKeyFromBytes(bytes.Repeat([]byte{byte(0x30 + index)}, 32))
}

func genesisBridgeTestSigner(t *testing.T, chainID string, index int, operator string) genesisBridgeSigner {
	t.Helper()
	key := genesisBridgeTestSignerKey(index)
	address := shared.EVMAddressFromSecp256k1PublicKey(key.PubKey())
	return genesisBridgeSigner{
		OperatorAddress: operator,
		SignerAddress:   util.EncodeEthHex(address[:]),
		KeyVersion:      1,
		PopSignature:    genesisBridgeTestPoP(t, key, chainID, operator),
		StorageLocation: fmt.Sprintf("s3://trueopen-test-checkpoints/signer-%d", index),
	}
}

// genesisBridgeTestPoP signs the real PoP digest; dcrec emits V||R||S and the
// wire form is R||S||V.
func genesisBridgeTestPoP(t *testing.T, key *dcrsecp256k1.PrivateKey, chainID, operator string) string {
	t.Helper()
	address := shared.EVMAddressFromSecp256k1PublicKey(key.PubKey())
	digest, err := hubtypes.BridgeSignerPoPDigest(chainID, operator, address[:], 1)
	require.NoError(t, err)
	compact := dcrecdsa.SignCompact(key, digest[:], false)
	wire := append(append([]byte(nil), compact[1:]...), compact[0])
	return "0x" + hex.EncodeToString(wire)
}

func genesisBridgeTestHex(fill byte, width int) string {
	return "0x" + hex.EncodeToString(bytes.Repeat([]byte{fill}, width))
}
