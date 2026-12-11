package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"

	"github.com/TrueOpen/node/x/task/types"
)

const (
	// adr0047RPCDisabledMessage is returned unconditionally by all 14 ADR-0047
	// MsgServer methods before reading or writing any state.
	adr0047RPCDisabledMessage = "ADR-0047 RPC disabled pending design finalization"

	// adr0047LiveHooksEnabled gates all ADR-0047 sublease, homogeneous-panel
	// gate, and in-flight work-unit mutations in pre-existing x/task live flows
	// so disabled ADR-0047 features perform zero state mutations and cannot
	// lock session funds or alter pre-ADR-0047 consensus execution.
	adr0047LiveHooksEnabled = false
)

func errADR0047RPCDisabled() error {
	return errorsmod.Wrap(types.ErrInvalidRequest, adr0047RPCDisabledMessage)
}

// 1. RegisterSubLeaseCert is disabled pending ADR-0047 design finalization.
func (m *msgServer) RegisterSubLeaseCert(_ context.Context, _ *types.MsgRegisterSubLeaseCert) (*types.MsgRegisterSubLeaseCertResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 2. TriggerSubLeaseTakeover is disabled pending ADR-0047 design finalization.
func (m *msgServer) TriggerSubLeaseTakeover(_ context.Context, _ *types.MsgTriggerSubLeaseTakeover) (*types.MsgTriggerSubLeaseTakeoverResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 3. ClaimPreDispatchTicket is disabled pending ADR-0047 design finalization.
func (m *msgServer) ClaimPreDispatchTicket(_ context.Context, _ *types.MsgClaimPreDispatchTicket) (*types.MsgClaimPreDispatchTicketResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 4. SettleCumulativeVoucher is disabled pending ADR-0047 design finalization.
func (m *msgServer) SettleCumulativeVoucher(_ context.Context, _ *types.MsgSettleCumulativeVoucher) (*types.MsgSettleCumulativeVoucherResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 5. SubmitEpochWorkOffsetProof is disabled pending ADR-0047 design finalization.
func (m *msgServer) SubmitEpochWorkOffsetProof(_ context.Context, _ *types.MsgSubmitEpochWorkOffsetProof) (*types.MsgSubmitEpochWorkOffsetProofResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 6. AnchorGlobalMicrobatch is disabled pending ADR-0047 design finalization.
func (m *msgServer) AnchorGlobalMicrobatch(_ context.Context, _ *types.MsgAnchorGlobalMicrobatch) (*types.MsgAnchorGlobalMicrobatchResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 7. AnchorShardMicrobatchRange is disabled pending ADR-0047 design finalization.
func (m *msgServer) AnchorShardMicrobatchRange(_ context.Context, _ *types.MsgAnchorShardMicrobatchRange) (*types.MsgAnchorShardMicrobatchRangeResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 8. ExpireTaskOnChainHalt is disabled pending ADR-0047 design finalization.
func (m *msgServer) ExpireTaskOnChainHalt(_ context.Context, _ *types.MsgExpireTaskOnChainHalt) (*types.MsgExpireTaskOnChainHaltResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 9. CommitKeyCommittingOpening is disabled pending ADR-0047 design finalization.
func (m *msgServer) CommitKeyCommittingOpening(_ context.Context, _ *types.MsgCommitKeyCommittingOpening) (*types.MsgCommitKeyCommittingOpeningResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 10. SubmitOpeningDAReceipt is disabled pending ADR-0047 design finalization.
func (m *msgServer) SubmitOpeningDAReceipt(_ context.Context, _ *types.MsgSubmitOpeningDAReceipt) (*types.MsgSubmitOpeningDAReceiptResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 11. SubmitProverCustodyAck is disabled pending ADR-0047 design finalization.
func (m *msgServer) SubmitProverCustodyAck(_ context.Context, _ *types.MsgSubmitProverCustodyAck) (*types.MsgSubmitProverCustodyAckResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 12. SubmitDLEQFaultProof is disabled pending ADR-0047 design finalization.
func (m *msgServer) SubmitDLEQFaultProof(_ context.Context, _ *types.MsgSubmitDLEQFaultProof) (*types.MsgSubmitDLEQFaultProofResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 13. ReportMalformedOpening is disabled pending ADR-0047 design finalization.
func (m *msgServer) ReportMalformedOpening(_ context.Context, _ *types.MsgReportMalformedOpening) (*types.MsgReportMalformedOpeningResponse, error) {
	return nil, errADR0047RPCDisabled()
}

// 14. SubmitMalformedOpeningVote is disabled pending ADR-0047 design finalization.
func (m *msgServer) SubmitMalformedOpeningVote(_ context.Context, _ *types.MsgSubmitMalformedOpeningVote) (*types.MsgSubmitMalformedOpeningVoteResponse, error) {
	return nil, errADR0047RPCDisabled()
}
