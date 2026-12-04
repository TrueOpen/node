package types

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

func TestIsolatedSessionOwnerProofMatchesPublishedVectors(t *testing.T) {
	pubBytes, err := hex.DecodeString("034f355bdcb7cc0af728ef3cceb9615d90684bb5b2ca5f859ab0f0b704075871aa")
	require.NoError(t, err)
	pubKey, derivedAddr, err := ParseIsolatedOwnerPubKey(pubBytes)
	require.NoError(t, err)
	require.Equal(t, "19e7e376e7c213b7e7e7e46cc70a5dd086daff2a", hex.EncodeToString(derivedAddr))

	t.Run("account_funded_with_session_key_v1", func(t *testing.T) {
		funder := bytes.Repeat([]byte{0xaa}, 20)
		builder := bytes.Repeat([]byte{0xbb}, 20)
		sessionKey := bytes.Repeat([]byte{0xdd}, 20)
		in := IsolatedSessionOwnerProofInput{
			ChainID:        "trueopen-localnet-1",
			OwnerPubkey:    pubBytes,
			OwnerAddress:   derivedAddr,
			FunderKind:     SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
			FunderAccount:  funder,
			RefundKind:     SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
			RefundTarget:   funder,
			InitialBuilder: builder,
			InitialDeposit: 1_000_000,
			AdminReserve:   50_000,
			SessionKey: &SessionKeyGrantV1{
				SessionKey:   sessionKey,
				ExpiryHeight: 50_000,
				SpendCap:     shared.NewAmount(250_000),
			},
		}
		digest, err := IsolatedSessionOwnerProofDigest(in)
		require.NoError(t, err)
		require.Equal(t, "d6026163555d52333d5bf86199ae38ce72fb843a7b96785c727f10be2bfe322a", hex.EncodeToString(digest[:]))

		sig, err := hex.DecodeString("566b76602325acf51805f5403c68b9249f9fd1b53b2de05ac21f09e3b3fea60b241b326506034ec0a0c901d2aa894717d5d392b9badbddba79f3d95e3516b16f")
		require.NoError(t, err)
		require.NoError(t, VerifyIsolatedSessionOwnerProof(pubKey, in, sig))

		// Cross-chain replay changes the digest and fails signature verification.
		otherChain := in
		otherChain.ChainID = "trueopen-localnet-2"
		otherDigest, err := IsolatedSessionOwnerProofDigest(otherChain)
		require.NoError(t, err)
		require.Equal(t, "dc97732028839eed219895df6ffaa9633e0eae1233445aad3616e85bc835625a", hex.EncodeToString(otherDigest[:]))
		require.Error(t, VerifyIsolatedSessionOwnerProof(pubKey, otherChain, sig))

		// Tampering with the session key fails verification.
		tamperedKey := in
		tamperedKey.SessionKey = &SessionKeyGrantV1{
			SessionKey:   bytes.Repeat([]byte{0xee}, 20),
			ExpiryHeight: 50_000,
			SpendCap:     shared.NewAmount(250_000),
		}
		require.Error(t, VerifyIsolatedSessionOwnerProof(pubKey, tamperedKey, sig))
	})

	t.Run("shield_pool_funded_no_session_key_v1", func(t *testing.T) {
		noteCommitment := bytes.Repeat([]byte{0xcc}, 32)
		builder := bytes.Repeat([]byte{0xbb}, 20)
		in := IsolatedSessionOwnerProofInput{
			ChainID:        "trueopen-localnet-1",
			OwnerPubkey:    pubBytes,
			OwnerAddress:   derivedAddr,
			FunderKind:     SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
			FunderAccount:  nil,
			RefundKind:     SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE,
			RefundTarget:   noteCommitment,
			InitialBuilder: builder,
			InitialDeposit: 1_000_000,
			AdminReserve:   50_000,
			SessionKey:     nil,
		}
		digest, err := IsolatedSessionOwnerProofDigest(in)
		require.NoError(t, err)
		require.Equal(t, "00ce7df4ea402b57cf734a09e6e1b8e74cbd736fe799c151f8223490c70537bf", hex.EncodeToString(digest[:]))

		sig, err := hex.DecodeString("d265190767d9e856646588d2a181bd8efb5bd5cb3ce57862e7a57cf56ebf25c86db576f0d56b259efc2c4e9742b6b3eaf34a1b403586c4f62279daaa1d1d44fd")
		require.NoError(t, err)
		require.NoError(t, VerifyIsolatedSessionOwnerProof(pubKey, in, sig))

		// Cross-chain replay matches published vector.
		otherChain := in
		otherChain.ChainID = "trueopen-localnet-2"
		otherDigest, err := IsolatedSessionOwnerProofDigest(otherChain)
		require.NoError(t, err)
		require.Equal(t, "b752dad5a7952cda6fa543e8acb10da730092ed926fa1014ed04a37f1ccd8761", hex.EncodeToString(otherDigest[:]))
	})

	t.Run("rejects_invalid_inputs", func(t *testing.T) {
		_, _, err := ParseIsolatedOwnerPubKey(bytes.Repeat([]byte{0x04}, 33))
		require.Error(t, err)
		_, _, err = ParseIsolatedOwnerPubKey(bytes.Repeat([]byte{0x02}, 32))
		require.Error(t, err)

		in := IsolatedSessionOwnerProofInput{
			ChainID:        "trueopen-localnet-1",
			OwnerPubkey:    pubBytes,
			OwnerAddress:   derivedAddr,
			FunderKind:     SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
			FunderAccount:  bytes.Repeat([]byte{0xaa}, 20),
			RefundKind:     SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
			RefundTarget:   bytes.Repeat([]byte{0xaa}, 20),
			InitialBuilder: bytes.Repeat([]byte{0xbb}, 20),
			InitialDeposit: 1_000_000,
			AdminReserve:   50_000,
			SessionKey: &SessionKeyGrantV1{
				SessionKey:   bytes.Repeat([]byte{0xdd}, 20),
				ExpiryHeight: 50_000,
				SpendCap:     shared.Amount{AtomicUnits: "18446744073709551616"},
			},
		}
		_, err = IsolatedSessionOwnerProofDigest(in)
		require.Error(t, err, "spend_cap exceeding uint64 must be rejected")
	})
}

func TestIsolatedSessionParamsValidationAndHashing(t *testing.T) {
	v1 := DefaultTaskParams()
	require.NoError(t, v1.Validate())
	require.Len(t, CanonicalTaskParamsTypedFields(v1), 13)

	// Setting isolated_session fields under schema_version 1 is rejected.
	v1Bad := v1
	v1Bad.IsolatedSession.IsolatedSessionEnabled = true
	require.ErrorContains(t, v1Bad.Validate(), "schema_version 2")

	// Schema version 2 with isolated sessions disabled validates cleanly.
	v2 := DefaultTaskParamsV2()
	require.NoError(t, v2.Validate())
	require.Len(t, CanonicalTaskParamsTypedFields(v2), 14)

	hashV1, err := TaskParamsHashV1("trueopen-test", 1, v1)
	require.NoError(t, err)
	hashV2, err := TaskParamsHashV1("trueopen-test", 1, v2)
	require.NoError(t, err)
	require.NotEqual(t, hashV1, hashV2)

	// Enabling isolated sessions requires non-empty funder types and positive admin reserve.
	v2Enabled := v2
	v2Enabled.IsolatedSession.IsolatedSessionEnabled = true
	require.ErrorContains(t, v2Enabled.Validate(), "isolated_session_funder_types")

	v2Enabled.IsolatedSession.IsolatedSessionFunderTypes = []SessionFunderKindV1{
		SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
	}
	require.ErrorContains(t, v2Enabled.Validate(), "isolated_session_admin_reserve")

	v2Enabled.IsolatedSession.IsolatedSessionAdminReserve = shared.NewAmount(50_000)
	require.NoError(t, v2Enabled.Validate())
	require.True(t, v2Enabled.IsolatedSession.HasFunderKind(SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT))
	require.False(t, v2Enabled.IsolatedSession.HasFunderKind(SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL))

	// Duplicate or unspecified funder types are rejected.
	v2Dup := v2Enabled
	v2Dup.IsolatedSession.IsolatedSessionFunderTypes = []SessionFunderKindV1{
		SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
		SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
	}
	require.ErrorContains(t, v2Dup.Validate(), "duplicate")

	v2Zero := v2Enabled
	v2Zero.IsolatedSession.IsolatedSessionFunderTypes = []SessionFunderKindV1{
		SessionFunderKindV1_SESSION_FUNDER_KIND_V1_UNSPECIFIED,
	}
	require.ErrorContains(t, v2Zero.Validate(), "unsupported")
}
