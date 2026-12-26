package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// TaskFeeRuleVersionV5 charges the protocol fee on top of the order value, at
// one rate inside the channel's daily quota and at a higher one beyond it.
// Nothing registers or settles this version yet.
const TaskFeeRuleVersionV5 = uint64(5)

// FeeRuleV5Rates are the rates an order freezes at admission, in basis points
// of the gross.
type FeeRuleV5Rates struct {
	// InQuotaBps and OverQuotaBps are the total protocol fee of the part of
	// the order inside and beyond the channel quota.
	InQuotaBps   uint32
	OverQuotaBps uint32
	// GatewayBps and ValidatorBps are paid out of the total fee, whichever
	// part it comes from. The treasury gets the rest.
	GatewayBps   uint32
	ValidatorBps uint32
	// VerifyShareBps is the part of the gross that goes to the verification
	// pool instead of the node that ran the inference.
	VerifyShareBps uint32
}

// Validate refuses rates above 100% and node shares above either total fee.
func (r FeeRuleV5Rates) Validate() error {
	for _, rate := range []struct {
		name string
		bps  uint32
	}{
		{"in_quota", r.InQuotaBps}, {"over_quota", r.OverQuotaBps}, {"gateway", r.GatewayBps},
		{"validator", r.ValidatorBps}, {"verify_share", r.VerifyShareBps},
	} {
		if rate.bps > BasisPointsMaximum {
			return fmt.Errorf("fee rule %d %s rate %d bps exceeds %d", TaskFeeRuleVersionV5, rate.name, rate.bps, BasisPointsMaximum)
		}
	}
	if r.GatewayBps+r.ValidatorBps > min(r.InQuotaBps, r.OverQuotaBps) {
		return fmt.Errorf("fee rule %d gateway and validator rates exceed the total fee", TaskFeeRuleVersionV5)
	}
	return nil
}

// FeeRuleV5SplitV1 is the fee rule 5 split of one order. With q the part of
// the gross inside the quota, every product floored on its own:
//
//	InQuotaFee   = floor(q * in_quota_bps / 10000)
//	OverQuotaFee = floor((Gross - q) * over_quota_bps / 10000)
//	TotalFee     = InQuotaFee + OverQuotaFee
//	Gateway      = floor(Gross * gateway_bps / 10000)
//	Validator    = floor(Gross * validator_bps / 10000)
//	Treasury     = TotalFee - Validator - Gateway
//	Verify       = floor(Gross * verify_share_bps / 10000)
//	Inference    = Gross - Verify
//	UserPays     = Gross + TotalFee
//
// If rounding leaves TotalFee below Gateway + Validator, Validator and then
// Gateway are cut to what TotalFee covers and Treasury is 0. In every case
// UserPays = Inference + Verify + Treasury + Gateway + Validator exactly.
type FeeRuleV5SplitV1 struct {
	Gross        uint64
	InQuota      uint64
	OverQuota    uint64
	InQuotaFee   uint64
	OverQuotaFee uint64
	TotalFee     uint64
	Treasury     uint64
	Gateway      uint64
	Validator    uint64
	Inference    uint64
	Verify       uint64
	UserPays     uint64
}

// FeeRuleV5Split splits an order of the given gross. quota is what the channel
// quota still covers of it: the remaining quota at admission, the amount
// reserved for the order at settlement, and 0 for a payer without a channel.
// InQuota of the result is the quota actually used.
func FeeRuleV5Split(gross, quota uint64, rates FeeRuleV5Rates) (FeeRuleV5SplitV1, error) {
	if err := rates.Validate(); err != nil {
		return FeeRuleV5SplitV1{}, err
	}
	split := FeeRuleV5SplitV1{Gross: gross, InQuota: min(gross, quota)}
	split.OverQuota = gross - split.InQuota
	for _, share := range []struct {
		out  *uint64
		base uint64
		bps  uint32
	}{
		{&split.InQuotaFee, split.InQuota, rates.InQuotaBps},
		{&split.OverQuotaFee, split.OverQuota, rates.OverQuotaBps},
		{&split.Gateway, gross, rates.GatewayBps},
		{&split.Validator, gross, rates.ValidatorBps},
		{&split.Verify, gross, rates.VerifyShareBps},
	} {
		var ok bool
		if *share.out, ok = mulDivFloorUint64(share.base, uint64(share.bps), uint64(BasisPointsMaximum)); !ok {
			return FeeRuleV5SplitV1{}, fmt.Errorf("a fee rule %d share overflows", TaskFeeRuleVersionV5)
		}
	}
	// Both fees are at most their part of the gross, so this sum cannot wrap.
	split.TotalFee = split.InQuotaFee + split.OverQuotaFee
	// Flooring the two fees separately can lose one unit more than flooring the
	// node shares does, so node rates that nearly use up the total fee can ask
	// for one unit too many. Rounding must not fail a payment: the validators
	// are served first, then the gateway, and the treasury gets nothing. At
	// 600/2100 against 25+25 this cannot happen for any gross.
	split.Validator = min(split.Validator, split.TotalFee)
	split.Gateway = min(split.Gateway, split.TotalFee-split.Validator)
	split.Treasury = split.TotalFee - split.Validator - split.Gateway
	split.Inference = gross - split.Verify
	var overflow bool
	if split.UserPays, overflow = shared.CheckedAddUint64(gross, split.TotalFee); overflow {
		return FeeRuleV5SplitV1{}, fmt.Errorf("fee rule %d user payment overflows", TaskFeeRuleVersionV5)
	}
	return split, nil
}

// FeeRuleV5MaxCharge is the most an order of at most grossMax can cost however
// much quota is left when it is admitted. An order's max_fee has to cover it,
// because the user signs without knowing which orders use the quota first.
func FeeRuleV5MaxCharge(grossMax uint64, rates FeeRuleV5Rates) (uint64, error) {
	if err := rates.Validate(); err != nil {
		return 0, err
	}
	fee, ok := mulDivFloorUint64(grossMax, uint64(max(rates.InQuotaBps, rates.OverQuotaBps)), uint64(BasisPointsMaximum))
	if !ok {
		return 0, fmt.Errorf("fee rule %d maximum fee overflows", TaskFeeRuleVersionV5)
	}
	charge, overflow := shared.CheckedAddUint64(grossMax, fee)
	if overflow {
		return 0, fmt.Errorf("fee rule %d maximum charge overflows", TaskFeeRuleVersionV5)
	}
	return charge, nil
}
