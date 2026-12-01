package cmd

// End-to-end bridge transfers on a chain booted from an apply-bridge Genesis.
//
// No EVM is involved: the test plays the origin chain and the signer agents.
// The local MessageId multisig ISM only checks that a threshold of the
// registered bridge signers signed the checkpoint digest of
// (origin domain, origin Merkle hook, root, index, message id), so a message
// built here and signed with the test signer keys is exactly what a relayer
// would carry from Sepolia. Every transaction is DIRECT-signed with an
// eth_secp256k1 key the way noded's own keyring signs, simulated, then
// delivered through FinalizeBlock, so the ante chain, the decorated warp
// boundary, the ledger guard and the bootstrap exemption all run for real.

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"testing"

	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/bcp-innovations/hyperlane-cosmos/util"
	ismtypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/01_interchain_security/types"
	coretypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/types"
	warptypes "github.com/bcp-innovations/hyperlane-cosmos/x/warp/types"

	hubkeeper "github.com/TrueOpen/node/x/hub/keeper"
	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

// bridgeE2EOriginMerkleHook stands in for the Sepolia MerkleTreeHook. The
// MessageId ISM binds it into the signed digest but does not compare it with
// any local configuration.
var bridgeE2EOriginMerkleHook = bytes.Repeat([]byte{0xe1}, 32)

type bridgeE2E struct {
	t       *testing.T
	fixture *genesisBridgeFixture
	height  int64
	payer   sdk.AccAddress
	ids     genesisBridgeObjectIDs
}

// inboundMessage builds the Hyperlane message the origin Warp router would
// dispatch: sender is the router left-padded to bytes32, recipient is the
// local warp token, and the body is the 64-byte Warp payload.
func (e *bridgeE2E) inboundMessage(nonce uint32, recipient sdk.AccAddress, amount int64) util.HyperlaneMessage {
	router, err := util.DecodeEthHex(e.fixture.input.Origin.WarpRouterAddress)
	require.NoError(e.t, err)
	var sender util.HexAddress
	copy(sender[12:], router)
	padded := make([]byte, 32)
	copy(padded[12:], recipient)
	payload, err := warptypes.NewWarpPayload(padded, *big.NewInt(amount))
	require.NoError(e.t, err)
	return util.HyperlaneMessage{
		Version: coretypes.MESSAGE_VERSION, Nonce: nonce,
		Origin: e.fixture.input.Origin.Domain, Sender: sender,
		Destination: e.fixture.input.HyperlaneLocalDomain, Recipient: e.ids.WarpToken,
		Body: payload.Bytes(),
	}
}

// checkpointMetadata is what a relayer assembles from the signer agents:
// origin Merkle hook, root, index and threshold signatures in ISM order.
// Signatures are Ethereum-style r||s||v with v in {27, 28}, which is what the
// upstream recovery expects.
func (e *bridgeE2E) checkpointMetadata(message util.HyperlaneMessage, signerIndexes ...int) []byte {
	var metadata ismtypes.MessageIdMultisigMetadata
	copy(metadata.MerkleTreeHook[:], bridgeE2EOriginMerkleHook)
	copy(metadata.MerkleRoot[:], bytes.Repeat([]byte{0xe2}, 32))
	metadata.MerkleIndex = message.Nonce
	digest := metadata.Digest(&message)

	raw := append(append([]byte(nil), metadata.MerkleTreeHook[:]...), metadata.MerkleRoot[:]...)
	raw = append(raw, byte(metadata.MerkleIndex>>24), byte(metadata.MerkleIndex>>16), byte(metadata.MerkleIndex>>8), byte(metadata.MerkleIndex))
	for _, index := range signerIndexes {
		key, err := ethcrypto.ToECDSA(genesisBridgeTestSignerKey(index).Serialize())
		require.NoError(e.t, err)
		signature, err := ethcrypto.Sign(digest[:], key)
		require.NoError(e.t, err)
		signature[64] += 27
		raw = append(raw, signature...)
	}
	return raw
}

// signersInISMOrder returns the test signer indexes sorted the way the ISM
// stores their addresses, which is the order the multisig check walks.
func (e *bridgeE2E) signersInISMOrder() []int {
	order := []int{0, 1, 2, 3}
	address := func(index int) []byte {
		key, err := ethcrypto.ToECDSA(genesisBridgeTestSignerKey(index).Serialize())
		require.NoError(e.t, err)
		return ethcrypto.PubkeyToAddress(key.PublicKey).Bytes()
	}
	for i := range order {
		for j := i + 1; j < len(order); j++ {
			if bytes.Compare(address(order[j]), address(order[i])) < 0 {
				order[i], order[j] = order[j], order[i]
			}
		}
	}
	return order
}

func (e *bridgeE2E) processMsg(message util.HyperlaneMessage, metadata []byte) *coretypes.MsgProcessMessage {
	return &coretypes.MsgProcessMessage{
		MailboxId: e.ids.Mailbox, Relayer: e.payer.String(),
		Metadata: hex.EncodeToString(metadata), Message: hex.EncodeToString(message.Bytes()),
	}
}

// signTx builds a DIRECT transaction the way noded's keyring does for an
// eth_secp256k1 key: keccak256 of the SignDoc, 64-byte low-S signature.
func (e *bridgeE2E) signTx(key *ethsecp256k1.PrivKey, fee sdk.Coins, gas uint64, msgs ...sdk.Msg) []byte {
	app := e.fixture.app
	ctx := app.NewContextLegacy(true, cmtproto.Header{ChainID: genesisBridgeTestChainID, Height: e.height})
	address := sdk.AccAddress(key.PubKey().Address())
	account := app.AuthKeeper.GetAccount(ctx, address)
	require.NotNil(e.t, account)

	builder := app.TxConfig().NewTxBuilder()
	require.NoError(e.t, builder.SetMsgs(msgs...))
	builder.SetFeeAmount(fee)
	builder.SetGasLimit(gas)
	signature := signing.SignatureV2{
		PubKey:   key.PubKey(),
		Data:     &signing.SingleSignatureData{SignMode: signing.SignMode_SIGN_MODE_DIRECT},
		Sequence: account.GetSequence(),
	}
	require.NoError(e.t, builder.SetSignatures(signature))
	signBytes, err := authsigning.GetSignBytesAdapter(ctx, app.TxConfig().SignModeHandler(), signing.SignMode_SIGN_MODE_DIRECT,
		authsigning.SignerData{
			Address: address.String(), ChainID: genesisBridgeTestChainID,
			AccountNumber: account.GetAccountNumber(), Sequence: account.GetSequence(), PubKey: key.PubKey(),
		}, builder.GetTx())
	require.NoError(e.t, err)
	raw, err := key.Sign(signBytes)
	require.NoError(e.t, err)
	signature.Data.(*signing.SingleSignatureData).Signature = raw[:64]
	require.NoError(e.t, builder.SetSignatures(signature))
	encoded, err := app.TxConfig().TxEncoder()(builder.GetTx())
	require.NoError(e.t, err)
	return encoded
}

// deliver runs one block holding tx and returns its result. The simulated gas
// is returned alongside so callers can compare it with what delivery used.
func (e *bridgeE2E) deliver(tx []byte) (*abci.ExecTxResult, uint64) {
	simulated, _, simErr := e.fixture.app.Simulate(tx)
	var simGas uint64
	if simErr == nil {
		simGas = simulated.GasUsed
	}
	e.height++
	response, err := e.fixture.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: e.height, Txs: [][]byte{tx},
		Hash:               bytes.Repeat([]byte{byte(e.height)}, 32),
		NextValidatorsHash: e.fixture.validators.Hash(),
	})
	require.NoError(e.t, err)
	_, err = e.fixture.app.Commit()
	require.NoError(e.t, err)
	require.Len(e.t, response.TxResults, 1)
	return response.TxResults[0], simGas
}

func (e *bridgeE2E) ctx() sdk.Context {
	return e.fixture.app.NewContextLegacy(true, cmtproto.Header{ChainID: genesisBridgeTestChainID, Height: e.height})
}

func (e *bridgeE2E) status() hubtypes.BridgeStatusViewV1 {
	response, err := hubkeeper.NewQueryServerImpl(e.fixture.app.HubKeeper).BridgeStatus(e.ctx(), &hubtypes.QueryBridgeStatusRequest{})
	require.NoError(e.t, err)
	return response.Status
}

func (e *bridgeE2E) balance(address sdk.AccAddress) int64 {
	return e.fixture.app.BankKeeper.GetBalance(e.ctx(), address, "uusdc").Amount.Int64()
}

func requireTxOK(t *testing.T, result *abci.ExecTxResult) {
	t.Helper()
	require.Zero(t, result.Code, "code %d codespace %s: %s", result.Code, result.Codespace, result.Log)
}

func requireGasEstimate(t *testing.T, name string, simulated uint64, result *abci.ExecTxResult) {
	t.Helper()
	require.NotZero(t, simulated, "%s: simulation failed", name)
	t.Logf("%s gas: simulated %d, delivered %d", name, simulated, result.GasUsed)
	require.InDelta(t, float64(result.GasUsed), float64(simulated), float64(result.GasUsed)*0.05,
		"%s: simulated gas must estimate delivered gas", name)
}

func TestBridgeEndToEndBootstrapInboundAndOutbound(t *testing.T) {
	fixture := newGenesisBridgeFixture(t, genesisBridgeTestChainID)
	e := &bridgeE2E{
		t: t, fixture: fixture, ids: newGenesisBridgeObjectIDs(),
		payer: sdk.AccAddress(fixture.payerKey.PubKey().Address()),
	}
	order := e.signersInISMOrder()
	threshold := order[:3]

	// 1. The first inbound exists on the origin chain before TrueOpen Genesis;
	// Genesis binds its id so it may be delivered with a zero fee.
	const bootstrapAmount = 25_000_000
	first := e.inboundMessage(0, e.payer, bootstrapAmount)
	firstID := first.Id()
	fixture.input.Bootstrap.MessageID = util.EncodeEthHex(firstID.Bytes())
	fixture.input.Bootstrap.Amount = "25000000"

	updated, _, err := applyGenesisBridge(fixture.app.AppCodec(), fixture.app.TxConfig().TxJSONDecoder(), fixture.genesis, fixture.input)
	require.NoError(t, err)
	var document struct {
		AppState json.RawMessage `json:"app_state"`
	}
	require.NoError(t, json.Unmarshal(updated, &document))
	_, err = fixture.app.InitChain(&abci.RequestInitChain{
		ChainId: genesisBridgeTestChainID, ConsensusParams: simtestutil.DefaultConsensusParams, AppStateBytes: document.AppState,
	})
	require.NoError(t, err)
	e.deliver(nil)
	require.Zero(t, e.balance(e.payer), "a bridged network starts with no uusdc")

	// 2. Too few signatures: the ISM refuses and nothing is minted or consumed.
	short := e.signTx(fixture.payerKey, sdk.NewCoins(), fixture.input.Bootstrap.MaxGas,
		e.processMsg(first, e.checkpointMetadata(first, threshold[:2]...)))
	result, _ := e.deliver(short)
	require.NotZero(t, result.Code, "two of four signatures must not verify")
	require.Equal(t, hubtypes.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_ARMED, e.status().BootstrapMode)
	require.Zero(t, e.balance(e.payer))

	// 3. The bound first message, zero fee, threshold signatures.
	bootstrap := e.signTx(fixture.payerKey, sdk.NewCoins(), fixture.input.Bootstrap.MaxGas,
		e.processMsg(first, e.checkpointMetadata(first, threshold...)))
	result, simGas := e.deliver(bootstrap)
	requireTxOK(t, result)
	requireGasEstimate(t, "bootstrap inbound", simGas, result)
	require.Equal(t, int64(bootstrapAmount), e.balance(e.payer))
	status := e.status()
	require.Equal(t, hubtypes.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_CONSUMED, status.BootstrapMode)
	require.Equal(t, "25000000", status.CumulativeBridgeMinted.AtomicUnits)

	// 4. Re-delivering the same message moves nothing: upstream records it as
	// delivered, and the exemption is spent.
	replay := e.signTx(fixture.payerKey, sdk.NewCoins(), fixture.input.Bootstrap.MaxGas,
		e.processMsg(first, e.checkpointMetadata(first, threshold...)))
	result, _ = e.deliver(replay)
	require.NotZero(t, result.Code, "a delivered message must not be processed twice")
	require.Equal(t, int64(bootstrapAmount), e.balance(e.payer))

	// 5. An ordinary inbound pays the ordinary fee in uusdc.
	const fee = 200_000
	second := e.inboundMessage(1, e.payer, 10_000_000)
	inbound := e.signTx(fixture.payerKey, sdk.NewCoins(sdk.NewInt64Coin("uusdc", fee)), 1_000_000,
		e.processMsg(second, e.checkpointMetadata(second, threshold...)))
	result, simGas = e.deliver(inbound)
	requireTxOK(t, result)
	requireGasEstimate(t, "inbound", simGas, result)
	require.Equal(t, int64(bootstrapAmount+10_000_000-fee), e.balance(e.payer))

	// 6. Outbound: the event, the response and the upstream Mailbox all carry
	// the same message id.
	evmRecipient := bytes.Repeat([]byte{0x5e}, 20)
	var recipient util.HexAddress
	copy(recipient[12:], evmRecipient)
	transfer := &warptypes.MsgRemoteTransfer{
		Sender: e.payer.String(), TokenId: e.ids.WarpToken,
		DestinationDomain: fixture.input.Origin.Domain, Recipient: recipient,
		Amount: sdkmath.NewInt(4_000_000), GasLimit: sdkmath.ZeroInt(),
		MaxFee: sdk.NewCoin("uusdc", sdkmath.ZeroInt()),
	}
	supplyBefore := fixture.app.BankKeeper.GetSupply(e.ctx(), "uusdc").Amount.Int64()
	outbound := e.signTx(fixture.payerKey, sdk.NewCoins(sdk.NewInt64Coin("uusdc", fee)), 1_000_000, transfer)
	result, simGas = e.deliver(outbound)
	requireTxOK(t, result)
	requireGasEstimate(t, "outbound", simGas, result)

	var txData sdk.TxMsgData
	require.NoError(t, fixture.app.AppCodec().Unmarshal(result.Data, &txData))
	require.Len(t, txData.MsgResponses, 1)
	var response warptypes.MsgRemoteTransferResponse
	require.NoError(t, unpackMsgResponse(txData.MsgResponses[0], &response))

	var dispatched *hubtypes.EventBridgeOutboundDispatched
	var upstream *coretypes.EventDispatch
	for _, event := range result.Events {
		switch event.Type {
		case "hub.v1.EventBridgeOutboundDispatched", "hyperlane.core.v1.EventDispatch":
		default:
			continue
		}
		parsed, err := sdk.ParseTypedEvent(event)
		require.NoError(t, err)
		switch typed := parsed.(type) {
		case *hubtypes.EventBridgeOutboundDispatched:
			dispatched = typed
		case *coretypes.EventDispatch:
			upstream = typed
		}
	}
	require.NotNil(t, dispatched, "outbound emitted no hub event")
	require.NotNil(t, upstream, "outbound emitted no upstream dispatch")
	require.Equal(t, response.MessageId.Bytes(), dispatched.MessageId)
	require.Equal(t, recipient.Bytes(), dispatched.DestinationRecipient)
	// The id the Mailbox actually dispatched, recomputed from its own bytes.
	rawDispatched, err := util.DecodeEthHex(upstream.Message)
	require.NoError(t, err)
	dispatchedMessage, err := util.ParseHyperlaneMessage(rawDispatched)
	require.NoError(t, err)
	dispatchedID := dispatchedMessage.Id()
	require.Equal(t, dispatchedID.Bytes(), dispatched.MessageId)
	require.Equal(t, fixture.input.Origin.Domain, dispatchedMessage.Destination)
	require.Equal(t, supplyBefore-4_000_000, fixture.app.BankKeeper.GetSupply(e.ctx(), "uusdc").Amount.Int64())
	require.Equal(t, "4000000", e.status().CumulativeBridgeBurned.AtomicUnits)

	// 7. An outbound to a bytes32 that is not a padded EVM address is refused
	// before anything burns.
	transfer.Recipient[0] = 1
	bad := e.signTx(fixture.payerKey, sdk.NewCoins(sdk.NewInt64Coin("uusdc", fee)), 1_000_000, transfer)
	balanceBefore := e.balance(e.payer)
	result, _ = e.deliver(bad)
	require.NotZero(t, result.Code)
	require.Contains(t, result.Log, "remote transfer recipient")
	require.Equal(t, "4000000", e.status().CumulativeBridgeBurned.AtomicUnits)
	require.LessOrEqual(t, balanceBefore-e.balance(e.payer), int64(fee), "only the fee may be charged")
}

func unpackMsgResponse(any *codectypes.Any, target interface{ Unmarshal([]byte) error }) error {
	return target.Unmarshal(any.Value)
}
