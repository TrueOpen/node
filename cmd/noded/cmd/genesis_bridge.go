package cmd

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/spf13/cobra"

	"github.com/bcp-innovations/hyperlane-cosmos/util"
	ismtypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/01_interchain_security/types"
	pdtypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/02_post_dispatch/types"
	coretypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/types"
	warptypes "github.com/bcp-innovations/hyperlane-cosmos/x/warp/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

const genesisBridgeInputVersion = uint64(1)

// The router names are the literals the pinned upstream passes to
// util.NewRouter in x/core/keeper.NewKeeper. They are not exported, so they are
// written here and pinned by TestGenesisBridgeObjectIDsMatchUpstreamAllocation,
// which allocates the same objects through the real upstream keepers.
const (
	hyperlaneISMRouterName          = "router_ism"
	hyperlanePostDispatchRouterName = "router_post_dispatch"
	hyperlaneAppRouterName          = "router_app"
)

// genesisBridgeObjectIDs is the fixed allocation of the native Hyperlane
// objects the bridge Genesis creates. Every object is the first of its kind on
// an empty chain, so the IDs depend on nothing an operator chooses; that is
// what lets the EVM router be enrolled against the warp token ID before the
// TrueOpen Genesis is final.
type genesisBridgeObjectIDs struct {
	Mailbox        util.HexAddress
	ISM            util.HexAddress
	MerkleTreeHook util.HexAddress
	DefaultHook    util.HexAddress
	WarpToken      util.HexAddress
}

// Internal IDs are each router's sequence value at allocation time. The
// sequences written to Genesis are the next unused values, so a later
// governance-created object cannot collide with these.
const (
	genesisBridgeMailboxInternalID     = uint64(0)
	genesisBridgeISMInternalID         = uint64(0)
	genesisBridgeMerkleHookInternalID  = uint64(0)
	genesisBridgeDefaultHookInternalID = uint64(1)
	genesisBridgeWarpTokenInternalID   = uint64(0)

	genesisBridgeISMSequence          = uint64(1)
	genesisBridgePostDispatchSequence = uint64(2)
	genesisBridgeAppSequence          = uint64(1)
)

func hyperlaneRouterObjectID(routerName string, objectType uint8, internalID uint64) util.HexAddress {
	var name [20]byte
	copy(name[:], routerName)
	return util.GenerateHexAddress(name, uint32(objectType), internalID)
}

func newGenesisBridgeObjectIDs() genesisBridgeObjectIDs {
	return genesisBridgeObjectIDs{
		// CreateMailbox does not go through a router: it derives the ID from the
		// core module name and module id with the mailbox sequence.
		Mailbox:        hyperlaneRouterObjectID(coretypes.ModuleName, coretypes.ModuleId, genesisBridgeMailboxInternalID),
		ISM:            hyperlaneRouterObjectID(hyperlaneISMRouterName, ismtypes.INTERCHAIN_SECURITY_MODULE_TYPE_MESSAGE_ID_MULTISIG, genesisBridgeISMInternalID),
		MerkleTreeHook: hyperlaneRouterObjectID(hyperlanePostDispatchRouterName, pdtypes.POST_DISPATCH_HOOK_TYPE_MERKLE_TREE, genesisBridgeMerkleHookInternalID),
		DefaultHook:    hyperlaneRouterObjectID(hyperlanePostDispatchRouterName, pdtypes.POST_DISPATCH_HOOK_TYPE_UNUSED, genesisBridgeDefaultHookInternalID),
		WarpToken:      hyperlaneRouterObjectID(hyperlaneAppRouterName, uint8(warptypes.HYP_TOKEN_TYPE_SYNTHETIC), genesisBridgeWarpTokenInternalID),
	}
}

// genesisBridgeInput is the one operator-controlled document a bridge Genesis
// is built from. It holds only values the operators freeze; every identifier
// TrueOpen can derive (object IDs, route id, signer set hash, threshold,
// manifest hash) is computed, never accepted, so a typo cannot produce a
// self-consistent but wrong commitment.
type genesisBridgeInput struct {
	Version              uint64                  `json:"version"`
	HyperlaneLocalDomain uint32                  `json:"hyperlane_local_domain"`
	Origin               genesisBridgeOrigin     `json:"origin"`
	RemoteRouterGas      string                  `json:"remote_router_gas"`
	Limits               genesisBridgeLimits     `json:"limits"`
	Signers              []genesisBridgeSigner   `json:"signers"`
	Bootstrap            *genesisBridgeBootstrap `json:"bootstrap"`
	Manifest             genesisBridgeManifest   `json:"manifest"`
}

type genesisBridgeOrigin struct {
	EIP155ChainID     uint64 `json:"eip155_chain_id"`
	Domain            uint32 `json:"domain"`
	TokenAddress      string `json:"token_address"`
	WarpRouterAddress string `json:"warp_router_address"`
	MailboxAddress    string `json:"mailbox_address"`
	ISMAddress        string `json:"ism_address"`
	Decimals          uint32 `json:"decimals"`
}

type genesisBridgeLimits struct {
	InboundLimitPerEpoch  string `json:"inbound_limit_per_epoch"`
	OutboundLimitPerEpoch string `json:"outbound_limit_per_epoch"`
}

type genesisBridgeSigner struct {
	// OperatorAddress is the genesis validator's operator in account form
	// (trueopen1...), the same bytes as its trueopenvaloper1... address.
	OperatorAddress string `json:"operator_address"`
	SignerAddress   string `json:"bridge_signer_address"`
	KeyVersion      uint64 `json:"key_version"`
	PopSignature    string `json:"pop_signature"`
	StorageLocation string `json:"storage_location"`
}

type genesisBridgeBootstrap struct {
	MessageID string `json:"message_id"`
	Recipient string `json:"recipient"`
	Amount    string `json:"amount"`
	FeePayer  string `json:"fee_payer"`
	MaxGas    uint64 `json:"max_gas"`
}

// genesisBridgeManifest carries the deployment-manifest fields TrueOpen cannot
// derive. Route, local ISM, local owner, signer hashes and agents are filled in
// from the rest of the input.
type genesisBridgeManifest struct {
	EvmOwnerOrProxyAdmin              string   `json:"evm_owner_or_proxy_admin"`
	FinalitySource                    string   `json:"finality_source"`
	FinalityParameter                 uint64   `json:"finality_parameter"`
	Relayers                          []string `json:"relayers"`
	EvmMailboxCodeHash                string   `json:"evm_mailbox_code_hash"`
	EvmWarpRouterCodeHash             string   `json:"evm_warp_router_code_hash"`
	EvmISMCodeHash                    string   `json:"evm_ism_code_hash"`
	EvmDeploymentTxHash               string   `json:"evm_deployment_tx_hash"`
	EvmDeploymentBlockNumber          uint64   `json:"evm_deployment_block_number"`
	EvmDeploymentBlockHash            string   `json:"evm_deployment_block_hash"`
	EvmIngressPauseController         string   `json:"evm_ingress_pause_controller"`
	EvmIngressPauseControllerCodeHash string   `json:"evm_ingress_pause_controller_code_hash"`
}

// genesisBridgeReport is what the command prints. The EVM deployer and the
// manifest reviewer compare against it, so it uses the upstream 0x spellings.
type genesisBridgeReport struct {
	LocalMailboxID         string   `json:"local_mailbox_id"`
	LocalISMID             string   `json:"local_ism_id"`
	MerkleTreeHookID       string   `json:"merkle_tree_hook_id"`
	DefaultHookID          string   `json:"default_hook_id"`
	LocalWarpTokenID       string   `json:"local_warp_token_id"`
	ChainID                string   `json:"chain_id,omitempty"`
	HyperlaneLocalDomain   uint32   `json:"hyperlane_local_domain,omitempty"`
	BusinessDenom          string   `json:"business_denom,omitempty"`
	RemoteRouterContract   string   `json:"remote_router_receiver_contract,omitempty"`
	ISMValidators          []string `json:"ism_validators,omitempty"`
	Threshold              uint32   `json:"threshold,omitempty"`
	SignerCount            uint32   `json:"signer_count,omitempty"`
	USDCRouteID            string   `json:"usdc_route_id,omitempty"`
	SignerSetHash          string   `json:"signer_set_hash,omitempty"`
	DeploymentManifestHash string   `json:"deployment_manifest_hash,omitempty"`
}

func newGenesisBridgeIDReport(ids genesisBridgeObjectIDs) genesisBridgeReport {
	return genesisBridgeReport{
		LocalMailboxID:   ids.Mailbox.String(),
		LocalISMID:       ids.ISM.String(),
		MerkleTreeHookID: ids.MerkleTreeHook.String(),
		DefaultHookID:    ids.DefaultHook.String(),
		LocalWarpTokenID: ids.WarpToken.String(),
	}
}

func newApplyGenesisBridgeCmd() *cobra.Command {
	var printIDs, dryRun bool
	cmd := &cobra.Command{
		Use:   "apply-bridge [bridge-file]",
		Short: "Write the canonical USDC bridge (Hyperlane, warp and Hub state) into genesis",
		Long: `Build the native Hyperlane Mailbox, MessageId multisig ISM (threshold
ceil(2n/3) over the genesis validators' bridge signers), Merkle tree and
default hooks, the SYNTHETIC warp token with its single remote router, and the
Hub bridge rows from one bridge input file, and write them into
<home>/config/genesis.json.

The local object IDs do not depend on the input: --print-ids prints them
without reading any file, so the EVM router can be enrolled against the warp
token ID before the genesis is final. --dry-run runs every check and prints
the derived commitments without writing.`,
		Args: cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if printIDs {
				return writeGenesisBridgeReport(cmd.OutOrStdout(), newGenesisBridgeIDReport(newGenesisBridgeObjectIDs()))
			}
			if len(args) != 1 {
				return fmt.Errorf("a bridge input file is required unless --print-ids is set")
			}
			clientCtx := client.GetClientContextFromCmd(cmd)
			genesisPath := filepath.Join(clientCtx.HomeDir, "config", "genesis.json")
			var decodeTx sdk.TxDecoder
			if clientCtx.TxConfig != nil {
				decodeTx = clientCtx.TxConfig.TxJSONDecoder()
			}
			report, err := applyGenesisBridgeFile(clientCtx.Codec, decodeTx, genesisPath, args[0], dryRun)
			if err != nil {
				return err
			}
			return writeGenesisBridgeReport(cmd.OutOrStdout(), report)
		},
	}
	cmd.Flags().BoolVar(&printIDs, "print-ids", false, "print the fixed local Hyperlane object IDs and exit")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "validate the input against the genesis and print the result without writing")
	return cmd
}

func writeGenesisBridgeReport(out io.Writer, report genesisBridgeReport) error {
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(encoded))
	return err
}

func applyGenesisBridgeFile(cdc codec.Codec, decodeTx sdk.TxDecoder, genesisPath, inputPath string, dryRun bool) (genesisBridgeReport, error) {
	input, err := readGenesisBridgeInput(inputPath)
	if err != nil {
		return genesisBridgeReport{}, err
	}
	raw, err := os.ReadFile(genesisPath)
	if err != nil {
		return genesisBridgeReport{}, fmt.Errorf("read genesis %s: %w", genesisPath, err)
	}
	updated, report, err := applyGenesisBridge(cdc, decodeTx, raw, input)
	if err != nil {
		return genesisBridgeReport{}, err
	}
	if dryRun {
		return report, nil
	}
	info, err := os.Stat(genesisPath)
	if err != nil {
		return genesisBridgeReport{}, fmt.Errorf("stat genesis %s: %w", genesisPath, err)
	}
	if err := os.WriteFile(genesisPath, updated, info.Mode().Perm()); err != nil {
		return genesisBridgeReport{}, fmt.Errorf("write genesis %s: %w", genesisPath, err)
	}
	return report, nil
}

func readGenesisBridgeInput(path string) (genesisBridgeInput, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return genesisBridgeInput{}, fmt.Errorf("read bridge input %s: %w", path, err)
	}
	var input genesisBridgeInput
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return genesisBridgeInput{}, fmt.Errorf("decode bridge input %s: %w", path, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return genesisBridgeInput{}, fmt.Errorf("decode bridge input %s: trailing data", path)
	}
	if input.Version != genesisBridgeInputVersion {
		return genesisBridgeInput{}, fmt.Errorf("bridge input version must be %d", genesisBridgeInputVersion)
	}
	return input, nil
}

// genesisBridgeSignerRow is one validated signer row in both encodings the
// output needs: raw bytes for ordering and hashing, upstream text for the ISM.
type genesisBridgeSignerRow struct {
	state       hubtypes.ValidatorBridgeSignerState
	operatorRaw []byte
	storage     string
}

// applyGenesisBridge writes the three mutually-referencing bridge sections.
// It refuses rather than repairs: an existing Hyperlane object, an existing
// bridge, any business_denom balance or a signer/validator mismatch all mean
// the document is not the empty pre-bridge Genesis the fixed IDs assume.
func applyGenesisBridge(cdc codec.Codec, decodeTx sdk.TxDecoder, rawGenesis []byte, input genesisBridgeInput) ([]byte, genesisBridgeReport, error) {
	var document map[string]json.RawMessage
	if err := json.Unmarshal(rawGenesis, &document); err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("decode genesis document: %w", err)
	}
	var chainID string
	if err := json.Unmarshal(document["chain_id"], &chainID); err != nil || strings.TrimSpace(chainID) == "" {
		return nil, genesisBridgeReport{}, fmt.Errorf("genesis chain_id is required")
	}
	height, err := genesisSeedApplicationHeight(document)
	if err != nil {
		return nil, genesisBridgeReport{}, err
	}
	var appState map[string]json.RawMessage
	if err := json.Unmarshal(document["app_state"], &appState); err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("decode genesis app_state: %w", err)
	}

	var hub hubtypes.GenesisState
	if err := cdc.UnmarshalJSON(appState[hubtypes.ModuleName], &hub); err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("decode hub genesis: %w", err)
	}
	if hub.Bridge.SchemaVersion != 0 || len(hub.Bridge.Route.UsdcRouteId) != 0 || len(hub.ValidatorBridgeSigners) != 0 {
		return nil, genesisBridgeReport{}, fmt.Errorf("hub genesis already carries a bridge; start from a genesis without one")
	}
	businessDenom := hub.Params.Phase0.BusinessDenom
	if businessDenom == "" {
		return nil, genesisBridgeReport{}, fmt.Errorf("hub_params.phase0.business_denom is required")
	}
	var core coretypes.GenesisState
	if err := cdc.UnmarshalJSON(appState[coretypes.ModuleName], &core); err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("decode hyperlane genesis: %w", err)
	}
	if err := requireEmptyHyperlaneGenesis(&core); err != nil {
		return nil, genesisBridgeReport{}, err
	}
	var warp warptypes.GenesisState
	if err := cdc.UnmarshalJSON(appState[warptypes.ModuleName], &warp); err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("decode warp genesis: %w", err)
	}
	if len(warp.Tokens) != 0 || len(warp.RemoteRouters) != 0 {
		return nil, genesisBridgeReport{}, fmt.Errorf("warp genesis already has tokens or routers; the fixed object IDs assume an empty warp module")
	}
	var bank banktypes.GenesisState
	if err := cdc.UnmarshalJSON(appState[banktypes.ModuleName], &bank); err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("decode bank genesis: %w", err)
	}
	if err := requireZeroBusinessDenom(bank, businessDenom); err != nil {
		return nil, genesisBridgeReport{}, err
	}
	var auth authtypes.GenesisState
	if err := cdc.UnmarshalJSON(appState[authtypes.ModuleName], &auth); err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("decode auth genesis: %w", err)
	}
	validators, err := genesisValidatorOperators(cdc, decodeTx, appState)
	if err != nil {
		return nil, genesisBridgeReport{}, err
	}

	ids := newGenesisBridgeObjectIDs()
	govAddress := sdk.AccAddress(authtypes.NewModuleAddress(govtypes.ModuleName)).String()

	signers, err := validateGenesisBridgeSigners(chainID, height, input.Signers, validators)
	if err != nil {
		return nil, genesisBridgeReport{}, err
	}
	signerCount := uint32(len(signers))
	threshold, err := hubtypes.BridgeThresholdV1(signerCount)
	if err != nil {
		return nil, genesisBridgeReport{}, err
	}
	signerStates := make([]hubtypes.ValidatorBridgeSignerState, len(signers))
	for index, signer := range signers {
		signerStates[index] = signer.state
	}
	signerSetHash, err := hubtypes.BridgeSignerProjection(chainID, signerStates)
	if err != nil {
		return nil, genesisBridgeReport{}, err
	}

	route, err := genesisBridgeRoute(chainID, input, businessDenom, ids)
	if err != nil {
		return nil, genesisBridgeReport{}, err
	}
	evmISM, err := parseGenesisBridgeHex("origin.ism_address", input.Origin.ISMAddress, hubtypes.EVMAddressLen)
	if err != nil {
		return nil, genesisBridgeReport{}, err
	}
	limits, err := genesisBridgeLimitState(input.Limits, hub.Params.Bridge)
	if err != nil {
		return nil, genesisBridgeReport{}, err
	}
	bootstrap, err := genesisBridgeBootstrapState(input.Bootstrap, route.UsdcRouteId, limits, hub.Params.Bridge, auth)
	if err != nil {
		return nil, genesisBridgeReport{}, err
	}
	manifest, err := genesisBridgeDeploymentManifest(input, route, ids, govAddress, evmISM, signerSetHash[:], signers)
	if err != nil {
		return nil, genesisBridgeReport{}, err
	}
	manifestHash, err := hubtypes.BridgeDeploymentManifestHash(chainID, manifest)
	if err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("deployment manifest: %w", err)
	}

	hub.ValidatorBridgeSigners = signerStates
	hub.Bridge = hubtypes.BridgeGenesisV1{
		SchemaVersion:             1,
		Route:                     route,
		LocalIsmId:                ids.ISM.Bytes(),
		LocalSignerSetHash:        signerSetHash[:],
		ConfirmedEvmIsmAddress:    evmISM,
		ConfirmedEvmSignerSetHash: signerSetHash[:],
		Threshold:                 threshold,
		SignerCount:               signerCount,
		// A fresh Genesis opens the bridge: the spec admits PENDING only as an
		// exported mid-cutover state, never as a launch configuration.
		Lifecycle:              hubtypes.BridgeLifecycleV1_BRIDGE_LIFECYCLE_V1_ACTIVE,
		Frozen:                 false,
		DeploymentManifestHash: manifestHash[:],
		Limits:                 limits,
		Supply: hubtypes.BridgeSupplyGenesisV1{
			GenesisAllocated:       shared.NewAmount(0),
			CumulativeBridgeMinted: shared.NewAmount(0),
			CumulativeBridgeBurned: shared.NewAmount(0),
		},
		Bootstrap: bootstrap,
		Usages:    []hubtypes.BridgeEpochUsageGenesisV1{},
	}
	// The Hub import runs the same gate; running it here means a bad input
	// fails at generation time instead of at the first node's InitChain.
	if err := hubtypes.ValidateBridgeGenesis(chainID, hub.Bridge, hub.ValidatorBridgeSigners, hub.Params.Bridge); err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("bridge genesis: %w", err)
	}

	ismValidators := make([]string, len(signers))
	storageLocations := make([]ismtypes.GenesisValidatorStorageLocationWrapper, 0, len(signers))
	bySigner := append([]genesisBridgeSignerRow(nil), signers...)
	sort.Slice(bySigner, func(i, j int) bool {
		return bytes.Compare(bySigner[i].state.BridgeSignerAddressRaw20, bySigner[j].state.BridgeSignerAddressRaw20) < 0
	})
	for index, signer := range bySigner {
		// Upstream compares lowercased 0x text and requires the list sorted as
		// strings; lowercase hex of equal width sorts exactly like the raw bytes
		// the signer set hash orders by, so both views name the same sequence.
		ismValidators[index] = util.EncodeEthHex(signer.state.BridgeSignerAddressRaw20)
		storageLocations = append(storageLocations, ismtypes.GenesisValidatorStorageLocationWrapper{
			MailboxId:        ids.Mailbox.GetInternalId(),
			ValidatorAddress: ismValidators[index],
			Index:            0,
			StorageLocation:  signer.storage,
		})
	}
	ism := &ismtypes.MessageIdMultisigISM{Id: ids.ISM, Owner: govAddress, Validators: ismValidators, Threshold: threshold}
	if err := ism.Validate(); err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("local ISM: %w", err)
	}
	ismAny, err := codectypes.NewAnyWithValue(ism)
	if err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("pack local ISM: %w", err)
	}
	core.IsmGenesis.Isms = []*codectypes.Any{ismAny}
	// MsgAnnounceValidator is outside the public Msg closed set, so the first
	// round of checkpoint discovery has to come from Genesis.
	core.IsmGenesis.ValidatorStorageLocations = storageLocations
	core.PostDispatchGenesis.MerkleTreeHooks = []pdtypes.MerkleTreeHook{{
		Id: ids.MerkleTreeHook, MailboxId: ids.Mailbox, Owner: govAddress,
		Tree: pdtypes.ProtoFromTree(util.NewTree(util.ZeroHashes, 0)),
	}}
	// The default hook is a no-op: dispatch requires one, and an IGP would put
	// a second fee schedule on outbound transfers that the bridge protocol
	// does not define. The Merkle hook is the required hook so it cannot be
	// overridden per message, which is what keeps every dispatch in the tree
	// the bridge signers watch.
	core.PostDispatchGenesis.NoopHooks = []pdtypes.NoopHook{{Id: ids.DefaultHook, Owner: govAddress}}
	merkleHook, defaultHook := ids.MerkleTreeHook, ids.DefaultHook
	core.Mailboxes = []coretypes.Mailbox{{
		Id: ids.Mailbox, Owner: govAddress, DefaultIsm: ids.ISM,
		DefaultHook: &defaultHook, RequiredHook: &merkleHook,
		LocalDomain: input.HyperlaneLocalDomain,
	}}
	core.IsmSequence = genesisBridgeISMSequence
	core.PostDispatchSequence = genesisBridgePostDispatchSequence
	core.AppSequence = genesisBridgeAppSequence
	if err := core.Validate(); err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("hyperlane genesis: %w", err)
	}

	routerGas, ok := sdkmath.NewIntFromString(input.RemoteRouterGas)
	if !ok || !routerGas.IsPositive() {
		return nil, genesisBridgeReport{}, fmt.Errorf("remote_router_gas must be a positive integer")
	}
	receiverContract := evmRouterReceiverContract(route.OriginWarpRouterAddress)
	warp.Tokens = []warptypes.HypToken{{
		Id: ids.WarpToken, Owner: govAddress, TokenType: warptypes.HYP_TOKEN_TYPE_SYNTHETIC,
		OriginMailbox: ids.Mailbox, OriginDenom: businessDenom,
		CollateralBalance: sdkmath.ZeroInt(),
	}}
	warp.RemoteRouters = []warptypes.GenesisRemoteRouterWrapper{{
		TokenId: ids.WarpToken.GetInternalId(),
		RemoteRouter: warptypes.RemoteRouter{
			ReceiverDomain: route.OriginDomain, ReceiverContract: receiverContract, Gas: routerGas,
		},
	}}

	for name, message := range map[string]proto.Message{
		hubtypes.ModuleName: &hub, coretypes.ModuleName: &core, warptypes.ModuleName: &warp,
	} {
		encoded, err := cdc.MarshalJSON(message)
		if err != nil {
			return nil, genesisBridgeReport{}, fmt.Errorf("encode %s genesis: %w", name, err)
		}
		appState[name] = encoded
	}
	document["app_state"], err = json.Marshal(appState)
	if err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("encode genesis app_state: %w", err)
	}
	updated, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return nil, genesisBridgeReport{}, fmt.Errorf("encode genesis document: %w", err)
	}

	report := newGenesisBridgeIDReport(ids)
	report.ChainID = chainID
	report.HyperlaneLocalDomain = input.HyperlaneLocalDomain
	report.BusinessDenom = businessDenom
	report.RemoteRouterContract = receiverContract
	report.ISMValidators = ismValidators
	report.Threshold = threshold
	report.SignerCount = signerCount
	report.USDCRouteID = util.EncodeEthHex(route.UsdcRouteId)
	report.SignerSetHash = util.EncodeEthHex(signerSetHash[:])
	report.DeploymentManifestHash = util.EncodeEthHex(manifestHash[:])
	return append(updated, '\n'), report, nil
}

// evmRouterReceiverContract is the only ReceiverContract spelling both warp
// directions accept: outbound decodes it as a bytes32 recipient and inbound
// compares it, lowercased, to message.Sender.String(). The EVM router is
// therefore written left-padded to 32 bytes with the 0x prefix.
func evmRouterReceiverContract(router []byte) string {
	var padded util.HexAddress
	copy(padded[util.HEX_ADDRESS_LENGTH-len(router):], router)
	return padded.String()
}

func requireEmptyHyperlaneGenesis(core *coretypes.GenesisState) error {
	empty := len(core.Mailboxes) == 0 && len(core.Messages) == 0 &&
		core.IsmSequence == 0 && core.PostDispatchSequence == 0 && core.AppSequence == 0
	// An absent section is simply empty; upstream InitGenesis does need the
	// post_dispatch lists to be present, so they are created here.
	if core.IsmGenesis == nil {
		core.IsmGenesis = ismtypes.NewGenesisState()
	}
	if core.PostDispatchGenesis == nil {
		core.PostDispatchGenesis = pdtypes.NewGenesisState()
	}
	empty = empty && len(core.IsmGenesis.Isms) == 0 && len(core.IsmGenesis.ValidatorStorageLocations) == 0
	pd := core.PostDispatchGenesis
	empty = empty && len(pd.Igps) == 0 && len(pd.IgpGasConfigs) == 0 && len(pd.MerkleTreeHooks) == 0 && len(pd.NoopHooks) == 0
	if !empty {
		return fmt.Errorf("hyperlane genesis already has objects or non-zero sequences; the fixed object IDs assume an empty module")
	}
	return nil
}

// requireZeroBusinessDenom enforces the zero-supply launch: on a bridged
// network the only legal origin of business_denom is a bridge mint, and the
// supply identity is checked against genesis_allocated = 0.
func requireZeroBusinessDenom(bank banktypes.GenesisState, denom string) error {
	for _, balance := range bank.Balances {
		if amount := balance.Coins.AmountOf(denom); !amount.IsZero() {
			return fmt.Errorf("genesis balance of %s holds %s%s; a bridged genesis must hold zero %s", balance.Address, amount, denom, denom)
		}
	}
	if amount := bank.Supply.AmountOf(denom); !amount.IsZero() {
		return fmt.Errorf("genesis bank supply lists %s%s; a bridged genesis must hold zero %s", amount, denom, denom)
	}
	return nil
}

// genesisValidatorOperators collects every genesis validator as raw operator
// bytes, from staking state and from collected gentxs: a document produced by
// collect-gentxs carries its validators only in genutil until InitChain.
func genesisValidatorOperators(cdc codec.Codec, decodeTx sdk.TxDecoder, appState map[string]json.RawMessage) (map[string]struct{}, error) {
	operators := make(map[string]struct{})
	var staking stakingtypes.GenesisState
	if err := cdc.UnmarshalJSON(appState[stakingtypes.ModuleName], &staking); err != nil {
		return nil, fmt.Errorf("decode staking genesis: %w", err)
	}
	for _, validator := range staking.Validators {
		operator, err := sdk.ValAddressFromBech32(validator.OperatorAddress)
		if err != nil {
			return nil, fmt.Errorf("staking validator %q: %w", validator.OperatorAddress, err)
		}
		operators[string(operator)] = struct{}{}
	}
	if raw, ok := appState[genutiltypes.ModuleName]; ok && len(raw) != 0 {
		var genutil genutiltypes.GenesisState
		if err := cdc.UnmarshalJSON(raw, &genutil); err != nil {
			return nil, fmt.Errorf("decode genutil genesis: %w", err)
		}
		if len(genutil.GenTxs) != 0 && decodeTx == nil {
			return nil, fmt.Errorf("genesis carries gentxs but no transaction decoder is available")
		}
		for index, rawTx := range genutil.GenTxs {
			tx, err := decodeTx(rawTx)
			if err != nil {
				return nil, fmt.Errorf("decode gentx %d: %w", index, err)
			}
			for _, msg := range tx.GetMsgs() {
				create, ok := msg.(*stakingtypes.MsgCreateValidator)
				if !ok {
					continue
				}
				operator, err := sdk.ValAddressFromBech32(create.ValidatorAddress)
				if err != nil {
					return nil, fmt.Errorf("gentx %d validator %q: %w", index, create.ValidatorAddress, err)
				}
				operators[string(operator)] = struct{}{}
			}
		}
	}
	if len(operators) == 0 {
		return nil, fmt.Errorf("genesis has no validators; run collect-gentxs before apply-bridge")
	}
	return operators, nil
}

// validateGenesisBridgeSigners checks every row the spec requires of a
// Genesis signer, and returns them ascending by operator so the output does not
// depend on the order the operators happened to list them.
func validateGenesisBridgeSigners(chainID string, height uint64, input []genesisBridgeSigner, validators map[string]struct{}) ([]genesisBridgeSignerRow, error) {
	if err := hubtypes.RequireBridgeSignerCount(uint32(len(input))); err != nil {
		return nil, err
	}
	rows := make([]genesisBridgeSignerRow, 0, len(input))
	seenOperators := make(map[string]struct{}, len(input))
	seenSigners := make(map[string]struct{}, len(input))
	for index, signer := range input {
		field := fmt.Sprintf("signers[%d]", index)
		operator, err := requireCanonicalAccount(field+".operator_address", signer.OperatorAddress)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seenOperators[string(operator)]; duplicate {
			return nil, fmt.Errorf("%s: operator %s is listed twice", field, signer.OperatorAddress)
		}
		seenOperators[string(operator)] = struct{}{}
		if _, ok := validators[string(operator)]; !ok {
			return nil, fmt.Errorf("%s: operator %s is not a genesis validator", field, signer.OperatorAddress)
		}
		address, err := parseGenesisBridgeHex(field+".bridge_signer_address", signer.SignerAddress, hubtypes.EVMAddressLen)
		if err != nil {
			return nil, err
		}
		if _, duplicate := seenSigners[string(address)]; duplicate {
			return nil, fmt.Errorf("%s: bridge signer %s is listed twice", field, signer.SignerAddress)
		}
		seenSigners[string(address)] = struct{}{}
		// The minimum mechanical check of key separation: the bridge key must
		// not be the operator's own account key.
		if bytes.Equal(address, operator) {
			return nil, fmt.Errorf("%s: bridge signer address must differ from the operator address", field)
		}
		if signer.KeyVersion != 1 {
			return nil, fmt.Errorf("%s: a genesis bridge signer must have key_version 1", field)
		}
		pop, err := parseGenesisBridgeHex(field+".pop_signature", signer.PopSignature, hubtypes.BridgeSignerPoPSignatureLen)
		if err != nil {
			return nil, err
		}
		if err := hubtypes.VerifyBridgeSignerPoP(chainID, signer.OperatorAddress, address, pop, signer.KeyVersion); err != nil {
			return nil, fmt.Errorf("%s: %w (the PoP must be signed for chain-id %q)", field, err, chainID)
		}
		if strings.TrimSpace(signer.StorageLocation) == "" || strings.TrimSpace(signer.StorageLocation) != signer.StorageLocation {
			return nil, fmt.Errorf("%s: storage_location must be a non-empty URI without surrounding whitespace", field)
		}
		rows = append(rows, genesisBridgeSignerRow{
			state: hubtypes.ValidatorBridgeSignerState{
				OperatorAddress: signer.OperatorAddress, BridgeSignerAddressRaw20: address,
				KeyVersion: signer.KeyVersion, PopSignature: pop, RegisteredHeight: height,
			},
			operatorRaw: operator,
			storage:     signer.StorageLocation,
		})
	}
	// I-BRIDGE-1 needs the signer set to be exactly the ValidatorSet's: a
	// validator without a signer would be a voter the bridge cannot hear.
	if len(rows) != len(validators) {
		return nil, fmt.Errorf("genesis has %d validators but %d bridge signers; every genesis validator needs exactly one", len(validators), len(rows))
	}
	sort.Slice(rows, func(i, j int) bool { return bytes.Compare(rows[i].operatorRaw, rows[j].operatorRaw) < 0 })
	return rows, nil
}

func genesisBridgeRoute(chainID string, input genesisBridgeInput, businessDenom string, ids genesisBridgeObjectIDs) (hubtypes.BridgeRouteV1, error) {
	route := hubtypes.BridgeRouteV1{
		HyperlaneLocalDomain: input.HyperlaneLocalDomain,
		OriginDomain:         input.Origin.Domain,
		OriginDecimals:       input.Origin.Decimals,
		BusinessDenom:        businessDenom,
		LocalMailboxId:       ids.Mailbox.Bytes(),
		LocalWarpTokenId:     ids.WarpToken.Bytes(),
		LocalOriginDenom:     businessDenom,
	}
	var err error
	if route.OriginTokenAddress, err = parseGenesisBridgeHex("origin.token_address", input.Origin.TokenAddress, hubtypes.EVMAddressLen); err != nil {
		return route, err
	}
	if route.OriginWarpRouterAddress, err = parseGenesisBridgeHex("origin.warp_router_address", input.Origin.WarpRouterAddress, hubtypes.EVMAddressLen); err != nil {
		return route, err
	}
	if route.OriginMailboxAddress, err = parseGenesisBridgeHex("origin.mailbox_address", input.Origin.MailboxAddress, hubtypes.EVMAddressLen); err != nil {
		return route, err
	}
	routeID, err := hubtypes.USDCRouteID(chainID, route)
	if err != nil {
		return route, fmt.Errorf("bridge route: %w", err)
	}
	route.UsdcRouteId = routeID[:]
	return route, nil
}

// genesisBridgeLimitState requires the input limits to equal the registered
// initial limits. Both documents are operator-frozen; when they disagree there
// is no basis for choosing one, so the tool refuses.
func genesisBridgeLimitState(input genesisBridgeLimits, params hubtypes.BridgeParamsV1) (hubtypes.BridgeLimitGenesisV1, error) {
	inbound, err := shared.ParseAmount(shared.Amount{AtomicUnits: input.InboundLimitPerEpoch})
	if err != nil {
		return hubtypes.BridgeLimitGenesisV1{}, fmt.Errorf("limits.inbound_limit_per_epoch: %w", err)
	}
	outbound, err := shared.ParseAmount(shared.Amount{AtomicUnits: input.OutboundLimitPerEpoch})
	if err != nil {
		return hubtypes.BridgeLimitGenesisV1{}, fmt.Errorf("limits.outbound_limit_per_epoch: %w", err)
	}
	for _, check := range []struct {
		name  string
		value uint64
		param shared.Amount
	}{
		{"inbound_limit_per_epoch", inbound, params.InitialInboundLimitPerEpoch},
		{"outbound_limit_per_epoch", outbound, params.InitialOutboundLimitPerEpoch},
	} {
		registered, err := shared.ParseAmount(check.param)
		if err != nil {
			return hubtypes.BridgeLimitGenesisV1{}, fmt.Errorf("hub params bridge initial %s: %w", check.name, err)
		}
		if check.value != registered {
			return hubtypes.BridgeLimitGenesisV1{}, fmt.Errorf("limits.%s %d does not equal hub params bridge.initial_%s %d", check.name, check.value, check.name, registered)
		}
	}
	return hubtypes.BridgeLimitGenesisV1{
		BridgeLimitHardMax:    params.BridgeLimitHardMax,
		InboundLimitPerEpoch:  shared.NewAmount(inbound),
		OutboundLimitPerEpoch: shared.NewAmount(outbound),
		EffectiveEpoch:        0,
	}, nil
}

// genesisBridgeBootstrapState builds the ARMED binding. A zero-allocation
// Genesis must be ARMED: business_denom is the only fee denom, so with no
// bound first message nobody could ever pay to deliver one.
func genesisBridgeBootstrapState(input *genesisBridgeBootstrap, routeID []byte, limits hubtypes.BridgeLimitGenesisV1, params hubtypes.BridgeParamsV1, auth authtypes.GenesisState) (hubtypes.BridgeBootstrapGenesisV1, error) {
	var zero hubtypes.BridgeBootstrapGenesisV1
	if input == nil {
		return zero, fmt.Errorf("bootstrap is required: a zero-allocation genesis must arm the first inbound message (genesis_allocated = 0 requires ARMED)")
	}
	messageID, err := parseGenesisBridgeHex("bootstrap.message_id", input.MessageID, util.HEX_ADDRESS_LENGTH)
	if err != nil {
		return zero, err
	}
	if _, err := requireCanonicalAccount("bootstrap.recipient", input.Recipient); err != nil {
		return zero, err
	}
	feePayer, err := requireCanonicalAccount("bootstrap.fee_payer", input.FeePayer)
	if err != nil {
		return zero, err
	}
	// The exempt transaction still checks signature and sequence, which needs
	// an account to exist before the payer holds any funds.
	accounts, err := authtypes.UnpackAccounts(auth.Accounts)
	if err != nil {
		return zero, fmt.Errorf("unpack auth genesis accounts: %w", err)
	}
	found := false
	for _, account := range accounts {
		if bytes.Equal(account.GetAddress(), feePayer) {
			found = true
			break
		}
	}
	if !found {
		return zero, fmt.Errorf("bootstrap.fee_payer %s has no genesis auth account", input.FeePayer)
	}
	amount, err := shared.ParseAmount(shared.Amount{AtomicUnits: input.Amount})
	if err != nil {
		return zero, fmt.Errorf("bootstrap.amount: %w", err)
	}
	inbound, _ := shared.ParseAmount(limits.InboundLimitPerEpoch)
	if amount == 0 || amount > inbound {
		return zero, fmt.Errorf("bootstrap.amount %d must be positive and within the first epoch inbound limit %d", amount, inbound)
	}
	if input.MaxGas == 0 || input.MaxGas > params.BridgeBootstrapMaxGas {
		return zero, fmt.Errorf("bootstrap.max_gas %d must be positive and at most hub params bridge.bridge_bootstrap_max_gas %d", input.MaxGas, params.BridgeBootstrapMaxGas)
	}
	bootstrapAmount := shared.NewAmount(amount)
	return hubtypes.BridgeBootstrapGenesisV1{
		Mode:       hubtypes.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_ARMED,
		XMessageId: &hubtypes.BridgeBootstrapGenesisV1_MessageId{MessageId: messageID},
		XRouteId:   &hubtypes.BridgeBootstrapGenesisV1_RouteId{RouteId: append([]byte(nil), routeID...)},
		XRecipient: &hubtypes.BridgeBootstrapGenesisV1_Recipient{Recipient: input.Recipient},
		Amount:     &bootstrapAmount,
		XFeePayer:  &hubtypes.BridgeBootstrapGenesisV1_FeePayer{FeePayer: input.FeePayer},
		XMaxGas:    &hubtypes.BridgeBootstrapGenesisV1_MaxGas{MaxGas: input.MaxGas},
	}, nil
}

func genesisBridgeDeploymentManifest(
	input genesisBridgeInput,
	route hubtypes.BridgeRouteV1,
	ids genesisBridgeObjectIDs,
	govAddress string,
	evmISM, signerSetHash []byte,
	signers []genesisBridgeSignerRow,
) (hubtypes.BridgeDeploymentManifestV1, error) {
	in := input.Manifest
	manifest := hubtypes.BridgeDeploymentManifestV1{
		SchemaVersion:            1,
		Route:                    route,
		OriginEip155ChainId:      input.Origin.EIP155ChainID,
		HyperlaneSourceRelease:   hubtypes.HyperlaneSourceReleaseV1,
		NodeCosmosSdkRelease:     hubtypes.NodeCosmosSDKReleaseV1,
		LocalIsmId:               ids.ISM.Bytes(),
		EvmIsmAddress:            evmISM,
		LocalOwner:               govAddress,
		FinalityParameter:        in.FinalityParameter,
		LocalSignerSetHash:       signerSetHash,
		EvmSignerSetHash:         signerSetHash,
		EvmDeploymentBlockNumber: in.EvmDeploymentBlockNumber,
	}
	source, ok := hubtypes.BridgeOriginFinalitySourceV1_value[in.FinalitySource]
	if !ok {
		return manifest, fmt.Errorf("manifest.finality_source %q is not a BridgeOriginFinalitySourceV1 name", in.FinalitySource)
	}
	manifest.FinalitySource = hubtypes.BridgeOriginFinalitySourceV1(source)
	var err error
	for _, field := range []struct {
		name   string
		value  string
		width  int
		target *[]byte
	}{
		{"manifest.evm_owner_or_proxy_admin", in.EvmOwnerOrProxyAdmin, hubtypes.EVMAddressLen, &manifest.EvmOwnerOrProxyAdmin},
		{"manifest.evm_mailbox_code_hash", in.EvmMailboxCodeHash, 32, &manifest.EvmMailboxCodeHash},
		{"manifest.evm_warp_router_code_hash", in.EvmWarpRouterCodeHash, 32, &manifest.EvmWarpRouterCodeHash},
		{"manifest.evm_ism_code_hash", in.EvmISMCodeHash, 32, &manifest.EvmIsmCodeHash},
		{"manifest.evm_deployment_tx_hash", in.EvmDeploymentTxHash, 32, &manifest.EvmDeploymentTxHash},
		{"manifest.evm_deployment_block_hash", in.EvmDeploymentBlockHash, 32, &manifest.EvmDeploymentBlockHash},
		{"manifest.evm_ingress_pause_controller", in.EvmIngressPauseController, hubtypes.EVMAddressLen, &manifest.EvmIngressPauseController},
		{"manifest.evm_ingress_pause_controller_code_hash", in.EvmIngressPauseControllerCodeHash, 32, &manifest.EvmIngressPauseControllerCodeHash},
	} {
		if *field.target, err = parseGenesisBridgeHex(field.name, field.value, field.width); err != nil {
			return manifest, err
		}
	}
	// signers already ascend by operator bytes, which is the agent order the
	// manifest hash requires.
	for _, signer := range signers {
		manifest.Agents = append(manifest.Agents, hubtypes.BridgeAgentDeploymentV1{
			OperatorAddress:          signer.state.OperatorAddress,
			BridgeSignerAddressRaw20: signer.state.BridgeSignerAddressRaw20,
			StorageLocation:          signer.storage,
		})
	}
	type relayer struct {
		raw     []byte
		address string
	}
	relayers := make([]relayer, 0, len(in.Relayers))
	seen := make(map[string]struct{}, len(in.Relayers))
	for index, address := range in.Relayers {
		raw, err := requireCanonicalAccount(fmt.Sprintf("manifest.relayers[%d]", index), address)
		if err != nil {
			return manifest, err
		}
		if _, duplicate := seen[string(raw)]; duplicate {
			return manifest, fmt.Errorf("manifest.relayers[%d] %s is listed twice", index, address)
		}
		seen[string(raw)] = struct{}{}
		relayers = append(relayers, relayer{raw: raw, address: address})
	}
	sort.Slice(relayers, func(i, j int) bool { return bytes.Compare(relayers[i].raw, relayers[j].raw) < 0 })
	for _, item := range relayers {
		manifest.Relayers = append(manifest.Relayers, item.address)
	}
	return manifest, nil
}

// requireCanonicalAccount accepts only the canonical bech32 account spelling.
// The bridge commitments hash raw bytes, so a second spelling would hash the
// same while reading differently in review.
func requireCanonicalAccount(field, value string) ([]byte, error) {
	address, err := sdk.AccAddressFromBech32(value)
	if err != nil {
		return nil, fmt.Errorf("%s must be a bech32 account address: %w", field, err)
	}
	if address.String() != value {
		return nil, fmt.Errorf("%s must be the canonical bech32 spelling %s", field, address.String())
	}
	return address, nil
}

// parseGenesisBridgeHex reads one 0x-prefixed fixed-width value. All-zero is
// refused: in every field here it would mean "not filled in", never a real
// address or hash.
func parseGenesisBridgeHex(field, value string, width int) ([]byte, error) {
	if !strings.HasPrefix(value, "0x") {
		return nil, fmt.Errorf("%s must be 0x-prefixed hex", field)
	}
	decoded, err := hex.DecodeString(value[2:])
	if err != nil || len(decoded) != width {
		return nil, fmt.Errorf("%s must be exactly %d bytes of hex", field, width)
	}
	if bytes.Equal(decoded, make([]byte, width)) {
		return nil, fmt.Errorf("%s must be non-zero", field)
	}
	return decoded, nil
}
