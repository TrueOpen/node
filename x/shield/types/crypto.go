package types

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/big"
	"sync"

	"github.com/consensys/gnark-crypto/ecc"
	"github.com/consensys/gnark-crypto/ecc/bn254"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	"github.com/iden3/go-iden3-crypto/poseidon"

	shared "github.com/TrueOpen/node/x/shared/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

const (
	// Domain constants for two-stage note commitments and unique nullifiers.
	DomainSpendPK      = uint64(1)
	DomainNullifierKey = uint64(2)
	DomainNoteSecret   = uint64(3)
	DomainNullifier    = uint64(4)

	// ProofSize is A (32B compressed G1) || B (64B compressed G2) || C (32B compressed G1).
	ProofSize = 128

	// FieldSize is the canonical 32-byte big-endian BN254 Fr scalar width.
	FieldSize = 32

	// ShieldBindingSchemaVersionV1 is the schema_version carried in all binding domains.
	ShieldBindingSchemaVersionV1 = uint32(1)

	compressionMask     = 0b11 << 6
	compressedSmallest  = 0b10 << 6
	compressedLargest   = 0b11 << 6
	g1Compressed        = bn254.SizeOfG1AffineCompressed
	g2Compressed        = bn254.SizeOfG2AffineCompressed
	g1Raw               = bn254.SizeOfG1AffineUncompressed
	g2Raw               = bn254.SizeOfG2AffineUncompressed
	vkFixedPrefixLength = g1Raw + 3*g2Raw + 4
	maxVKICCount        = 1024
)

var (
	zeroHashesOnce sync.Once
	zeroHashesVal  [MerkleTreeDepth + 1][FieldSize]byte
)

// ZeroHashes returns the depth-32 empty subtree hashes where zero[0] = 0 and
// zero[d+1] = Poseidon2(zero[d], zero[d]).
func ZeroHashes() [MerkleTreeDepth + 1][FieldSize]byte {
	zeroHashesOnce.Do(func() {
		// zeroHashesVal[0] is already 32 zero bytes (Fr(0)).
		for d := uint32(0); d < MerkleTreeDepth; d++ {
			next, err := Poseidon2Bytes(zeroHashesVal[d][:], zeroHashesVal[d][:])
			if err != nil {
				panic(fmt.Sprintf("shield zero hash level %d: %v", d+1, err))
			}
			copy(zeroHashesVal[d+1][:], next)
		}
	})
	return zeroHashesVal
}

// IsZero32 reports whether b is exactly 32 zero bytes.
func IsZero32(b []byte) bool {
	if len(b) != FieldSize {
		return false
	}
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// ValidateCanonicalFrBytes checks that b is a canonical 32-byte big-endian BN254 Fr scalar (< r).
func ValidateCanonicalFrBytes(b []byte) (fr.Element, error) {
	var el fr.Element
	if len(b) != FieldSize {
		return el, ErrInvalidFieldElement.Wrapf("field element must be %d bytes, got %d", FieldSize, len(b))
	}
	if err := el.SetBytesCanonical(b); err != nil {
		return el, ErrInvalidFieldElement.Wrapf("scalar is not strictly below BN254 Fr modulus: %v", err)
	}
	return el, nil
}

// Uint64ToFrBytes encodes a uint64 as a 32-byte big-endian canonical BN254 Fr scalar.
func Uint64ToFrBytes(v uint64) []byte {
	var out [FieldSize]byte
	binary.BigEndian.PutUint64(out[FieldSize-8:], v)
	return out[:]
}

// Uint64ToFr encodes a uint64 as a BN254 fr.Element.
func Uint64ToFr(v uint64) fr.Element {
	var el fr.Element
	el.SetUint64(v)
	return el
}

// AddressToFr zero-pads a canonical 20-byte Cosmos/EVM account address on the left
// to 32 big-endian bytes (< 2^160 < r).
func AddressToFr(addr []byte) ([]byte, error) {
	if len(addr) != 20 {
		return nil, ErrInvalidAddress.Wrapf("canonical address must be 20 bytes, got %d", len(addr))
	}
	var out [FieldSize]byte
	copy(out[FieldSize-20:], addr)
	return out[:], nil
}

// Bytes32ToFr253 projects a 32-byte SHA-256 digest into BN254 Fr without modular bias
// by clearing the top 3 bits of byte 0 (out[0] = digest[0] & 0x1f).
func Bytes32ToFr253(digest []byte) ([]byte, error) {
	if len(digest) != FieldSize {
		return nil, ErrInvalidFieldElement.Wrapf("digest must be %d bytes, got %d", FieldSize, len(digest))
	}
	out := make([]byte, FieldSize)
	copy(out, digest)
	out[0] &= 0x1f
	return out, nil
}

func frBytesToBigInt(b []byte) (*big.Int, error) {
	if _, err := ValidateCanonicalFrBytes(b); err != nil {
		return nil, err
	}
	return new(big.Int).SetBytes(b), nil
}

func bigIntToCanonicalFrBytes(v *big.Int) ([]byte, error) {
	if v == nil || v.Sign() < 0 || v.Cmp(fr.Modulus()) >= 0 {
		return nil, ErrInvalidFieldElement.Wrap("poseidon output outside BN254 Fr")
	}
	var out [FieldSize]byte
	v.FillBytes(out[:])
	return out[:], nil
}

// PoseidonHashBytes computes Circomlib-compatible Poseidon over canonical 32-byte BN254 Fr inputs.
func PoseidonHashBytes(inputs ...[]byte) ([]byte, error) {
	bigInputs := make([]*big.Int, len(inputs))
	for i, raw := range inputs {
		v, err := frBytesToBigInt(raw)
		if err != nil {
			return nil, fmt.Errorf("poseidon input %d: %w", i, err)
		}
		bigInputs[i] = v
	}
	res, err := poseidon.Hash(bigInputs)
	if err != nil {
		return nil, err
	}
	return bigIntToCanonicalFrBytes(res)
}

// Poseidon2Bytes hashes two canonical 32-byte BN254 Fr elements.
func Poseidon2Bytes(a, b []byte) ([]byte, error) {
	return PoseidonHashBytes(a, b)
}

// Poseidon3Bytes hashes three canonical 32-byte BN254 Fr elements.
func Poseidon3Bytes(a, b, c []byte) ([]byte, error) {
	return PoseidonHashBytes(a, b, c)
}

// Poseidon4Bytes hashes four canonical 32-byte BN254 Fr elements.
func Poseidon4Bytes(a, b, c, d []byte) ([]byte, error) {
	return PoseidonHashBytes(a, b, c, d)
}

// DeriveSpendPK computes pk = Poseidon2(DOMAIN_SPEND_PK, sk).
func DeriveSpendPK(sk []byte) ([]byte, error) {
	return Poseidon2Bytes(Uint64ToFrBytes(DomainSpendPK), sk)
}

// DeriveNullifierKey computes nk = Poseidon2(DOMAIN_NULLIFIER_KEY, sk).
func DeriveNullifierKey(sk []byte) ([]byte, error) {
	return Poseidon2Bytes(Uint64ToFrBytes(DomainNullifierKey), sk)
}

// DeriveNoteSecret computes note_secret = Poseidon3(DOMAIN_NOTE_SECRET, pk, rho).
func DeriveNoteSecret(pk, rho []byte) ([]byte, error) {
	return Poseidon3Bytes(Uint64ToFrBytes(DomainNoteSecret), pk, rho)
}

// DeriveOwnerBinding computes owner_binding = Poseidon2(deposit_addr_fr, note_secret).
func DeriveOwnerBinding(depositAddr20, noteSecret []byte) ([]byte, error) {
	addrFr, err := AddressToFr(depositAddr20)
	if err != nil {
		return nil, err
	}
	return Poseidon2Bytes(addrFr, noteSecret)
}

// DeriveNoteCommitment computes note_commitment = Poseidon3(amount, owner_binding, salt).
func DeriveNoteCommitment(amount uint64, ownerBinding, salt []byte) ([]byte, error) {
	if len(salt) == 0 {
		salt = make([]byte, FieldSize)
	}
	return Poseidon3Bytes(Uint64ToFrBytes(amount), ownerBinding, salt)
}

// DeriveNullifier computes nullifier = Poseidon4(DOMAIN_NULLIFIER, nk, rho, leaf_index).
func DeriveNullifier(nk, rho []byte, leafIndex uint64) ([]byte, error) {
	return Poseidon4Bytes(Uint64ToFrBytes(DomainNullifier), nk, rho, Uint64ToFrBytes(leafIndex))
}

// ShieldCreateSessionBindingInput holds the canonical inputs for TRUEOPEN_SHIELD_CREATE_SESSION_BINDING_V1.
type ShieldCreateSessionBindingInput struct {
	ChainID             string
	CircuitVersion      uint32
	RelayerAddress      []byte // 20 bytes
	OwnerPubkey         []byte // 33 bytes
	InitialBuilder      []byte // 20 bytes
	SessionKey          *tasktypes.SessionKeyGrantV1
	RefundOwnerBinding  []byte // 32 bytes
	InitialDeposit      uint64
	AdminReserve        uint64
	RelayFee            uint64
	ChangeCommitment    []byte // 32 bytes
	ChangeEncryptedMemo []byte
	RefundEncryptedMemo []byte
}

// ShieldCreateSessionBindingV1 computes the digest and 253-bit Fr binding scalar
// for MsgCreateShieldedSession.
func ShieldCreateSessionBindingV1(in ShieldCreateSessionBindingInput) (digest []byte, fr253 []byte, err error) {
	if len(in.RelayerAddress) != 20 {
		return nil, nil, ErrInvalidAddress.Wrap("relayer_address must be 20 bytes")
	}
	if len(in.OwnerPubkey) != 33 {
		return nil, nil, ErrInvalidAddress.Wrap("owner_pubkey must be 33 bytes")
	}
	if len(in.InitialBuilder) != 20 {
		return nil, nil, ErrInvalidAddress.Wrap("initial_builder must be 20 bytes")
	}
	if len(in.RefundOwnerBinding) != FieldSize || len(in.ChangeCommitment) != FieldSize {
		return nil, nil, ErrInvalidFieldElement.Wrap("refund_owner_binding and change_commitment must be 32 bytes")
	}
	var (
		hasSessionKey bool
		skAddr        []byte
		skExpiry      uint64
		skSpendCap    uint64
	)
	if in.SessionKey != nil {
		if len(in.SessionKey.SessionKey) != 20 {
			return nil, nil, ErrInvalidAddress.Wrap("session_key address must be 20 bytes")
		}
		capVal, parseErr := shared.ParseAmount(in.SessionKey.SpendCap)
		if parseErr != nil {
			return nil, nil, ErrInvalidAmount.Wrapf("session_key spend_cap: %v", parseErr)
		}
		hasSessionKey = true
		skAddr = in.SessionKey.SessionKey
		skExpiry = in.SessionKey.ExpiryHeight
		skSpendCap = capVal
	}
	digest, err = shared.NewCanonicalHashBuilderV1(shared.MustDomain(shared.DomainShieldCreateSessionBindingV1)).Raw(
		shared.Uint32BE(ShieldBindingSchemaVersionV1),
		[]byte(in.ChainID),
		shared.Uint32BE(in.CircuitVersion),
		in.RelayerAddress,
		in.OwnerPubkey,
		in.InitialBuilder,
		shared.BoolByte(hasSessionKey),
		skAddr,
		shared.Uint64BE(skExpiry),
		shared.Uint64BE(skSpendCap),
		in.RefundOwnerBinding,
		shared.Uint64BE(in.InitialDeposit),
		shared.Uint64BE(in.AdminReserve),
		shared.Uint64BE(in.RelayFee),
		in.ChangeCommitment,
		in.ChangeEncryptedMemo,
		in.RefundEncryptedMemo,
	).Sum()
	if err != nil {
		return nil, nil, err
	}
	fr253, err = Bytes32ToFr253(digest)
	return digest, fr253, err
}

// ShieldDepositSessionBindingInput holds the canonical inputs for TRUEOPEN_SHIELD_DEPOSIT_SESSION_BINDING_V1.
type ShieldDepositSessionBindingInput struct {
	ChainID             string
	CircuitVersion      uint32
	RelayerAddress      []byte // 20 bytes
	SessionID           []byte // 32 bytes
	RefundOwnerBinding  []byte // 32 bytes
	DepositAmount       uint64
	RelayFee            uint64
	ChangeCommitment    []byte // 32 bytes
	ChangeEncryptedMemo []byte
}

// ShieldDepositSessionBindingV1 computes the digest and 253-bit Fr binding scalar
// for MsgDepositShieldedSession.
func ShieldDepositSessionBindingV1(in ShieldDepositSessionBindingInput) (digest []byte, fr253 []byte, err error) {
	if len(in.RelayerAddress) != 20 {
		return nil, nil, ErrInvalidAddress.Wrap("relayer_address must be 20 bytes")
	}
	if len(in.SessionID) != FieldSize || len(in.RefundOwnerBinding) != FieldSize || len(in.ChangeCommitment) != FieldSize {
		return nil, nil, ErrInvalidFieldElement.Wrap("session_id, refund_owner_binding, and change_commitment must be 32 bytes")
	}
	digest, err = shared.NewCanonicalHashBuilderV1(shared.MustDomain(shared.DomainShieldDepositSessionBindingV1)).Raw(
		shared.Uint32BE(ShieldBindingSchemaVersionV1),
		[]byte(in.ChainID),
		shared.Uint32BE(in.CircuitVersion),
		in.RelayerAddress,
		in.SessionID,
		in.RefundOwnerBinding,
		shared.Uint64BE(in.DepositAmount),
		shared.Uint64BE(in.RelayFee),
		in.ChangeCommitment,
		in.ChangeEncryptedMemo,
	).Sum()
	if err != nil {
		return nil, nil, err
	}
	fr253, err = Bytes32ToFr253(digest)
	return digest, fr253, err
}

// ShieldMergeSplitBindingInput holds the canonical inputs for TRUEOPEN_SHIELD_MERGE_SPLIT_BINDING_V1.
type ShieldMergeSplitBindingInput struct {
	ChainID           string
	CircuitVersion    uint32
	RelayerAddress    []byte // 20 bytes
	OutputCommitments [][]byte
	RelayFee          uint64
	EncryptedMemos    [][]byte
}

// ShieldMergeSplitBindingV1 computes the digest and 253-bit Fr binding scalar
// for MsgMergeSplitShield.
func ShieldMergeSplitBindingV1(in ShieldMergeSplitBindingInput) (digest []byte, fr253 []byte, err error) {
	if len(in.RelayerAddress) != 20 {
		return nil, nil, ErrInvalidAddress.Wrap("relayer_address must be 20 bytes")
	}
	if len(in.EncryptedMemos) != 0 && len(in.EncryptedMemos) != len(in.OutputCommitments) {
		return nil, nil, ErrInvalidMemo.Wrap("encrypted_memos must be empty or match output_commitments length")
	}
	cmFields := make([]shared.CanonicalFieldV1, len(in.OutputCommitments))
	for i, cm := range in.OutputCommitments {
		if len(cm) != FieldSize {
			return nil, nil, ErrInvalidFieldElement.Wrapf("output_commitments[%d] must be 32 bytes", i)
		}
		cmFields[i] = shared.RawCanonicalFieldV1(cm)
	}
	memoFields := make([]shared.CanonicalFieldV1, len(in.EncryptedMemos))
	for i, memo := range in.EncryptedMemos {
		memoFields[i] = shared.RawCanonicalFieldV1(memo)
	}

	digest, err = shared.NewCanonicalHashBuilderV1(shared.MustDomain(shared.DomainShieldMergeSplitBindingV1)).
		Raw(
			shared.Uint32BE(ShieldBindingSchemaVersionV1),
			[]byte(in.ChainID),
			shared.Uint32BE(in.CircuitVersion),
			in.RelayerAddress,
		).
		Nested(shared.CanonicalRepeatedFieldsV1(cmFields)).
		Raw(shared.Uint64BE(in.RelayFee)).
		Nested(shared.CanonicalRepeatedFieldsV1(memoFields)).
		Sum()
	if err != nil {
		return nil, nil, err
	}
	fr253, err = Bytes32ToFr253(digest)
	return digest, fr253, err
}

// ShieldWithdrawBindingInput holds the canonical inputs for TRUEOPEN_SHIELD_WITHDRAW_BINDING_V1.
type ShieldWithdrawBindingInput struct {
	ChainID             string
	CircuitVersion      uint32
	SignerAddress       []byte // 20 bytes
	RecipientAddress    []byte // 20 bytes
	WithdrawAmount      uint64
	RelayFee            uint64
	ChangeCommitment    []byte // 32 bytes
	ChangeEncryptedMemo []byte
}

// ShieldWithdrawBindingV1 computes the digest and 253-bit Fr binding scalar
// for MsgWithdrawShield.
func ShieldWithdrawBindingV1(in ShieldWithdrawBindingInput) (digest []byte, fr253 []byte, err error) {
	if len(in.SignerAddress) != 20 || len(in.RecipientAddress) != 20 {
		return nil, nil, ErrInvalidAddress.Wrap("signer_address and recipient_address must be 20 bytes")
	}
	if len(in.ChangeCommitment) != FieldSize {
		return nil, nil, ErrInvalidFieldElement.Wrap("change_commitment must be 32 bytes")
	}
	digest, err = shared.NewCanonicalHashBuilderV1(shared.MustDomain(shared.DomainShieldWithdrawBindingV1)).Raw(
		shared.Uint32BE(ShieldBindingSchemaVersionV1),
		[]byte(in.ChainID),
		shared.Uint32BE(in.CircuitVersion),
		in.SignerAddress,
		in.RecipientAddress,
		shared.Uint64BE(in.WithdrawAmount),
		shared.Uint64BE(in.RelayFee),
		in.ChangeCommitment,
		in.ChangeEncryptedMemo,
	).Sum()
	if err != nil {
		return nil, nil, err
	}
	fr253, err = Bytes32ToFr253(digest)
	return digest, fr253, err
}

// ShieldRefundSaltV1 derives the per-payout refund note salt from
// TRUEOPEN_SHIELD_REFUND_SALT_V1 over (chain_id, session_id, payout_seq >= 1).
func ShieldRefundSaltV1(chainID string, sessionID []byte, payoutSeq uint64) (digest []byte, fr253 []byte, err error) {
	if len(sessionID) != FieldSize {
		return nil, nil, ErrInvalidSession.Wrap("session_id must be 32 bytes")
	}
	if payoutSeq == 0 {
		return nil, nil, ErrInvalidSession.Wrap("payout_seq must be >= 1")
	}
	digest, err = shared.NewCanonicalHashBuilderV1(shared.MustDomain(shared.DomainShieldRefundSaltV1)).Raw(
		[]byte(chainID),
		sessionID,
		shared.Uint64BE(payoutSeq),
	).Sum()
	if err != nil {
		return nil, nil, err
	}
	fr253, err = Bytes32ToFr253(digest)
	return digest, fr253, err
}

// Proof is a decoded BN254 Groth16 proof.
type Proof struct {
	A bn254.G1Affine
	B bn254.G2Affine
	C bn254.G1Affine
}

// VerifyingKey is a BN254 Groth16 verifying key with optional precomputed pairing data.
type VerifyingKey struct {
	Alpha bn254.G1Affine
	Beta  bn254.G2Affine
	Gamma bn254.G2Affine
	Delta bn254.G2Affine
	IC    []bn254.G1Affine

	precomputed bool
	alphaBeta   bn254.GT
	gammaNeg    bn254.G2Affine
	deltaNeg    bn254.G2Affine
}

func compressedFlagOK(b byte) bool {
	flag := b & compressionMask
	return flag == compressedSmallest || flag == compressedLargest
}

func decodeCompressedG1(buf []byte) (bn254.G1Affine, error) {
	var p bn254.G1Affine
	if len(buf) != g1Compressed || !compressedFlagOK(buf[0]) {
		return p, ErrInvalidProof.Wrap("non-canonical compressed G1 point header")
	}
	if _, err := p.SetBytes(buf); err != nil {
		return p, ErrInvalidProof.Wrapf("invalid compressed G1 point: %v", err)
	}
	if p.IsInfinity() || !p.IsOnCurve() {
		return p, ErrInvalidProof.Wrap("G1 point is infinity or off curve")
	}
	return p, nil
}

func decodeCompressedG2(buf []byte) (bn254.G2Affine, error) {
	var p bn254.G2Affine
	if len(buf) != g2Compressed || !compressedFlagOK(buf[0]) {
		return p, ErrInvalidProof.Wrap("non-canonical compressed G2 point header")
	}
	if _, err := p.SetBytes(buf); err != nil {
		return p, ErrInvalidProof.Wrapf("invalid compressed G2 point: %v", err)
	}
	if p.IsInfinity() || !p.IsOnCurve() || !p.IsInSubGroup() {
		return p, ErrInvalidProof.Wrap("G2 point is infinity, off curve, or outside prime-order subgroup")
	}
	return p, nil
}

// DecodeProof decodes and validates a 128-byte compressed BN254 Groth16 proof.
func DecodeProof(buf []byte) (Proof, error) {
	var proof Proof
	if len(buf) != ProofSize {
		return proof, ErrInvalidProof.Wrapf("proof must be %d bytes, got %d", ProofSize, len(buf))
	}
	var err error
	if proof.A, err = decodeCompressedG1(buf[:g1Compressed]); err != nil {
		return proof, fmt.Errorf("A: %w", err)
	}
	if proof.B, err = decodeCompressedG2(buf[g1Compressed : g1Compressed+g2Compressed]); err != nil {
		return proof, fmt.Errorf("B: %w", err)
	}
	if proof.C, err = decodeCompressedG1(buf[g1Compressed+g2Compressed:]); err != nil {
		return proof, fmt.Errorf("C: %w", err)
	}
	return proof, nil
}

// EncodeProof encodes a BN254 Groth16 proof into canonical 128-byte compressed form.
func EncodeProof(proof Proof) []byte {
	out := make([]byte, 0, ProofSize)
	a, b, c := proof.A.Bytes(), proof.B.Bytes(), proof.C.Bytes()
	out = append(out, a[:]...)
	out = append(out, b[:]...)
	return append(out, c[:]...)
}

// MarshalVK encodes a Groth16 verifying key as:
// Alpha (64B) || Beta (128B) || Gamma (128B) || Delta (128B) || u32_be(len(IC)) || IC[0..n-1] (64B each).
func MarshalVK(vk *VerifyingKey) []byte {
	out := make([]byte, 0, vkFixedPrefixLength+len(vk.IC)*g1Raw)
	a, b, g, d := vk.Alpha.RawBytes(), vk.Beta.RawBytes(), vk.Gamma.RawBytes(), vk.Delta.RawBytes()
	out = append(out, a[:]...)
	out = append(out, b[:]...)
	out = append(out, g[:]...)
	out = append(out, d[:]...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(vk.IC)))
	for i := range vk.IC {
		p := vk.IC[i].RawBytes()
		out = append(out, p[:]...)
	}
	return out
}

// UnmarshalVK decodes and strictly validates a BN254 Groth16 verifying key.
// Every point (Alpha, Beta, Gamma, Delta, and every IC[i]) must be canonical
// uncompressed, on curve, in the prime-order subgroup, and non-infinity, with no
// trailing bytes.
func UnmarshalVK(buf []byte) (*VerifyingKey, error) {
	if len(buf) < vkFixedPrefixLength {
		return nil, ErrInvalidVerifyingKey.Wrap("verifying key truncated")
	}
	vk := new(VerifyingKey)
	offset := 0
	if buf[offset]&compressionMask != 0 {
		return nil, ErrInvalidVerifyingKey.Wrap("alpha must be uncompressed")
	}
	if n, err := vk.Alpha.SetBytes(buf[offset : offset+g1Raw]); err != nil || n != g1Raw {
		return nil, ErrInvalidVerifyingKey.Wrapf("alpha: %v", err)
	}
	if !vk.Alpha.IsOnCurve() || vk.Alpha.IsInfinity() {
		return nil, ErrInvalidVerifyingKey.Wrap("alpha is infinity or off curve")
	}
	offset += g1Raw
	for idx, dst := range []*bn254.G2Affine{&vk.Beta, &vk.Gamma, &vk.Delta} {
		if buf[offset]&compressionMask != 0 {
			return nil, ErrInvalidVerifyingKey.Wrapf("G2[%d] must be uncompressed", idx)
		}
		if n, err := dst.SetBytes(buf[offset : offset+g2Raw]); err != nil || n != g2Raw {
			return nil, ErrInvalidVerifyingKey.Wrapf("G2[%d]: %v", idx, err)
		}
		if !dst.IsOnCurve() || !dst.IsInSubGroup() || dst.IsInfinity() {
			return nil, ErrInvalidVerifyingKey.Wrapf("G2[%d] is infinity, off curve, or outside subgroup", idx)
		}
		offset += g2Raw
	}
	countU32 := binary.BigEndian.Uint32(buf[offset : offset+4])
	offset += 4
	if countU32 == 0 || countU32 > maxVKICCount || len(buf) != offset+int(countU32)*g1Raw {
		return nil, ErrInvalidVerifyingKey.Wrapf("invalid IC count %d for total length %d", countU32, len(buf))
	}
	count := int(countU32)
	vk.IC = make([]bn254.G1Affine, count)
	for i := range vk.IC {
		if buf[offset]&compressionMask != 0 {
			return nil, ErrInvalidVerifyingKey.Wrapf("IC[%d] must be uncompressed", i)
		}
		if n, err := vk.IC[i].SetBytes(buf[offset : offset+g1Raw]); err != nil || n != g1Raw {
			return nil, ErrInvalidVerifyingKey.Wrapf("IC[%d]: %v", i, err)
		}
		if !vk.IC[i].IsOnCurve() || vk.IC[i].IsInfinity() {
			return nil, ErrInvalidVerifyingKey.Wrapf("IC[%d] is infinity or off curve", i)
		}
		offset += g1Raw
	}
	return vk, nil
}

// Precompute caches e(alpha, beta), -gamma, and -delta for faster verification.
func (vk *VerifyingKey) Precompute() error {
	alphaBeta, err := bn254.Pair([]bn254.G1Affine{vk.Alpha}, []bn254.G2Affine{vk.Beta})
	if err != nil {
		return err
	}
	vk.alphaBeta = alphaBeta
	vk.gammaNeg.Neg(&vk.Gamma)
	vk.deltaNeg.Neg(&vk.Delta)
	vk.precomputed = true
	return nil
}

func (vk *VerifyingKey) publicInputPoint(inputs []fr.Element) (bn254.G1Affine, error) {
	var sum bn254.G1Affine
	if len(inputs)+1 != len(vk.IC) {
		return sum, ErrInvalidProof.Wrapf("expected %d public inputs, got %d", len(vk.IC)-1, len(inputs))
	}
	if _, err := sum.MultiExp(vk.IC[1:], inputs, ecc.MultiExpConfig{NbTasks: 1}); err != nil {
		return sum, err
	}
	sum.Add(&sum, &vk.IC[0])
	return sum, nil
}

// VerifyGroth16 checks e(A, B) == e(alpha, beta) * e(vk_x, gamma) * e(C, delta).
func VerifyGroth16(vk *VerifyingKey, proof Proof, inputs []fr.Element) error {
	vkX, err := vk.publicInputPoint(inputs)
	if err != nil {
		return err
	}
	if vk.precomputed {
		result, err := bn254.Pair(
			[]bn254.G1Affine{proof.A, vkX, proof.C},
			[]bn254.G2Affine{proof.B, vk.gammaNeg, vk.deltaNeg},
		)
		if err != nil {
			return ErrInvalidProof.Wrap(err.Error())
		}
		if !result.Equal(&vk.alphaBeta) {
			return ErrInvalidProof.Wrap("Groth16 pairing check failed")
		}
		return nil
	}
	var negA bn254.G1Affine
	negA.Neg(&proof.A)
	ok, err := bn254.PairingCheck(
		[]bn254.G1Affine{negA, vk.Alpha, vkX, proof.C},
		[]bn254.G2Affine{proof.B, vk.Beta, vk.Gamma, vk.Delta},
	)
	if err != nil {
		return ErrInvalidProof.Wrap(err.Error())
	}
	if !ok {
		return ErrInvalidProof.Wrap("Groth16 pairing check failed")
	}
	return nil
}

// ExpectedPublicInputCount returns the expected public input arity for a circuit kind.
func ExpectedPublicInputCount(kind ShieldCircuitKindV1, inputCount, outputCount uint32) (uint32, error) {
	if inputCount == 0 || inputCount > maxVKICCount {
		return 0, ErrInvalidCircuit.Wrapf("input_count %d out of range [1,%d]", inputCount, maxVKICCount)
	}
	var expected uint64
	switch kind {
	case ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_CREATE_SESSION:
		if outputCount != 1 {
			return 0, ErrInvalidCircuit.Wrap("CREATE_SESSION circuit output_count must be 1")
		}
		expected = uint64(inputCount) + 7
	case ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_DEPOSIT_SESSION:
		if outputCount != 1 {
			return 0, ErrInvalidCircuit.Wrap("DEPOSIT_SESSION circuit output_count must be 1")
		}
		expected = uint64(inputCount) + 6
	case ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_MERGE_SPLIT:
		if outputCount == 0 || outputCount > maxVKICCount {
			return 0, ErrInvalidCircuit.Wrapf("MERGE_SPLIT circuit output_count %d out of range [1,%d]", outputCount, maxVKICCount)
		}
		expected = uint64(inputCount) + uint64(outputCount) + 3
	case ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW:
		if outputCount != 1 {
			return 0, ErrInvalidCircuit.Wrap("WITHDRAW circuit output_count must be 1")
		}
		expected = uint64(inputCount) + 6
	case ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT:
		if inputCount != 2 || outputCount != 2 {
			return 0, ErrInvalidCircuit.Wrap("UNIVERSAL_JOIN_SPLIT circuit requires input_count == 2 and output_count == 2")
		}
		expected = 10
	default:
		return 0, ErrInvalidCircuit.Wrapf("unsupported circuit kind %d", kind)
	}
	if expected >= maxVKICCount {
		return 0, ErrInvalidCircuit.Wrapf("expected public_input_count %d exceeds maximum %d", expected, maxVKICCount-1)
	}
	return uint32(expected), nil
}

// ValidateCircuitStatusForKind checks whether status is legal for kind.
func ValidateCircuitStatusForKind(kind ShieldCircuitKindV1, status ShieldCircuitStatusV1) error {
	switch status {
	case ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_ACTIVE,
		ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_DISABLED:
		return nil
	case ShieldCircuitStatusV1_SHIELD_CIRCUIT_STATUS_V1_WITHDRAW_ONLY:
		if kind != ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW &&
			kind != ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT {
			return ErrInvalidCircuit.Wrap("WITHDRAW_ONLY status is valid only for WITHDRAW and UNIVERSAL_JOIN_SPLIT circuits")
		}
		return nil
	default:
		return ErrInvalidCircuit.Wrapf("unsupported circuit status %d", status)
	}
}

// ValidateCircuitRecord validates one registered ShieldCircuitRecordV1 and returns its decoded VK.
func ValidateCircuitRecord(rec ShieldCircuitRecordV1) (*VerifyingKey, error) {
	if rec.CircuitVersion == 0 {
		return nil, ErrInvalidCircuit.Wrap("circuit_version must be positive")
	}
	if rec.ProofSystem != ShieldProofSystemV1_SHIELD_PROOF_SYSTEM_V1_GROTH16_BN254 {
		return nil, ErrInvalidCircuit.Wrapf("unsupported proof_system %d", rec.ProofSystem)
	}
	expectedInputs, err := ExpectedPublicInputCount(rec.Kind, rec.InputCount, rec.OutputCount)
	if err != nil {
		return nil, err
	}
	if rec.PublicInputCount != expectedInputs {
		return nil, ErrInvalidCircuit.Wrapf(
			"public_input_count %d does not match expected %d for kind %s",
			rec.PublicInputCount, expectedInputs, rec.Kind,
		)
	}
	if err := ValidateCircuitStatusForKind(rec.Kind, rec.Status); err != nil {
		return nil, err
	}
	vk, err := UnmarshalVK(rec.VerifyingKey)
	if err != nil {
		return nil, err
	}
	if len(vk.IC) != int(rec.PublicInputCount)+1 {
		return nil, ErrInvalidVerifyingKey.Wrapf(
			"len(IC)=%d does not equal public_input_count+1 (%d)",
			len(vk.IC), rec.PublicInputCount+1,
		)
	}
	sum := sha256.Sum256(rec.VerifyingKey)
	if !bytes.Equal(rec.VerifyingKeyHash, sum[:]) {
		return nil, ErrInvalidVerifyingKey.Wrap("verifying_key_hash does not match SHA-256(verifying_key)")
	}
	return vk, nil
}

// BuildUniversalJoinSplitPublicInputs constructs the canonical 10-element BN254 Fr
// public input vector for SHIELD_CIRCUIT_KIND_V1_UNIVERSAL_JOIN_SPLIT:
// [merkle_root, nf0, nf1, out0, out1, public_outflow, relay_fee, ext_lock_fr, action_kind, binding_hash_fr].
func BuildUniversalJoinSplitPublicInputs(
	merkleRoot fr.Element,
	nullifiers []fr.Element,
	out0, out1 fr.Element,
	publicOutflow, relayFee uint64,
	extLockFr fr.Element,
	actionKind ShieldCircuitKindV1,
	bindingFr fr.Element,
) ([]fr.Element, error) {
	if len(nullifiers) != 2 {
		return nil, ErrInvalidFieldElement.Wrapf("UNIVERSAL_JOIN_SPLIT requires 2 nullifiers, got %d", len(nullifiers))
	}
	switch actionKind {
	case ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_CREATE_SESSION,
		ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_DEPOSIT_SESSION,
		ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_MERGE_SPLIT,
		ShieldCircuitKindV1_SHIELD_CIRCUIT_KIND_V1_WITHDRAW:
	default:
		return nil, ErrInvalidCircuit.Wrapf("invalid UNIVERSAL_JOIN_SPLIT action_kind %s", actionKind)
	}
	return []fr.Element{
		merkleRoot,
		nullifiers[0],
		nullifiers[1],
		out0,
		out1,
		Uint64ToFr(publicOutflow),
		Uint64ToFr(relayFee),
		extLockFr,
		Uint64ToFr(uint64(actionKind)),
		bindingFr,
	}, nil
}
