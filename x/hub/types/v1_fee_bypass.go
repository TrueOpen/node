package types

import "sort"

// V1 protocol fee exemption (product decision 2026-12-15): on a chain that
// charges fees, the V1 protocol messages the system's own Workers, Verifiers
// and Task Builders send carry no fee. Phase0ParamsV1.fee_bypass_type_urls
// lists the message types the exemption may cover and
// Phase0ParamsV1.max_bypass_gas_per_block bounds the exempt gas one block's
// mempool admits. The ante handler (app/v1_fee_exemption.go) exempts a
// transaction only when every message is listed here AND is one it knows the
// required signer role of, and the signer holds that role.
//
// Their Default* values are unchanged (an empty list: no exemption; 10,000,000
// gas). The Recommended* values below are what a genesis file or a governance
// proposal writes.

// RecommendedV1FeeBypassTypeURLs are the V1 protocol messages a Worker, a
// Verifier or a Task Builder sends in the course of an order, its audit and the
// Builder's bookkeeping. Strictly sorted.
var RecommendedV1FeeBypassTypeURLs = []string{
	"/task.v1.MsgAttestSlowReceipts",
	"/task.v1.MsgBatchAttestMaterialReceipts",
	"/task.v1.MsgBatchSubmitInferReceipts",
	"/task.v1.MsgBatchSubmitVerifyCommit",
	"/task.v1.MsgBatchSubmitVerifyResult",
	"/task.v1.MsgBuilderHeartbeat",
	"/task.v1.MsgCommitProbeBatchRoot",
	"/task.v1.MsgDeclareProbeBatch",
	"/task.v1.MsgRebutDispatchCompensation",
	"/task.v1.MsgRecordBuilderTee",
	"/task.v1.MsgRecordDispatch",
	"/task.v1.MsgReportDataUnavailable",
	"/task.v1.MsgReportProbeRefusal",
	"/task.v1.MsgResolveMaterialDispute",
	"/task.v1.MsgRespondDispatchChallenge",
	"/task.v1.MsgRevealProbeTask",
	"/task.v1.MsgSetInfraOutage",
	"/task.v1.MsgSubmitInferReceipt",
	"/task.v1.MsgSubmitReferenceVerdict",
	"/task.v1.MsgSubmitSignedMaterialReceipt",
	"/task.v1.MsgSubmitVerifyCommit",
	"/task.v1.MsgSubmitVerifyResult",
}

const (
	// RecommendedV1MaxBypassGasPerBlock bounds the gas_wanted of all exempt
	// transactions one node's mempool admits per block. Beyond it a protocol
	// transaction pays the ordinary fee (its sender falls back to paying).
	RecommendedV1MaxBypassGasPerBlock = uint64(100_000_000)

	// The bounds below have no parameter field yet (a proto request is
	// pending); until they do, the ante handler uses these values. They govern
	// mempool admission (CheckTx) only, never block validity.

	// RecommendedV1FeeBypassMaxTxsPerCortexSignerPerBlock bounds the exempt
	// transactions one Worker or Verifier service address gets admitted per
	// block.
	RecommendedV1FeeBypassMaxTxsPerCortexSignerPerBlock = uint32(16)
	// RecommendedV1FeeBypassMaxTxsPerBuilderSignerPerBlock bounds the exempt
	// transactions one Task Builder service address gets admitted per block.
	RecommendedV1FeeBypassMaxTxsPerBuilderSignerPerBlock = uint32(64)
	// RecommendedV1FeeBypassMaxGasPerCortexTx bounds the gas_wanted of one
	// exempt Worker or Verifier transaction (measured at most ~300,000).
	RecommendedV1FeeBypassMaxGasPerCortexTx = uint64(1_000_000)
	// RecommendedV1FeeBypassMaxGasPerBuilderTx bounds the gas_wanted of one
	// exempt Task Builder transaction (the Builder's own estimate cap; a full
	// 16-entry record needs about 17,000,000).
	RecommendedV1FeeBypassMaxGasPerBuilderTx = uint64(20_000_000)
	// V1FeeBypassMaxMsgsPerTx bounds the messages of one exempt transaction.
	V1FeeBypassMaxMsgsPerTx = 8
)

// WithV1FeeBypassRecommended adds RecommendedV1FeeBypassTypeURLs to
// fee_bypass_type_urls (keeping any entry already there, such as the bridge
// bootstrap message) and sets max_bypass_gas_per_block to its Recommended
// value. Nothing else changes.
func (p HubParamsV2) WithV1FeeBypassRecommended() HubParamsV2 {
	seen := make(map[string]struct{}, len(p.Phase0.FeeBypassTypeUrls)+len(RecommendedV1FeeBypassTypeURLs))
	urls := make([]string, 0, len(p.Phase0.FeeBypassTypeUrls)+len(RecommendedV1FeeBypassTypeURLs))
	for _, list := range [][]string{p.Phase0.FeeBypassTypeUrls, RecommendedV1FeeBypassTypeURLs} {
		for _, url := range list {
			if _, dup := seen[url]; !dup {
				seen[url] = struct{}{}
				urls = append(urls, url)
			}
		}
	}
	sort.Strings(urls)
	p.Phase0.FeeBypassTypeUrls = urls
	p.Phase0.MaxBypassGasPerBlock = RecommendedV1MaxBypassGasPerBlock
	return p
}
