package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// V1 protocol, C3: Hub service parameters 30-32 and the Hub parameter schema
// version 3 that frames them. A schema version 2 body frames fields 1-29
// exactly as before and must leave 30-32 unset; DefaultHubParams stays at
// schema version 2. Hub schema_version is genesis-only
// (GenesisOnlyHubParamsChanged), so a running chain reaches version 3 only
// through an upgrade handler.
const (
	HubParamsSchemaVersionV3 = uint32(3)

	RecommendedEnforceThirdPartyValidatorMinerSep = true
	RecommendedVerifierPauseCooldownBlocks        = uint64(600)
	RecommendedMaxOperatorsPerEntity              = uint32(32)

	v1C3VerifierPauseCooldownMaximum = uint64(172_800)
	v1C3MaxOperatorsPerEntityMaximum = uint32(128)
)

// WithV1C3Recommended returns the parameters at schema version 3 with the C3
// service fields at their Recommended values.
func (p HubParamsV2) WithV1C3Recommended() HubParamsV2 {
	p.SchemaVersion = HubParamsSchemaVersionV3
	p.Service.EnforceThirdPartyValidatorMinerSep = RecommendedEnforceThirdPartyValidatorMinerSep
	p.Service.VerifierPauseCooldownBlocks = RecommendedVerifierPauseCooldownBlocks
	p.Service.MaxOperatorsPerEntity = RecommendedMaxOperatorsPerEntity
	return p
}

// validateV1C3ServiceParams checks the C3 service fields. Below schema
// version 3 they cannot be framed and must be unset.
func validateV1C3ServiceParams(p HubParamsV2) error {
	s := p.Service
	if p.SchemaVersion < HubParamsSchemaVersionV3 {
		if s.EnforceThirdPartyValidatorMinerSep || s.VerifierPauseCooldownBlocks != 0 || s.MaxOperatorsPerEntity != 0 {
			return fmt.Errorf("service fields 30-32 require Hub schema_version %d", HubParamsSchemaVersionV3)
		}
		return nil
	}
	if s.VerifierPauseCooldownBlocks > v1C3VerifierPauseCooldownMaximum {
		return fmt.Errorf("service.verifier_pause_cooldown_blocks must be at most %d", v1C3VerifierPauseCooldownMaximum)
	}
	if s.MaxOperatorsPerEntity > v1C3MaxOperatorsPerEntityMaximum {
		return fmt.Errorf("service.max_operators_per_entity must be at most %d", v1C3MaxOperatorsPerEntityMaximum)
	}
	return nil
}

// ValidateV1C3HubParamsForV1 is the C3 part of the two-way V1 switch check:
// while the Task V1 protocol is on, the Hub parameters are at schema version
// 3, enforce the third-party validator separation and carry a resume
// cooldown and an entity cap.
func ValidateV1C3HubParamsForV1(p HubParamsV2) error {
	s := p.Service
	if p.SchemaVersion < HubParamsSchemaVersionV3 {
		return fmt.Errorf("the V1 protocol requires Hub schema_version %d", HubParamsSchemaVersionV3)
	}
	if !s.EnforceThirdPartyValidatorMinerSep {
		return fmt.Errorf("service.enforce_third_party_validator_miner_sep must be true while the V1 protocol is enabled")
	}
	if s.VerifierPauseCooldownBlocks == 0 || s.MaxOperatorsPerEntity == 0 {
		return fmt.Errorf("service.verifier_pause_cooldown_blocks and service.max_operators_per_entity must be set while the V1 protocol is enabled")
	}
	// Wiring package B: the Task manual outage keeps one row per active Task
	// Builder plus x/gov, at most V1MaxBuilderSetCap + 1.
	if p.Builder.BuilderSetCap > V1MaxBuilderSetCap {
		return fmt.Errorf("builder.builder_set_cap must be at most %d while the V1 protocol is enabled", V1MaxBuilderSetCap)
	}
	return nil
}

// V1MaxBuilderSetCap bounds builder.builder_set_cap while the Task V1
// protocol is on: the per-declarer manual outage rows of x/task are at most
// the active BuilderSet plus x/gov, V1MaxBuilderSetCap + 1.
const V1MaxBuilderSetCap = uint32(255)

// v1C3ServiceCanonicalValues frames ServiceParamsV1 fields 30-32 at schema
// version 3 and nothing below it.
func v1C3ServiceCanonicalValues(p HubParamsV2) []canonicalHubParamsValue {
	if p.SchemaVersion < HubParamsSchemaVersionV3 {
		return nil
	}
	return []canonicalHubParamsValue{
		hubParamsScalar(shared.BoolByte(p.Service.EnforceThirdPartyValidatorMinerSep)),
		hubParamsScalar(shared.Uint64BE(p.Service.VerifierPauseCooldownBlocks)),
		hubParamsScalar(shared.Uint32BE(p.Service.MaxOperatorsPerEntity)),
	}
}

// withTail appends children to a message value.
func (v canonicalHubParamsValue) withTail(children ...canonicalHubParamsValue) canonicalHubParamsValue {
	v.children = append(v.children, children...)
	return v
}
