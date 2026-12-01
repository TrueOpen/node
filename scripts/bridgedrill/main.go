// Command bridgedrill stands in for the EVM side and the bridge signer agents
// on a local bridge network, so the bridge can be exercised end to end before
// any EVM contract or Hyperlane agent is deployed.
//
//   - `pop` signs a bridge signer's proof of possession for apply-bridge.
//     Validators have no other tool that produces it.
//   - `inbound` builds the Hyperlane message the origin Warp router would
//     dispatch and the MessageId multisig metadata a relayer would assemble
//     from the signer agents' checkpoints, ready for
//     `noded tx hyperlane mailbox process`.
//
// The local MessageId ISM checks only threshold signatures over the
// checkpoint digest of (origin domain, origin Merkle hook, root, index,
// message id), so a message signed here with the registered signer keys is
// indistinguishable from one relayed from Sepolia. Both commands build their
// output with the production helpers and verify it before printing, so they
// cannot emit something the chain would reject for a reason of their own.
//
// It is a TEST/OPS tool: keys are passed and printed in the clear. Never use a
// key handled by this tool on a real network.
//
// Usage:
//
//	go run ./scripts/bridgedrill pop --chain-id trueopen-bridge-local-1 --operator trueopen1... --key <64 hex>
//	go run ./scripts/bridgedrill inbound --keys <hex>,<hex>,<hex> --origin-domain 11155111 \
//	    --origin-router 0x<20 bytes> --local-domain 4242 --warp-token 0x<32 bytes> \
//	    --recipient trueopen1... --amount 25000000 --nonce 0
package main

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"
	"sort"
	"strings"

	sdk "github.com/cosmos/cosmos-sdk/types"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"

	"github.com/bcp-innovations/hyperlane-cosmos/util"
	ismtypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/01_interchain_security/types"
	coretypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/types"
	warptypes "github.com/bcp-innovations/hyperlane-cosmos/x/warp/types"

	_ "github.com/TrueOpen/node/app" // seals the trueopen bech32 prefixes
	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: bridgedrill pop|inbound [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "pop":
		err = runPoP(os.Args[2:])
	case "inbound":
		err = runInbound(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q: want pop or inbound", os.Args[1])
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func parseKey(value string) (*ecdsa.PrivateKey, error) {
	return ethcrypto.HexToECDSA(strings.TrimPrefix(strings.TrimSpace(value), "0x"))
}

func printJSON(value any) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

// runPoP prints one apply-bridge signer row. The PoP digest binds the genesis
// chain-id, so a row signed for another chain fails at apply-bridge.
func runPoP(args []string) error {
	flags := flag.NewFlagSet("pop", flag.ExitOnError)
	chainID := flags.String("chain-id", "", "genesis chain-id the PoP binds (required)")
	operator := flags.String("operator", "", "validator operator in account form, trueopen1... (required)")
	keyHex := flags.String("key", "", "bridge signer private key, 64 hex (required)")
	storage := flags.String("storage-location", "", "checkpoint storage URI for this signer")
	_ = flags.Parse(args)
	if *chainID == "" || *operator == "" || *keyHex == "" {
		flags.Usage()
		return fmt.Errorf("--chain-id, --operator and --key are required")
	}
	key, err := parseKey(*keyHex)
	if err != nil {
		return fmt.Errorf("--key: %w", err)
	}
	address := ethcrypto.PubkeyToAddress(key.PublicKey).Bytes()
	digest, err := hubtypes.BridgeSignerPoPDigest(*chainID, *operator, address, 1)
	if err != nil {
		return err
	}
	signature, err := ethcrypto.Sign(digest[:], key)
	if err != nil {
		return err
	}
	// The PoP wire form is R||S||V with Ethereum's V in {27, 28}.
	signature[64] += 27
	if err := hubtypes.VerifyBridgeSignerPoP(*chainID, *operator, address, signature, 1); err != nil {
		return fmt.Errorf("self-check: %w", err)
	}
	return printJSON(map[string]any{
		"operator_address":      *operator,
		"bridge_signer_address": util.EncodeEthHex(address),
		"key_version":           1,
		"pop_signature":         util.EncodeEthHex(signature),
		"storage_location":      *storage,
	})
}

// runInbound prints the message and metadata hex for one inbound transfer.
// The signer keys may be given in any order: they are sorted into the
// ascending address order the ISM stores, which is the order its multisig
// check walks.
func runInbound(args []string) error {
	flags := flag.NewFlagSet("inbound", flag.ExitOnError)
	keysFlag := flags.String("keys", "", "comma-separated bridge signer private keys, at least the threshold (required)")
	originDomain := flags.Uint("origin-domain", 0, "origin Hyperlane domain (required)")
	originRouter := flags.String("origin-router", "", "origin Warp router, 0x 20 bytes (required)")
	merkleHook := flags.String("origin-merkle-hook", "0x"+strings.Repeat("e1", 32), "origin MerkleTreeHook, 0x 32 bytes")
	localDomain := flags.Uint("local-domain", 0, "TrueOpen Hyperlane domain (required)")
	warpToken := flags.String("warp-token", "", "local warp token id, 0x 32 bytes (required)")
	recipient := flags.String("recipient", "", "TrueOpen recipient, trueopen1... (required)")
	amount := flags.Uint64("amount", 0, "amount in atomic units (required)")
	nonce := flags.Uint("nonce", 0, "origin Mailbox nonce; also the checkpoint index")
	_ = flags.Parse(args)
	if *keysFlag == "" || *originDomain == 0 || *originRouter == "" || *localDomain == 0 ||
		*warpToken == "" || *recipient == "" || *amount == 0 {
		flags.Usage()
		return fmt.Errorf("missing required flags")
	}

	router, err := util.DecodeEthHex(*originRouter)
	if err != nil || len(router) != 20 {
		return fmt.Errorf("--origin-router must be 0x and 20 bytes")
	}
	token, err := util.DecodeHexAddress(*warpToken)
	if err != nil {
		return fmt.Errorf("--warp-token: %w", err)
	}
	hook, err := util.DecodeHexAddress(*merkleHook)
	if err != nil {
		return fmt.Errorf("--origin-merkle-hook: %w", err)
	}
	account, err := sdk.AccAddressFromBech32(*recipient)
	if err != nil {
		return fmt.Errorf("--recipient: %w", err)
	}
	var sender util.HexAddress
	copy(sender[12:], router)
	paddedRecipient := make([]byte, 32)
	copy(paddedRecipient[12:], account)
	payload, err := warptypes.NewWarpPayload(paddedRecipient, *new(big.Int).SetUint64(*amount))
	if err != nil {
		return err
	}
	message := util.HyperlaneMessage{
		Version: coretypes.MESSAGE_VERSION, Nonce: uint32(*nonce),
		Origin: uint32(*originDomain), Sender: sender,
		Destination: uint32(*localDomain), Recipient: token, Body: payload.Bytes(),
	}

	type signer struct {
		key     *ecdsa.PrivateKey
		address []byte
	}
	signers := make([]signer, 0)
	for _, raw := range strings.Split(*keysFlag, ",") {
		key, err := parseKey(raw)
		if err != nil {
			return fmt.Errorf("--keys: %w", err)
		}
		signers = append(signers, signer{key: key, address: ethcrypto.PubkeyToAddress(key.PublicKey).Bytes()})
	}
	sort.Slice(signers, func(i, j int) bool { return bytes.Compare(signers[i].address, signers[j].address) < 0 })

	var metadata ismtypes.MessageIdMultisigMetadata
	metadata.MerkleTreeHook = hook
	copy(metadata.MerkleRoot[:], bytes.Repeat([]byte{0xe2}, 32))
	metadata.MerkleIndex = uint32(*nonce)
	digest := metadata.Digest(&message)

	raw := append(append([]byte(nil), metadata.MerkleTreeHook[:]...), metadata.MerkleRoot[:]...)
	raw = binary.BigEndian.AppendUint32(raw, metadata.MerkleIndex)
	validators := make([]string, 0, len(signers))
	signatures := make([][]byte, 0, len(signers))
	for _, s := range signers {
		signature, err := ethcrypto.Sign(digest[:], s.key)
		if err != nil {
			return err
		}
		// Upstream recovery expects Ethereum's v in {27, 28}.
		signature[64] += 27
		raw = append(raw, signature...)
		validators = append(validators, util.EncodeEthHex(s.address))
		signatures = append(signatures, append([]byte(nil), signature...))
	}
	ok, err := ismtypes.VerifyMultisig(validators, uint32(len(signers)), signatures, digest)
	if err != nil || !ok {
		return fmt.Errorf("self-check: signatures do not verify (%v)", err)
	}
	id := message.Id()
	return printJSON(map[string]any{
		"message_id": util.EncodeEthHex(id.Bytes()),
		"message":    hex.EncodeToString(message.Bytes()),
		"metadata":   hex.EncodeToString(raw),
	})
}
