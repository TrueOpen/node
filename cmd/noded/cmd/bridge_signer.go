package cmd

// `noded bridge` — local commands for a validator's bridge signer key.
//
// The bridge signer key signs Hyperlane checkpoints; a threshold of them can
// mint USDC, so the bridge spec (§8) keeps it apart from the consensus and
// operator keys: never the same private key, file or KMS slot, and not on the
// interactive machine that holds the operator key. These commands therefore
// take the operator address as plain text and never open a keyring. They run
// where the signer agent runs, against the key the agent itself loads.
//
//	noded bridge signer-keygen --key-file F            new key file, prints its address
//	noded bridge signer-pop <operator> --key-file F    PoP for genesis, MintBond or rotation
//	noded bridge signer-pop <operator> --signer-address A --digest-only
//	                                                   digest to sign in a KMS/HSM
//	noded bridge verify-signer-pop <operator> <signer> <pop>
//	                                                   check a PoP before it is used
//
// The key file holds 0x-prefixed hex, the form the Hyperlane validator agent
// reads. A Cosmos keyring is deliberately not supported: the agent cannot load
// one, so a keyring copy would be a second home for the most valuable key.

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/client/flags"
	sdk "github.com/cosmos/cosmos-sdk/types"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"

	"github.com/bcp-innovations/hyperlane-cosmos/util"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

const (
	flagKeyFile         = "key-file"
	flagKeyVersion      = "key-version"
	flagSignerAddress   = "signer-address"
	flagDigestOnly      = "digest-only"
	flagStorageLocation = "storage-location"
)

func newBridgeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:                        "bridge",
		Short:                      "Bridge signer key utilities",
		SuggestionsMinimumDistance: 2,
		RunE:                       client.ValidateCmd,
	}
	cmd.AddCommand(newBridgeSignerKeygenCmd(), newBridgeSignerPoPCmd(), newBridgeVerifySignerPoPCmd())
	return cmd
}

func newBridgeSignerKeygenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "signer-keygen",
		Short: "Generate a bridge signer key file and print its address",
		Long: "Generate a bridge signer secp256k1 key and write it as 0x hex with 0600\n" +
			"permissions, the form the Hyperlane validator agent loads.\n\n" +
			"An existing file is never overwritten: the registered address is bound by\n" +
			"genesis or a governance rotation, so replacing the key in place would leave\n" +
			"the agent signing with a key the ISM does not know.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := cmd.Flags().GetString(flagKeyFile)
			if err != nil {
				return err
			}
			if strings.TrimSpace(path) == "" {
				return fmt.Errorf("--%s is required", flagKeyFile)
			}
			address, err := writeBridgeSignerKeyFile(path)
			if err != nil {
				return err
			}
			cmd.Printf("wrote %s\nbridge_signer_address: %s\n", path, util.EncodeEthHex(address))
			return nil
		},
	}
	cmd.Flags().String(flagKeyFile, "", "Path of the key file to create (required)")
	return cmd
}

func newBridgeSignerPoPCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "signer-pop [operator-address]",
		Short: "Sign the bridge signer proof of possession",
		Long: "Sign the TRUEOPEN_BRIDGE_SIGNER_POP_V1 digest over (chain_id, operator,\n" +
			"bridge signer address, key_version) and print the signer row.\n\n" +
			"key_version is 1 in genesis and in MintBondV1; RotateBridgeSignerV1 needs the\n" +
			"validator's current key_version plus one.\n\n" +
			"Output: genesis_signer is the signer entry `noded genesis apply-bridge`\n" +
			"reads; proposal holds the base64 bytes a MintBondV1 or\n" +
			"RotateBridgeSignerV1 proposal carries.\n\n" +
			"For a key held in a KMS or HSM, pass --signer-address with --digest-only,\n" +
			"sign the printed digest there as a low-S recoverable secp256k1 signature\n" +
			"R||S||V with V in {27,28}, and check it with `verify-signer-pop`.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			chainID, version, err := bridgePoPScope(cmd)
			if err != nil {
				return err
			}
			operator := args[0]
			keyFile, _ := cmd.Flags().GetString(flagKeyFile)
			signerText, _ := cmd.Flags().GetString(flagSignerAddress)
			digestOnly, _ := cmd.Flags().GetBool(flagDigestOnly)

			if digestOnly {
				if keyFile != "" || signerText == "" {
					return fmt.Errorf("--%s takes --%s and no --%s", flagDigestOnly, flagSignerAddress, flagKeyFile)
				}
				signer, err := parseBridgeSignerAddress(signerText)
				if err != nil {
					return err
				}
				if err := requireSignerIsNotOperator(operator, signer); err != nil {
					return err
				}
				digest, err := hubtypes.BridgeSignerPoPDigest(chainID, operator, signer, version)
				if err != nil {
					return err
				}
				return printBridgeJSON(cmd, map[string]any{
					"chain_id": chainID, "operator_address": operator,
					"bridge_signer_address": util.EncodeEthHex(signer), "key_version": version,
					"digest": util.EncodeEthHex(digest[:]),
				})
			}

			if keyFile == "" || signerText != "" {
				return fmt.Errorf("pass --%s, or --%s with --%s", flagKeyFile, flagSignerAddress, flagDigestOnly)
			}
			key, err := readBridgeSignerKeyFile(keyFile)
			if err != nil {
				return err
			}
			signer := ethcrypto.PubkeyToAddress(key.PublicKey).Bytes()
			if err := requireSignerIsNotOperator(operator, signer); err != nil {
				return err
			}
			pop, err := signBridgeSignerPoP(key, chainID, operator, version)
			if err != nil {
				return err
			}
			storage, _ := cmd.Flags().GetString(flagStorageLocation)
			// genesis_signer is exactly an apply-bridge signer entry, which is
			// decoded strictly; proposal holds the same bytes in the protojson
			// form MintBondV1 and RotateBridgeSignerV1 carry.
			return printBridgeJSON(cmd, map[string]any{
				"genesis_signer": genesisBridgeSigner{
					OperatorAddress: operator,
					SignerAddress:   util.EncodeEthHex(signer),
					KeyVersion:      version,
					PopSignature:    util.EncodeEthHex(pop),
					StorageLocation: storage,
				},
				"proposal": map[string]any{
					"target_operator":             operator,
					"key_version":                 version,
					"bridge_signer_address_raw20": base64.StdEncoding.EncodeToString(signer),
					"bridge_signer_pop_signature": base64.StdEncoding.EncodeToString(pop),
				},
			})
		},
	}
	cmd.Flags().String(flags.FlagChainID, "", "Chain-id the signer is registered on; the PoP is bound to it (required)")
	cmd.Flags().Uint64(flagKeyVersion, 1, "key_version: 1 for genesis and MintBond, current+1 for a rotation")
	cmd.Flags().String(flagKeyFile, "", "Bridge signer key file (0x hex, mode 0600)")
	cmd.Flags().String(flagSignerAddress, "", "Bridge signer address, 0x 20 bytes; with --digest-only")
	cmd.Flags().Bool(flagDigestOnly, false, "Print the digest to sign elsewhere instead of signing")
	cmd.Flags().String(flagStorageLocation, "", "Checkpoint storage URI to put in the signer row")
	return cmd
}

func newBridgeVerifySignerPoPCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "verify-signer-pop [operator-address] [bridge-signer-address] [pop-signature]",
		Short: "Verify a bridge signer proof of possession",
		Long: "Run the check the chain applies to a bridge signer PoP: the signature must\n" +
			"recover to the signer address over the digest for this chain-id, operator\n" +
			"and key_version, and the signer must not be the operator's own address.\n" +
			"Use it on a KMS-produced signature, or to review a proposal before voting.",
		Args: cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			chainID, version, err := bridgePoPScope(cmd)
			if err != nil {
				return err
			}
			signer, err := parseBridgeSignerAddress(args[1])
			if err != nil {
				return err
			}
			pop, err := util.DecodeEthHex(args[2])
			if err != nil {
				return fmt.Errorf("pop-signature: %w", err)
			}
			if err := requireSignerIsNotOperator(args[0], signer); err != nil {
				return err
			}
			if err := hubtypes.VerifyBridgeSignerPoP(chainID, args[0], signer, pop, version); err != nil {
				return err
			}
			cmd.Printf("ok: %s holds %s at key_version %d on %s\n", args[0], util.EncodeEthHex(signer), version, chainID)
			return nil
		},
	}
	cmd.Flags().String(flags.FlagChainID, "", "Chain-id the PoP must be bound to (required)")
	cmd.Flags().Uint64(flagKeyVersion, 1, "key_version the PoP must be bound to")
	return cmd
}

func bridgePoPScope(cmd *cobra.Command) (string, uint64, error) {
	chainID, err := cmd.Flags().GetString(flags.FlagChainID)
	if err != nil {
		return "", 0, err
	}
	if strings.TrimSpace(chainID) == "" {
		return "", 0, fmt.Errorf("--%s is required: the PoP digest is chain-id bound", flags.FlagChainID)
	}
	version, err := cmd.Flags().GetUint64(flagKeyVersion)
	if err != nil {
		return "", 0, err
	}
	if version == 0 {
		return "", 0, fmt.Errorf("--%s must be at least 1", flagKeyVersion)
	}
	return chainID, version, nil
}

// signBridgeSignerPoP signs the PoP digest and checks the result with the
// chain's own verifier, so the command cannot print a PoP the chain rejects.
func signBridgeSignerPoP(key *ecdsa.PrivateKey, chainID, operator string, version uint64) ([]byte, error) {
	signer := ethcrypto.PubkeyToAddress(key.PublicKey).Bytes()
	digest, err := hubtypes.BridgeSignerPoPDigest(chainID, operator, signer, version)
	if err != nil {
		return nil, err
	}
	pop, err := ethcrypto.Sign(digest[:], key)
	if err != nil {
		return nil, err
	}
	// go-ethereum emits V in {0,1}; the PoP wire form is Ethereum's {27,28}.
	pop[64] += 27
	if err := hubtypes.VerifyBridgeSignerPoP(chainID, operator, signer, pop, version); err != nil {
		return nil, fmt.Errorf("self-check of the signed PoP failed: %w", err)
	}
	return pop, nil
}

// requireSignerIsNotOperator is the spec's mechanical three-key isolation
// gate: a bridge signer equal to the operator's own raw20 is refused before
// it can reach genesis or a proposal.
func requireSignerIsNotOperator(operator string, signer []byte) error {
	raw, err := sdk.AccAddressFromBech32(operator)
	if err != nil {
		return fmt.Errorf("operator-address: %w", err)
	}
	if bytes.Equal(raw, signer) {
		return errors.New("the bridge signer must not be the operator key: use a separate key (bridge spec §8)")
	}
	return nil
}

func parseBridgeSignerAddress(text string) ([]byte, error) {
	address, err := util.DecodeEthHex(strings.TrimSpace(text))
	if err != nil || len(address) != 20 {
		return nil, fmt.Errorf("bridge signer address must be 0x and 20 bytes, got %q", text)
	}
	return address, nil
}

func writeBridgeSignerKeyFile(path string) ([]byte, error) {
	key, err := ethcrypto.GenerateKey()
	if err != nil {
		return nil, err
	}
	// O_EXCL makes "never overwrite" hold even against a concurrent writer.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("refusing to overwrite existing bridge signer key at %q", path)
		}
		return nil, err
	}
	encoded := "0x" + hex.EncodeToString(ethcrypto.FromECDSA(key)) + "\n"
	if _, err := file.WriteString(encoded); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	return ethcrypto.PubkeyToAddress(key.PublicKey).Bytes(), nil
}

// readBridgeSignerKeyFile refuses a key file other users can read: whoever
// can read a threshold of these files can mint the bridge's whole collateral.
func readBridgeSignerKeyFile(path string) (*ecdsa.PrivateKey, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("bridge signer key %q is accessible to other users (mode %04o); chmod 600 it", path, info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := ethcrypto.HexToECDSA(strings.TrimPrefix(strings.TrimSpace(string(raw)), "0x"))
	if err != nil {
		return nil, fmt.Errorf("bridge signer key %q: %w", path, err)
	}
	return key, nil
}

func printBridgeJSON(cmd *cobra.Command, value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	cmd.Println(string(encoded))
	return nil
}
