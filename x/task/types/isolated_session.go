package types

import (
	"bytes"
	"fmt"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/evm/crypto/ethsecp256k1"
	dcrsecp "github.com/decred/dcrd/dcrec/secp256k1/v4"

	shared "github.com/TrueOpen/node/x/shared/types"
)

const (
	// IsolatedSessionOwnerProofSchemaVersionV1 is the frozen schema_version
	// framed in TRUEOPEN_ISOLATED_SESSION_OWNER_PROOF_V1.
	IsolatedSessionOwnerProofSchemaVersionV1 = uint32(1)

	compressedSecp256k1PubKeySize = 33
)

// IsolatedSessionOwnerProofInput carries the canonical values bound by
// TRUEOPEN_ISOLATED_SESSION_OWNER_PROOF_V1.
type IsolatedSessionOwnerProofInput struct {
	ChainID        string
	OwnerPubkey    []byte
	OwnerAddress   []byte
	FunderKind     SessionFunderKindV1
	FunderAccount  []byte
	RefundKind     SessionRefundKindV1
	RefundTarget   []byte
	InitialBuilder []byte
	InitialDeposit uint64
	AdminReserve   uint64
	SessionKey     *SessionKeyGrantV1
}

// ParseIsolatedOwnerPubKey validates a 33-byte compressed secp256k1 public key
// and derives the canonical 20-byte Ethereum/Keccak account address.
func ParseIsolatedOwnerPubKey(raw []byte) (*ethsecp256k1.PubKey, sdk.AccAddress, error) {
	if len(raw) != compressedSecp256k1PubKeySize {
		return nil, nil, fmt.Errorf("owner_pubkey must be a %d-byte compressed secp256k1 public key", compressedSecp256k1PubKeySize)
	}
	if raw[0] != 0x02 && raw[0] != 0x03 {
		return nil, nil, fmt.Errorf("owner_pubkey must use compressed secp256k1 prefix 0x02 or 0x03")
	}
	if _, err := dcrsecp.ParsePubKey(raw); err != nil {
		return nil, nil, fmt.Errorf("owner_pubkey is not a valid secp256k1 curve point: %w", err)
	}
	pub := &ethsecp256k1.PubKey{Key: bytes.Clone(raw)}
	addr := sdk.AccAddress(bytes.Clone(pub.Address()))
	if len(addr) != shared.EVMAddressBytes || bytes.Equal(addr, make([]byte, shared.EVMAddressBytes)) {
		return nil, nil, fmt.Errorf("owner_pubkey derived an invalid account address")
	}
	return pub, addr, nil
}

// IsolatedSessionOwnerProofDigest computes the canonical 32-byte H_FIELDS_V1
// signing digest for TRUEOPEN_ISOLATED_SESSION_OWNER_PROOF_V1.
func IsolatedSessionOwnerProofDigest(in IsolatedSessionOwnerProofInput) ([32]byte, error) {
	if in.ChainID == "" {
		return [32]byte{}, fmt.Errorf("chain_id is required")
	}
	if len(in.OwnerPubkey) != compressedSecp256k1PubKeySize {
		return [32]byte{}, fmt.Errorf("owner_pubkey must be %d bytes", compressedSecp256k1PubKeySize)
	}
	if len(in.OwnerAddress) != shared.EVMAddressBytes {
		return [32]byte{}, fmt.Errorf("owner_address must be %d bytes", shared.EVMAddressBytes)
	}
	switch in.FunderKind {
	case SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT:
		if len(in.FunderAccount) != shared.EVMAddressBytes {
			return [32]byte{}, fmt.Errorf("funder_account must be %d bytes for ACCOUNT funder", shared.EVMAddressBytes)
		}
	case SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL:
		if len(in.FunderAccount) != 0 {
			return [32]byte{}, fmt.Errorf("funder_account must be empty for SHIELD_POOL funder")
		}
	default:
		return [32]byte{}, fmt.Errorf("unsupported funder_kind %d", in.FunderKind)
	}
	switch in.RefundKind {
	case SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT:
		if len(in.RefundTarget) != shared.EVMAddressBytes {
			return [32]byte{}, fmt.Errorf("refund_target must be %d bytes for ACCOUNT refund", shared.EVMAddressBytes)
		}
	case SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE:
		if len(in.RefundTarget) != Hash32Len {
			return [32]byte{}, fmt.Errorf("refund_target must be %d bytes for SHIELD_NOTE refund", Hash32Len)
		}
	default:
		return [32]byte{}, fmt.Errorf("unsupported refund_kind %d", in.RefundKind)
	}
	if len(in.InitialBuilder) != shared.EVMAddressBytes {
		return [32]byte{}, fmt.Errorf("initial_builder must be %d bytes", shared.EVMAddressBytes)
	}

	var (
		hasSessionKey  bool
		sessionKeyAddr []byte
		expiryHeight   uint64
		spendCap       uint64
	)
	if in.SessionKey != nil {
		hasSessionKey = true
		if len(in.SessionKey.SessionKey) != shared.EVMAddressBytes {
			return [32]byte{}, fmt.Errorf("session_key address must be %d bytes", shared.EVMAddressBytes)
		}
		parsedCap, err := shared.ParseAmount(in.SessionKey.SpendCap)
		if err != nil {
			return [32]byte{}, fmt.Errorf("session_key spend_cap: %w", err)
		}
		sessionKeyAddr = in.SessionKey.SessionKey
		expiryHeight = in.SessionKey.ExpiryHeight
		spendCap = parsedCap
	}

	digest, err := shared.NewCanonicalHashBuilderV1(shared.MustDomain(shared.DomainIsolatedSessionOwnerProofV1)).Raw(
		shared.Uint32BE(IsolatedSessionOwnerProofSchemaVersionV1),
		[]byte(in.ChainID),
		in.OwnerPubkey,
		in.OwnerAddress,
		shared.EnumBE(uint32(in.FunderKind)),
		in.FunderAccount,
		shared.EnumBE(uint32(in.RefundKind)),
		in.RefundTarget,
		in.InitialBuilder,
		shared.Uint64BE(in.InitialDeposit),
		shared.Uint64BE(in.AdminReserve),
		shared.BoolByte(hasSessionKey),
		sessionKeyAddr,
		shared.Uint64BE(expiryHeight),
		shared.Uint64BE(spendCap),
	).Sum()
	if err != nil {
		return [32]byte{}, err
	}
	var out [32]byte
	copy(out[:], digest)
	return out, nil
}

// VerifyIsolatedSessionOwnerProof checks the strict low-S 64-byte secp256k1
// signature from owner_pubkey over TRUEOPEN_ISOLATED_SESSION_OWNER_PROOF_V1.
func VerifyIsolatedSessionOwnerProof(pubKey *ethsecp256k1.PubKey, in IsolatedSessionOwnerProofInput, signature []byte) error {
	if pubKey == nil || len(pubKey.Key) != compressedSecp256k1PubKeySize {
		return fmt.Errorf("owner_pubkey is required")
	}
	digest, err := IsolatedSessionOwnerProofDigest(in)
	if err != nil {
		return err
	}
	return VerifyStrictSecp256k1Digest(&secp256k1.PubKey{Key: pubKey.Key}, digest[:], signature)
}

// ValidateStreamIsolatedFields checks that funder and refund_target on a
// StreamState are either both absent (public session) or both present and
// internally consistent (isolated session).
func ValidateStreamIsolatedFields(state StreamState) error {
	if state.XFunder == nil && state.XRefundTarget == nil {
		return nil
	}
	if state.XFunder == nil || state.XRefundTarget == nil {
		return fmt.Errorf("isolated session requires both funder and refund_target")
	}
	funder := state.GetFunder()
	refund := state.GetRefundTarget()
	if funder == nil || refund == nil {
		return fmt.Errorf("isolated session funder and refund_target must be non-nil")
	}

	switch funder.Kind {
	case SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT:
		funderBytes, err := CanonicalOperatorAddressBytes("session funder", funder.AccountAddress)
		if err != nil {
			return err
		}
		if funder.AccountAddress == state.OwnerUserAddress {
			return fmt.Errorf("isolated session funder must differ from owner")
		}
		if state.XSessionKey != nil && bytes.Equal(state.GetSessionKey(), funderBytes) {
			return fmt.Errorf("isolated session key must differ from funder_address")
		}
		if pending := state.GetPendingSessionKeyChange(); pending != nil && pending.Kind == SessionKeyChangeKindV1_SESSION_KEY_CHANGE_KIND_V1_SET {
			if grant := pending.GetGrant(); grant != nil && bytes.Equal(grant.SessionKey, funderBytes) {
				return fmt.Errorf("pending isolated session key must differ from funder_address")
			}
		}
	case SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL:
		if funder.AccountAddress != "" {
			return fmt.Errorf("SHIELD_POOL funder must not carry account_address")
		}
	default:
		return fmt.Errorf("invalid isolated session funder kind %d", funder.Kind)
	}

	switch refund.Kind {
	case SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT:
		branch, ok := refund.Destination.(*SessionRefundTargetV1_AccountAddress)
		if !ok || branch == nil {
			return fmt.Errorf("ACCOUNT refund_target must select account_address")
		}
		if _, err := CanonicalOperatorAddressBytes("session refund_target", branch.AccountAddress); err != nil {
			return err
		}
		if branch.AccountAddress == state.OwnerUserAddress {
			return fmt.Errorf("isolated session refund_target must differ from owner")
		}
	case SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE:
		branch, ok := refund.Destination.(*SessionRefundTargetV1_NoteCommitment)
		if !ok || branch == nil || len(branch.NoteCommitment) != Hash32Len {
			return fmt.Errorf("SHIELD_NOTE refund_target must select 32-byte note_commitment")
		}
	default:
		return fmt.Errorf("invalid isolated session refund kind %d", refund.Kind)
	}

	if funder.Kind == SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT {
		if refund.Kind != SessionRefundKindV1_SESSION_REFUND_KIND_V1_ACCOUNT || refund.GetAccountAddress() != funder.AccountAddress {
			return fmt.Errorf("ACCOUNT-funded isolated session must refund to its funder_address")
		}
	}
	if funder.Kind == SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL {
		if refund.Kind != SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE {
			return fmt.Errorf("SHIELD_POOL-funded isolated session must use SHIELD_NOTE refund_target")
		}
	}
	return nil
}
