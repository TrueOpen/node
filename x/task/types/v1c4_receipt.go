package types

import (
	shared "github.com/TrueOpen/node/x/shared/types"
)

// SignedMaterialReceiptSchemaVersion is the only SignedMaterialReceiptV1
// schema (V1 protocol, C4).
const SignedMaterialReceiptSchemaVersion = 1

// SignedMaterialReceiptSignatureSize is the compact low-S secp256k1 R||S
// length of builder_service_signature.
const SignedMaterialReceiptSignatureSize = 64

// IsTaskReimbursementKind reports whether a gas reimbursement kind may be
// recorded: INFER_RECEIPT (2) through DISPATCH_RECORD (7), and the C4 Worker
// self-rescue receipt (8) and Task Builder material receipt (9). Zero and the
// retired 1 are never recorded.
func IsTaskReimbursementKind(kind TaskReimbursementKindV1) bool {
	return kind >= TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_INFER_RECEIPT &&
		kind <= TaskReimbursementKindV1_TASK_REIMBURSEMENT_KIND_V1_MATERIAL_ATTEST
}

// SignedMaterialReceiptSigningDigest is the digest a Task Builder's service key
// signs for a material receipt (C4 §2.1 第 1 条):
//
//	H_FIELDS_V1("TRUEOPEN_SIGNED_MATERIAL_RECEIPT_V1",
//	  u32_be(schema_version), chain_id, task_id, material_bundle_hash,
//	  u64_be(material_size_bytes), dc_id, u64_be(received_height_hint),
//	  u64_be(builder_unix_ms), u8(is_reupload),
//	  builder_operator_address (20 raw bytes), u64_be(service_authorization_nonce),
//	  locked_version_id, audit_key_fingerprint)
//
// i.e. fields 1-11, 13 and 14 in field-number order; the signature (12) is
// excluded. It is the same projection the Wire canonical signing tables give
// task.v1.SignedMaterialReceiptV1 (vector task_v1_signedmaterialreceiptv1 in
// Wire testdata/v1/task/dispatch_v1.json).
func SignedMaterialReceiptSigningDigest(receipt SignedMaterialReceiptV1) ([32]byte, error) {
	chainID, err := canonicalUTF8Field("chain_id", receipt.ChainId)
	if err != nil {
		return [32]byte{}, err
	}
	taskID, err := canonicalHash32("task_id", receipt.TaskId)
	if err != nil {
		return [32]byte{}, err
	}
	bundleHash, err := canonicalHash32("material_bundle_hash", receipt.MaterialBundleHash)
	if err != nil {
		return [32]byte{}, err
	}
	dcID, err := canonicalUTF8Field("dc_id", receipt.DcId)
	if err != nil {
		return [32]byte{}, err
	}
	builder, err := CanonicalOperatorAddressBytes("builder_operator_address", receipt.BuilderOperatorAddress)
	if err != nil {
		return [32]byte{}, err
	}
	lockedVersionID, err := canonicalUTF8Field("locked_version_id", receipt.LockedVersionId)
	if err != nil {
		return [32]byte{}, err
	}
	fingerprint, err := canonicalHash32("audit_key_fingerprint", receipt.AuditKeyFingerprint)
	if err != nil {
		return [32]byte{}, err
	}
	reupload := []byte{0}
	if receipt.IsReupload {
		reupload = []byte{1}
	}
	return canonicalTaskDigestV1(
		shared.DomainSignedMaterialReceiptV1,
		shared.Uint32BE(receipt.SchemaVersion),
		chainID,
		taskID,
		bundleHash,
		shared.Uint64BE(receipt.MaterialSizeBytes),
		dcID,
		shared.Uint64BE(receipt.ReceivedHeightHint),
		shared.Uint64BE(receipt.BuilderUnixMs),
		reupload,
		builder,
		shared.Uint64BE(receipt.ServiceAuthorizationNonce),
		lockedVersionID,
		fingerprint,
	)
}
