package keeper

import hubtypes "github.com/TrueOpen/node/x/hub/types"

// candidateModelSupportAllowed applies the model-level activation gate without
// changing the independent live declaration, freshness, capability, and bond
// checks performed by each duty's admission path.
func candidateModelSupportAllowed(
	modelStatus hubtypes.ModelProfileStatus,
	support hubtypes.ModelSupportSnapshot,
	bond hubtypes.ServiceBondSnapshot,
	stakeless bool,
) bool {
	if !support.DeclaredSupport {
		return false
	}
	if modelStatus == hubtypes.ModelStatusRegistered {
		return true
	}
	if modelStatus != hubtypes.ModelStatusActive {
		return false
	}
	if support.SupportActive {
		return support.SuspendReason == hubtypes.ModelSupportSuspendReason_MODEL_SUPPORT_SUSPEND_REASON_NONE
	}
	switch support.SuspendReason {
	case hubtypes.ModelSupportSuspendReason_MODEL_SUPPORT_SUSPEND_REASON_NONE:
		// Declared but never activated. Once a model is ACTIVE the cold-start
		// path that REGISTERED models allow is gone, and activation needs a
		// real duty, so without this such a node could never be drawn and
		// never activate. It competes at its ordinary weight; the callers'
		// shared filters (capability, bond, liability, jail factor, tombstone)
		// still apply, and it does not count toward the model's ACTIVE support.
		return support.ActivationKind == hubtypes.ModelSupportActivationKind_MODEL_SUPPORT_ACTIVATION_KIND_NONE
	case hubtypes.ModelSupportSuspendReason_MODEL_SUPPORT_SUSPEND_REASON_JAIL:
		// A never-activated row has no proof behind its JAIL label, so once the
		// bond is no longer jailed it is the same cold-start candidate the
		// snapshot still draws; refusing it here would block its Sessions forever.
		return bond.Status == hubtypes.ServiceBondStatusJailed ||
			support.ActivationKind == hubtypes.ModelSupportActivationKind_MODEL_SUPPORT_ACTIVATION_KIND_NONE
	case hubtypes.ModelSupportSuspendReason_MODEL_SUPPORT_SUSPEND_REASON_MIN_STAKE_RAISED:
		return true
	case hubtypes.ModelSupportSuspendReason_MODEL_SUPPORT_SUSPEND_REASON_BOND_BELOW_MIN:
		// With stakeless admission the support minimum only decides who counts
		// toward an ACTIVE model; a bond below it still serves.
		return stakeless
	default:
		return false
	}
}
