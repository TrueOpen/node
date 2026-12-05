package types

import (
	"bytes"
	"testing"

	sdkcodec "github.com/cosmos/cosmos-sdk/codec"
	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

func TestSessionRefundTargetAminoRoundTrip(t *testing.T) {
	cdc := sdkcodec.NewLegacyAmino()
	RegisterLegacyAminoCodec(cdc)

	t.Run("account_refund", func(t *testing.T) {
		msg := &MsgCreateIsolatedSession{
			FunderAddress:       "trueopen142424242424242424242424242424242ln2dvw",
			OwnerPubkey:         bytes.Repeat([]byte{0x02}, 33),
			OwnerProofSignature: bytes.Repeat([]byte{0x11}, 64),
			RefundTarget: SessionRefundTargetV1{
				Kind:        SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
				Destination: &SessionRefundTargetV1_AccountAddress{AccountAddress: "trueopen142424242424242424242424242424242ln2dvw"},
			},
			InitialDeposit: shared.NewAmount(1_000_000),
			AdminReserve:   shared.NewAmount(50_000),
			InitialBuilder: "trueopen142424242424242424242424242424242ln2dvw",
		}
		raw, err := cdc.MarshalJSON(msg)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"trueopen/x/task/MsgCreateIsolatedSession"`)
		require.Contains(t, string(raw), `"account_address":"trueopen142424242424242424242424242424242ln2dvw"`)
		require.NotContains(t, string(raw), "note_commitment")

		var decoded MsgCreateIsolatedSession
		require.NoError(t, cdc.UnmarshalJSON(raw, &decoded))
		require.Equal(t, msg.RefundTarget.Kind, decoded.RefundTarget.Kind)
		require.Equal(t, msg.RefundTarget.GetAccountAddress(), decoded.RefundTarget.GetAccountAddress())
	})

	t.Run("shield_note_refund", func(t *testing.T) {
		commitment := bytes.Repeat([]byte{0xcc}, 32)
		target := SessionRefundTargetV1{
			Kind:        SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE,
			Destination: &SessionRefundTargetV1_NoteCommitment{NoteCommitment: commitment},
		}
		raw, err := cdc.MarshalJSON(target)
		require.NoError(t, err)
		require.Contains(t, string(raw), "note_commitment")
		require.NotContains(t, string(raw), "account_address")

		var decoded SessionRefundTargetV1
		require.NoError(t, cdc.UnmarshalJSON(raw, &decoded))
		require.Equal(t, SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE, decoded.Kind)
		require.Equal(t, commitment, decoded.GetNoteCommitment())
	})

	t.Run("rejects_mismatched_kind_or_missing_destination", func(t *testing.T) {
		_, err := (SessionRefundTargetV1{
			Kind: SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT,
		}).MarshalAmino()
		require.Error(t, err)

		_, err = (SessionRefundTargetV1{
			Kind:        SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE,
			Destination: &SessionRefundTargetV1_AccountAddress{AccountAddress: "trueopen142424242424242424242424242424242ln2dvw"},
		}).MarshalAmino()
		require.Error(t, err)
	})
}
