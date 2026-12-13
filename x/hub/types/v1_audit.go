package types

import (
	"fmt"

	"cosmossdk.io/errors"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// V1 protocol, C1.
var (
	ModelAuditConfigKey  = MustVersionedStorePrefix("model_audit_config", CurrentStoreSchemaVersion)
	SecurityFundStateKey = MustVersionedStorePrefix("security_fund_state", CurrentStoreSchemaVersion)
)

const (
	// SecurityFundModuleName holds slashed bonds and forfeited batches of the
	// V1 protocol, apart from the Treasury's network fees. It is blocked from
	// receiving ordinary transfers. C1 creates the account and its ledger; C2
	// pays into it.
	SecurityFundModuleName = "hub_security_fund"
	// AuditPoolModuleName is the Task module's verification fee pass-through
	// account, named here because the Treasury tops it up.
	AuditPoolModuleName = "task_audit_pool"
	// ModelAuditPanelVerifyRatioMaxBps bounds panel_verify_ratio_bps.
	ModelAuditPanelVerifyRatioMaxBps = uint32(50_000)
	// MaxDeclaredModelsScanV1 bounds the scan of one operator's declared models.
	MaxDeclaredModelsScanV1 = 1024
)

// Validate checks the C1 fields of a model audit configuration. Without an
// override the floor amount must be the explicit zero, so that an amount
// written by mistake is never silently ignored; with one, any canonical
// amount applies, zero included.
func (s ModelAuditConfigState) Validate() error {
	if len(s.ModelId) != shared.Hash32KeySize {
		return fmt.Errorf("model_id must be Hash32")
	}
	floor, err := shared.ParseAmount(s.FloorTierAmount)
	if err != nil {
		return fmt.Errorf("floor_tier_amount: %w", err)
	}
	if !s.OverrideFloorTier && floor != 0 {
		return fmt.Errorf("floor_tier_amount must be 0 unless override_floor_tier is set")
	}
	if s.PanelVerifyRatioBps > ModelAuditPanelVerifyRatioMaxBps {
		return fmt.Errorf("panel_verify_ratio_bps must be at most %d", ModelAuditPanelVerifyRatioMaxBps)
	}
	return s.validateV1C3()
}

// Validate checks the security fund ledger.
func (s SecurityFundState) Validate() error {
	if _, err := shared.ParseAmount(s.Balance); err != nil {
		return fmt.Errorf("security fund balance: %w", err)
	}
	return nil
}

// ErrV1ParamsConflict rejects a Hub parameter body that conflicts with the
// Task V1 protocol switch.
var ErrV1ParamsConflict = errors.Register(ModuleName, 1159, "ERR_V1_PARAMS_CONFLICT")
