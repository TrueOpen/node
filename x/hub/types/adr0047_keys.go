package types

var (
	// OperatorADR0047CapabilityKey stores per-operator ADR-0047 hardware env_class_id,
	// supported tracks/quantization spheres, staked Prover pool bond & HPKE key,
	// and 60% in-flight verification work-unit capacity.
	OperatorADR0047CapabilityKey = MustVersionedStorePrefix("adr0047_operator_capability", CurrentStoreSchemaVersion)

	// ProfileADR0047GateKey stores per-(model_id, profile_version) ADR-0047
	// from_height activation gates, track/quantization bindings, homogeneous
	// env_class_id requirements, and baseline verification work units.
	ProfileADR0047GateKey = MustVersionedStorePrefix("adr0047_profile_gate", CurrentStoreSchemaVersion)
)
