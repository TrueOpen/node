package cmd

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/bcp-innovations/hyperlane-cosmos/util"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

const bridgeSignerTestChainID = "trueopen-bridge-signer-test-1"

var bridgeSignerTestOperator = sdk.AccAddress(bytes.Repeat([]byte{0x42}, 20)).String()

func runBridgeCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newBridgeCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func bridgeSignerKeyFile(t *testing.T) (string, []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bridge_signer.key")
	address, err := writeBridgeSignerKeyFile(path)
	require.NoError(t, err)
	return path, address
}

func TestBridgeSignerKeygenWritesAPrivateFileOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge_signer.key")
	out, err := runBridgeCmd(t, "signer-keygen", "--key-file", path)
	require.NoError(t, err)

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	key, err := readBridgeSignerKeyFile(path)
	require.NoError(t, err)
	require.Contains(t, out, util.EncodeEthHex(ethcrypto.PubkeyToAddress(key.PublicKey).Bytes()))

	before, err := os.ReadFile(path)
	require.NoError(t, err)
	_, err = runBridgeCmd(t, "signer-keygen", "--key-file", path)
	require.ErrorContains(t, err, "refusing to overwrite")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

// The printed row must be exactly what the chain accepts: the genesis signer
// row fields, and the base64 bytes a governance proposal carries.
func TestBridgeSignerPoPRowVerifiesOnChain(t *testing.T) {
	path, address := bridgeSignerKeyFile(t)
	for _, version := range []uint64{1, 2} {
		out, err := runBridgeCmd(t, "signer-pop", bridgeSignerTestOperator, "--chain-id", bridgeSignerTestChainID,
			"--key-file", path, "--key-version", strconv.FormatUint(version, 10), "--storage-location", "s3://checkpoints/v")
		require.NoError(t, err)
		var printed struct {
			Genesis  genesisBridgeSigner `json:"genesis_signer"`
			Proposal struct {
				Operator   string `json:"target_operator"`
				KeyVersion uint64 `json:"key_version"`
				Signer     string `json:"bridge_signer_address_raw20"`
				PoP        string `json:"bridge_signer_pop_signature"`
			} `json:"proposal"`
		}
		// Strict, as apply-bridge reads its input.
		decoder := json.NewDecoder(strings.NewReader(out))
		decoder.DisallowUnknownFields()
		require.NoError(t, decoder.Decode(&printed))
		row := printed.Genesis
		require.Equal(t, bridgeSignerTestOperator, row.OperatorAddress)
		require.Equal(t, util.EncodeEthHex(address), row.SignerAddress)
		require.Equal(t, version, row.KeyVersion)
		require.Equal(t, "s3://checkpoints/v", row.StorageLocation)

		pop, err := util.DecodeEthHex(row.PopSignature)
		require.NoError(t, err)
		require.NoError(t, hubtypes.VerifyBridgeSignerPoP(bridgeSignerTestChainID, bridgeSignerTestOperator, address, pop, version))
		require.Error(t, hubtypes.VerifyBridgeSignerPoP("another-chain", bridgeSignerTestOperator, address, pop, version))
		require.Error(t, hubtypes.VerifyBridgeSignerPoP(bridgeSignerTestChainID, bridgeSignerTestOperator, address, pop, version+1))

		require.Equal(t, bridgeSignerTestOperator, printed.Proposal.Operator)
		require.Equal(t, version, printed.Proposal.KeyVersion)
		rawSigner, err := base64.StdEncoding.DecodeString(printed.Proposal.Signer)
		require.NoError(t, err)
		require.Equal(t, address, rawSigner)
		rawPoP, err := base64.StdEncoding.DecodeString(printed.Proposal.PoP)
		require.NoError(t, err)
		require.Equal(t, pop, rawPoP)
	}
}

// A KMS-held key: export the digest, sign it outside, check it with verify.
func TestBridgeSignerDigestOnlyRoundTripsThroughVerify(t *testing.T) {
	key, err := ethcrypto.GenerateKey()
	require.NoError(t, err)
	address := ethcrypto.PubkeyToAddress(key.PublicKey).Bytes()

	out, err := runBridgeCmd(t, "signer-pop", bridgeSignerTestOperator, "--chain-id", bridgeSignerTestChainID,
		"--signer-address", util.EncodeEthHex(address), "--digest-only")
	require.NoError(t, err)
	var printed struct {
		Digest string `json:"digest"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &printed))
	want, err := hubtypes.BridgeSignerPoPDigest(bridgeSignerTestChainID, bridgeSignerTestOperator, address, 1)
	require.NoError(t, err)
	require.Equal(t, util.EncodeEthHex(want[:]), printed.Digest)

	signature, err := ethcrypto.Sign(want[:], key)
	require.NoError(t, err)
	signature[64] += 27
	out, err = runBridgeCmd(t, "verify-signer-pop", bridgeSignerTestOperator, util.EncodeEthHex(address),
		util.EncodeEthHex(signature), "--chain-id", bridgeSignerTestChainID)
	require.NoError(t, err)
	require.Contains(t, out, "ok:")

	// The same signature does not verify for another chain or key_version.
	_, err = runBridgeCmd(t, "verify-signer-pop", bridgeSignerTestOperator, util.EncodeEthHex(address),
		util.EncodeEthHex(signature), "--chain-id", "another-chain")
	require.Error(t, err)
	_, err = runBridgeCmd(t, "verify-signer-pop", bridgeSignerTestOperator, util.EncodeEthHex(address),
		util.EncodeEthHex(signature), "--chain-id", bridgeSignerTestChainID, "--key-version", "2")
	require.Error(t, err)
}

func TestBridgeSignerPoPRefusesUnsafeInput(t *testing.T) {
	path, address := bridgeSignerKeyFile(t)

	t.Run("key file readable by others", func(t *testing.T) {
		require.NoError(t, os.Chmod(path, 0o644))
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		_, err := runBridgeCmd(t, "signer-pop", bridgeSignerTestOperator, "--chain-id", bridgeSignerTestChainID, "--key-file", path)
		require.ErrorContains(t, err, "accessible to other users")
	})
	t.Run("signer is the operator key", func(t *testing.T) {
		operator := sdk.AccAddress(address).String()
		_, err := runBridgeCmd(t, "signer-pop", operator, "--chain-id", bridgeSignerTestChainID, "--key-file", path)
		require.ErrorContains(t, err, "must not be the operator key")
		_, err = runBridgeCmd(t, "signer-pop", operator, "--chain-id", bridgeSignerTestChainID,
			"--signer-address", util.EncodeEthHex(address), "--digest-only")
		require.ErrorContains(t, err, "must not be the operator key")
	})
	t.Run("no chain-id", func(t *testing.T) {
		_, err := runBridgeCmd(t, "signer-pop", bridgeSignerTestOperator, "--key-file", path)
		require.ErrorContains(t, err, "chain-id")
	})
	t.Run("key_version zero", func(t *testing.T) {
		_, err := runBridgeCmd(t, "signer-pop", bridgeSignerTestOperator, "--chain-id", bridgeSignerTestChainID,
			"--key-file", path, "--key-version", "0")
		require.ErrorContains(t, err, "at least 1")
	})
	t.Run("both key file and digest-only", func(t *testing.T) {
		_, err := runBridgeCmd(t, "signer-pop", bridgeSignerTestOperator, "--chain-id", bridgeSignerTestChainID,
			"--key-file", path, "--signer-address", util.EncodeEthHex(address), "--digest-only")
		require.Error(t, err)
	})
	t.Run("malformed key file", func(t *testing.T) {
		bad := filepath.Join(t.TempDir(), "bad.key")
		require.NoError(t, os.WriteFile(bad, []byte(strings.Repeat("zz", 32)), 0o600))
		_, err := runBridgeCmd(t, "signer-pop", bridgeSignerTestOperator, "--chain-id", bridgeSignerTestChainID, "--key-file", bad)
		require.Error(t, err)
	})
}
