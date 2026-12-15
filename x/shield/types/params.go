package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

const (
	// ShieldParamsSchemaVersionV1 is the initial schema version for ShieldParamsV1.
	ShieldParamsSchemaVersionV1 = uint32(1)

	DefaultShieldRootHistoryBlocks        = uint64(2000)
	DefaultShieldMinNoteAgeBlocks         = uint64(0)
	DefaultShieldRelayFeeMax              = uint64(100_000)
	DefaultMaxEncryptedMemoBytes          = uint32(256)
	DefaultMaxShieldRefundInsertsPerBlock = uint32(64)
	DefaultProofVerifyGasCost             = uint64(100_000)
	DefaultTreeInsertGasCost              = uint64(50_000)

	// RelayFeeQuantizationBucketsPerMinDenom partitions MinDenomination() into
	// fixed fee quantization buckets (e.g. 100,000 / 200 = 500 atomic units)
	// while a circuit is ACTIVE so unique 1-atomic-unit session refund dust
	// remainders cannot leak a 1-in-100,000 correlation fingerprint on exit (S-4).
	RelayFeeQuantizationBucketsPerMinDenom = uint64(200)
)

// DefaultParams returns the canonical genesis default ShieldParamsV1.
func DefaultParams() ShieldParamsV1 {
	return ShieldParamsV1{
		SchemaVersion: ShieldParamsSchemaVersionV1,
		ShieldPaused:  false,
		ShieldDenominations: []shared.Amount{
			shared.NewAmount(100_000),
			shared.NewAmount(500_000),
			shared.NewAmount(1_000_000),
			shared.NewAmount(5_000_000),
			shared.NewAmount(10_000_000),
			shared.NewAmount(50_000_000),
			shared.NewAmount(100_000_000),
		},
		ShieldRootHistoryBlocks:        DefaultShieldRootHistoryBlocks,
		ShieldMinNoteAgeBlocks:         DefaultShieldMinNoteAgeBlocks,
		ShieldPoolCap:                  shared.NewAmount(0),
		ShieldDepositCapPerAddress:     shared.NewAmount(0),
		ShieldRelayFeeMax:              shared.NewAmount(DefaultShieldRelayFeeMax),
		MaxEncryptedMemoBytes:          DefaultMaxEncryptedMemoBytes,
		MaxShieldRefundInsertsPerBlock: DefaultMaxShieldRefundInsertsPerBlock,
		ProofVerifyGasCost:             DefaultProofVerifyGasCost,
		TreeInsertGasCost:              DefaultTreeInsertGasCost,
	}
}

// DefaultShieldParams is an alias for DefaultParams.
func DefaultShieldParams() ShieldParamsV1 {
	return DefaultParams()
}

// ValidateShieldParams enforces all ShieldParamsV1 invariants.
func ValidateShieldParams(p ShieldParamsV1) error {
	if p.SchemaVersion != ShieldParamsSchemaVersionV1 {
		return ErrInvalidParams.Wrapf("schema_version must be %d, got %d", ShieldParamsSchemaVersionV1, p.SchemaVersion)
	}
	if len(p.ShieldDenominations) == 0 {
		return ErrInvalidParams.Wrap("shield_denominations must not be empty")
	}
	var prev uint64
	for i, denom := range p.ShieldDenominations {
		val, err := shared.ParseAmount(denom)
		if err != nil || val == 0 {
			return ErrInvalidParams.Wrapf("shield_denominations[%d] must be a positive canonical uint64 amount", i)
		}
		if i > 0 && val <= prev {
			return ErrInvalidParams.Wrapf("shield_denominations must be strictly ascending (index %d: %d <= %d)", i, val, prev)
		}
		prev = val
	}
	if p.ShieldRootHistoryBlocks == 0 {
		return ErrInvalidParams.Wrap("shield_root_history_blocks must be positive")
	}
	if p.ShieldRootHistoryBlocks <= p.ShieldMinNoteAgeBlocks {
		return ErrInvalidParams.Wrapf(
			"shield_root_history_blocks (%d) must be strictly greater than shield_min_note_age_blocks (%d)",
			p.ShieldRootHistoryBlocks,
			p.ShieldMinNoteAgeBlocks,
		)
	}
	if _, err := shared.ParseAmount(p.ShieldPoolCap); err != nil {
		return ErrInvalidParams.Wrapf("shield_pool_cap: %v", err)
	}
	if _, err := shared.ParseAmount(p.ShieldDepositCapPerAddress); err != nil {
		return ErrInvalidParams.Wrapf("shield_deposit_cap_per_address: %v", err)
	}
	if _, err := shared.ParseAmount(p.ShieldRelayFeeMax); err != nil {
		return ErrInvalidParams.Wrapf("shield_relay_fee_max: %v", err)
	}
	if p.MaxShieldRefundInsertsPerBlock == 0 {
		return ErrInvalidParams.Wrap("max_shield_refund_inserts_per_block must be positive")
	}
	return nil
}

// HasDenomination reports whether amount matches one of ShieldParamsV1.ShieldDenominations.
func (p ShieldParamsV1) HasDenomination(amount uint64) bool {
	for _, d := range p.ShieldDenominations {
		val, err := shared.ParseAmount(d)
		if err == nil && val == amount {
			return true
		}
	}
	return false
}

// MinDenomination returns the smallest configured denomination in ShieldParamsV1.ShieldDenominations.
func (p ShieldParamsV1) MinDenomination() (uint64, error) {
	if len(p.ShieldDenominations) == 0 {
		return 0, ErrInvalidParams.Wrap("shield_denominations must not be empty")
	}
	var minVal uint64
	for i, d := range p.ShieldDenominations {
		val, err := shared.ParseAmount(d)
		if err != nil || val == 0 {
			return 0, ErrInvalidParams.Wrapf("shield_denominations[%d] must be a positive canonical uint64 amount", i)
		}
		if i == 0 || val < minVal {
			minVal = val
		}
	}
	return minVal, nil
}

// RelayFeeQuantizationStep returns the required relay_fee bucket step while a
// spend circuit is ACTIVE. For canonical denominations (minDenom = 100,000),
// relay_fee must be an exact multiple of 500 atomic units, preventing arbitrary
// 1-atomic-unit dust-sweep remainders from uniquely fingerprinting a session refund.
func (p ShieldParamsV1) RelayFeeQuantizationStep() (uint64, error) {
	minDenom, err := p.MinDenomination()
	if err != nil {
		return 0, err
	}
	if minDenom >= RelayFeeQuantizationBucketsPerMinDenom && minDenom%RelayFeeQuantizationBucketsPerMinDenom == 0 {
		return minDenom / RelayFeeQuantizationBucketsPerMinDenom, nil
	}
	return 1, nil
}

func frameAmountV1(a shared.Amount) (shared.CanonicalFrameV1, error) {
	if _, err := shared.ParseAmount(a); err != nil {
		return shared.CanonicalFrameV1{}, err
	}
	return shared.FlatCanonicalFrameV1([]byte(a.AtomicUnits)), nil
}

// ShieldParamsHashV1 computes the canonical TRUEOPEN_SHIELD_PARAMS_V1 digest.
func ShieldParamsHashV1(chainID string, paramsVersion uint64, params ShieldParamsV1) ([]byte, error) {
	if err := ValidateShieldParams(params); err != nil {
		return nil, err
	}
	if paramsVersion == 0 {
		return nil, fmt.Errorf("params_version must be positive")
	}
	return ShieldParamsUnvalidatedHashV1(chainID, paramsVersion, params)
}

// ShieldParamsUnvalidatedHashV1 projects ShieldParamsV1 into its canonical
// TRUEOPEN_SHIELD_PARAMS_V1 commitment without enforcing deployment limits.
func ShieldParamsUnvalidatedHashV1(chainID string, paramsVersion uint64, params ShieldParamsV1) ([]byte, error) {
	denomFrames := make([]shared.CanonicalFrameV1, 0, len(params.ShieldDenominations))
	for _, d := range params.ShieldDenominations {
		framed, err := frameAmountV1(d)
		if err != nil {
			return nil, err
		}
		denomFrames = append(denomFrames, framed)
	}
	poolCapFrame, err := frameAmountV1(params.ShieldPoolCap)
	if err != nil {
		return nil, err
	}
	depositCapFrame, err := frameAmountV1(params.ShieldDepositCapPerAddress)
	if err != nil {
		return nil, err
	}
	relayFeeMaxFrame, err := frameAmountV1(params.ShieldRelayFeeMax)
	if err != nil {
		return nil, err
	}

	bodyFrame := shared.NewCanonicalFrameBuilderV1().
		Raw(
			shared.Uint32BE(params.SchemaVersion),
			shared.BoolByte(params.ShieldPaused),
		).
		Nested(shared.CanonicalRepeatedFramesV1(denomFrames)).
		Raw(
			shared.Uint64BE(params.ShieldRootHistoryBlocks),
			shared.Uint64BE(params.ShieldMinNoteAgeBlocks),
		).
		Nested(poolCapFrame, depositCapFrame, relayFeeMaxFrame).
		Raw(
			shared.Uint32BE(params.MaxEncryptedMemoBytes),
			shared.Uint32BE(params.MaxShieldRefundInsertsPerBlock),
			shared.Uint64BE(params.ProofVerifyGasCost),
			shared.Uint64BE(params.TreeInsertGasCost),
		).
		Build()

	return shared.NewCanonicalHashBuilderV1(shared.MustDomain(shared.DomainShieldParamsV1)).
		Raw([]byte(chainID), shared.Uint64BE(paramsVersion)).
		Nested(bodyFrame).
		Sum()
}
