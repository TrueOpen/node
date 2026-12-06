package types

import (
	"bytes"
	"fmt"
)

// SessionRefundTargetAmino is the flat Amino/Web3 JSON view of
// SessionRefundTargetV1's destination oneof.
type SessionRefundTargetAmino struct {
	Kind           SessionRefundKindV1 `json:"kind"`
	AccountAddress string              `json:"account_address,omitempty"`
	NoteCommitment []byte              `json:"note_commitment,omitempty"`
}

// MarshalAmino projects the destination oneof to a flat JSON struct without
// exposing Go interface wrapper types to Amino or Web3 EIP-712 signing.
func (m SessionRefundTargetV1) MarshalAmino() (SessionRefundTargetAmino, error) {
	view := SessionRefundTargetAmino{Kind: m.Kind}
	switch dst := m.Destination.(type) {
	case *SessionRefundTargetV1_AccountAddress:
		if dst == nil || dst.AccountAddress == "" {
			return view, fmt.Errorf("refund target account_address is required")
		}
		if m.Kind != SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT {
			return view, fmt.Errorf("refund target account_address requires ACCOUNT kind")
		}
		view.AccountAddress = dst.AccountAddress
	case *SessionRefundTargetV1_NoteCommitment:
		if dst == nil || len(dst.NoteCommitment) == 0 {
			return view, fmt.Errorf("refund target note_commitment is required")
		}
		if m.Kind != SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE {
			return view, fmt.Errorf("refund target note_commitment requires SHIELD_NOTE kind")
		}
		view.NoteCommitment = bytes.Clone(dst.NoteCommitment)
	default:
		return view, fmt.Errorf("refund target requires exactly one destination")
	}
	return view, nil
}

// UnmarshalAmino restores the destination oneof and rejects absent or ambiguous values.
func (m *SessionRefundTargetV1) UnmarshalAmino(view SessionRefundTargetAmino) error {
	hasAccount := view.AccountAddress != ""
	hasNote := len(view.NoteCommitment) != 0
	if hasAccount == hasNote {
		return fmt.Errorf("refund target requires exactly one destination")
	}
	m.Kind = view.Kind
	if hasAccount {
		if view.Kind != SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT {
			return fmt.Errorf("refund target account_address requires ACCOUNT kind")
		}
		m.Destination = &SessionRefundTargetV1_AccountAddress{AccountAddress: view.AccountAddress}
	} else {
		if view.Kind != SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE {
			return fmt.Errorf("refund target note_commitment requires SHIELD_NOTE kind")
		}
		m.Destination = &SessionRefundTargetV1_NoteCommitment{NoteCommitment: bytes.Clone(view.NoteCommitment)}
	}
	return nil
}
