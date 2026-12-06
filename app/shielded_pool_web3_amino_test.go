package app

import (
	"bytes"
	"encoding/hex"
	"testing"

	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	cosmoseip712 "github.com/cosmos/evm/ethereum/eip712"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	shieldtypes "github.com/TrueOpen/node/x/shield/types"
)

// TestShieldedPoolWeb3AminoCrossLanguageDigests pins MsgDepositShield and MsgWithdrawShield
// canonical Amino JSON sign docs and Web3 EIP-712 digests byte-for-byte against trueopen-sdk.
func TestShieldedPoolWeb3AminoCrossLanguageDigests(t *testing.T) {
	addrA := sdk.AccAddress(bytes.Repeat([]byte{0x33}, 20))
	addrB := sdk.AccAddress(bytes.Repeat([]byte{0x71}, 20))
	require.Equal(t, "trueopen1xvenxvenxvenxvenxvenxvenxvenxven7n5qcc", addrA.String())
	require.Equal(t, "trueopen1w9chzut3w9chzut3w9chzut3w9chzut30plamu", addrB.String())

	application := bootAppMinimal(t)
	ctx := application.NewContextLegacy(true, cmtproto.Header{ChainID: SimAppChainID, Height: application.LastBlockHeight() + 1})

	noteSecret := bytes.Repeat([]byte{0x11}, 32)
	noteSecret[0] &= 0x1f
	root := bytes.Repeat([]byte{0x12}, 32)
	root[0] &= 0x1f
	nf := bytes.Repeat([]byte{0x13}, 32)
	nf[0] &= 0x1f
	changeCm := bytes.Repeat([]byte{0x14}, 32)
	changeCm[0] &= 0x1f
	zeroCm := make([]byte, 32)
	proof := bytes.Repeat([]byte{0x80}, 128)
	memo := []byte{0x01, 0x02, 0x03, 0x04}

	cases := []struct {
		name        string
		msg         sdk.Msg
		wantSignDoc string
		wantDigest  string
	}{
		{
			name: "deposit_with_memo",
			msg: &shieldtypes.MsgDepositShield{
				DepositorAddress:     addrA.String(),
				Amount:               shared.NewAmount(1_000_000),
				NoteSecretCommitment: noteSecret,
				EncryptedMemo:        memo,
			},
			wantSignDoc: `{"account_number":"7","chain_id":"node-simapp","fee":{"amount":[{"amount":"5000","denom":"utop"}],"gas":"300000"},"memo":"","msgs":[{"type":"trueopen/x/shield/MsgDepositShield","value":{"amount":{"atomic_units":"1000000"},"depositor_address":"trueopen1xvenxvenxvenxvenxvenxvenxvenxven7n5qcc","encrypted_memo":"AQIDBA==","note_secret_commitment":"ERERERERERERERERERERERERERERERERERERERERERE="}}],"sequence":"3"}`,
			wantDigest:  "82378c0b007cf2e85f03875a965cbd13dd01a5ef9521bb34ad5c7b24a9706e37",
		},
		{
			name: "deposit_no_memo",
			msg: &shieldtypes.MsgDepositShield{
				DepositorAddress:     addrA.String(),
				Amount:               shared.NewAmount(1_000_000),
				NoteSecretCommitment: noteSecret,
			},
			wantSignDoc: `{"account_number":"7","chain_id":"node-simapp","fee":{"amount":[{"amount":"5000","denom":"utop"}],"gas":"300000"},"memo":"","msgs":[{"type":"trueopen/x/shield/MsgDepositShield","value":{"amount":{"atomic_units":"1000000"},"depositor_address":"trueopen1xvenxvenxvenxvenxvenxvenxvenxven7n5qcc","note_secret_commitment":"ERERERERERERERERERERERERERERERERERERERERERE="}}],"sequence":"3"}`,
			wantDigest:  "24f010abb4c57b63494601c605506e8db8c0be8c0685c7916fbbefbbf39ed153",
		},
		{
			name: "withdraw_direct_no_memo",
			msg: &shieldtypes.MsgWithdrawShield{
				SignerAddress:    addrA.String(),
				RecipientAddress: addrA.String(),
				CircuitVersion:   4,
				Proof:            proof,
				MerkleRoot:       root,
				Nullifiers:       [][]byte{nf},
				ChangeCommitment: zeroCm,
				WithdrawAmount:   shared.NewAmount(1_000_000),
				RelayFee:         shared.NewAmount(0),
			},
			wantSignDoc: `{"account_number":"7","chain_id":"node-simapp","fee":{"amount":[{"amount":"5000","denom":"utop"}],"gas":"300000"},"memo":"","msgs":[{"type":"trueopen/x/shield/MsgWithdrawShield","value":{"change_commitment":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","circuit_version":4,"merkle_root":"EhISEhISEhISEhISEhISEhISEhISEhISEhISEhISEhI=","nullifiers":["ExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExM="],"proof":"gICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgIA=","recipient_address":"trueopen1xvenxvenxvenxvenxvenxvenxvenxven7n5qcc","relay_fee":{"atomic_units":"0"},"signer_address":"trueopen1xvenxvenxvenxvenxvenxvenxvenxven7n5qcc","withdraw_amount":{"atomic_units":"1000000"}}}],"sequence":"3"}`,
			wantDigest:  "08da8b511330da2199fbb6bfe5b1e31d6c1f458cf24cf5bbfed8d62cea20e270",
		},
		{
			name: "withdraw_relayed_with_memo",
			msg: &shieldtypes.MsgWithdrawShield{
				SignerAddress:       addrB.String(),
				RecipientAddress:    addrA.String(),
				CircuitVersion:      4,
				Proof:               proof,
				MerkleRoot:          root,
				Nullifiers:          [][]byte{nf},
				ChangeCommitment:    changeCm,
				WithdrawAmount:      shared.NewAmount(1_000_000),
				RelayFee:            shared.NewAmount(1_000),
				ChangeEncryptedMemo: memo,
			},
			wantSignDoc: `{"account_number":"7","chain_id":"node-simapp","fee":{"amount":[{"amount":"5000","denom":"utop"}],"gas":"300000"},"memo":"","msgs":[{"type":"trueopen/x/shield/MsgWithdrawShield","value":{"change_commitment":"FBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQ=","change_encrypted_memo":"AQIDBA==","circuit_version":4,"merkle_root":"EhISEhISEhISEhISEhISEhISEhISEhISEhISEhISEhI=","nullifiers":["ExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExM="],"proof":"gICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgIA=","recipient_address":"trueopen1xvenxvenxvenxvenxvenxvenxvenxven7n5qcc","relay_fee":{"atomic_units":"1000"},"signer_address":"trueopen1w9chzut3w9chzut3w9chzut3w9chzut30plamu","withdraw_amount":{"atomic_units":"1000000"}}}],"sequence":"3"}`,
			wantDigest:  "875ff8815be7c01a94d88d2c4d43e07a36a3aad40cb23eebbf87cd13ba8796ab",
		},
	}

	ext, err := codectypes.NewAnyWithValue(&cosmoseip712.ExtensionOptionsWeb3Tx{TypedDataChainID: 424242})
	require.NoError(t, err)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := application.TxConfig().NewTxBuilder()
			require.NoError(t, builder.SetMsgs(tc.msg))
			builder.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin("utop", 5000)))
			builder.SetGasLimit(300_000)
			builder.(interface{ SetExtensionOptions(...*codectypes.Any) }).SetExtensionOptions(ext)

			doc, err := canonicalAminoSignDoc(application.LegacyAmino(), SimAppChainID, 7, 3, builder.GetTx())
			require.NoError(t, err)
			require.Equal(t, tc.wantSignDoc, string(doc), "canonical Amino signDoc must match trueopen-sdk byte-for-byte")

			typed, err := buildWeb3TypedData(424242, doc)
			require.NoError(t, err)
			digest, err := web3TypedDataHash(typed)
			require.NoError(t, err)
			require.Equal(t, tc.wantDigest, hex.EncodeToString(digest), "EIP-712 digest must match trueopen-sdk byte-for-byte")
		})
	}

	// End-to-end Ante Web3 EIP-712 signature verification for MsgDepositShield and MsgWithdrawShield.
	signerPriv := &ethsecp256k1.PrivKey{Key: bytes.Repeat([]byte{0x44}, 32)}
	signerPub := signerPriv.PubKey()
	signerAccAddr := sdk.AccAddress(signerPub.Address())
	storedAcc := application.AuthKeeper.NewAccountWithAddress(ctx, signerAccAddr)
	require.NoError(t, storedAcc.SetPubKey(signerPub))
	require.NoError(t, storedAcc.SetSequence(3))
	application.AuthKeeper.SetAccount(ctx, storedAcc)
	accNum := storedAcc.GetAccountNumber()

	ecdsaKey, err := ethcrypto.ToECDSA(signerPriv.Key)
	require.NoError(t, err)
	verifier := trueopenSignatureVerificationDecorator{accounts: application.AuthKeeper, amino: application.LegacyAmino()}

	for _, msg := range []sdk.Msg{
		&shieldtypes.MsgDepositShield{
			DepositorAddress:     signerAccAddr.String(),
			Amount:               shared.NewAmount(1_000_000),
			NoteSecretCommitment: noteSecret,
			EncryptedMemo:        memo,
		},
		&shieldtypes.MsgWithdrawShield{
			SignerAddress:    signerAccAddr.String(),
			RecipientAddress: signerAccAddr.String(),
			CircuitVersion:   4,
			Proof:            proof,
			MerkleRoot:       root,
			Nullifiers:       [][]byte{nf},
			ChangeCommitment: zeroCm,
			WithdrawAmount:   shared.NewAmount(1_000_000),
			RelayFee:         shared.NewAmount(0),
		},
	} {
		builder := application.TxConfig().NewTxBuilder()
		require.NoError(t, builder.SetMsgs(msg))
		builder.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin("utop", 5000)))
		builder.SetGasLimit(300_000)
		builder.(interface{ SetExtensionOptions(...*codectypes.Any) }).SetExtensionOptions(ext)

		doc, err := canonicalAminoSignDoc(application.LegacyAmino(), SimAppChainID, accNum, 3, builder.GetTx())
		require.NoError(t, err)
		typed, err := buildWeb3TypedData(424242, doc)
		require.NoError(t, err)
		digest, err := web3TypedDataHash(typed)
		require.NoError(t, err)

		sig, err := ethcrypto.Sign(digest, ecdsaKey)
		require.NoError(t, err)
		sig[64] += 27
		require.NoError(t, builder.SetSignatures(signing.SignatureV2{
			PubKey:   signerPub,
			Sequence: 3,
			Data: &signing.SingleSignatureData{
				SignMode:  signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON,
				Signature: sig,
			},
		}))
		require.NoError(t, verifier.verify(ctx, builder.GetTx()))
	}
}
