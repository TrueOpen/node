package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"

	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// DefaultDevnetIsolatedSessionAdminReserve is the canonical non-refundable
// one-time owner fee reserve (100,000 uUSDC = 0.1 USDC, matching the smallest
// Shielded Pool V2 denomination and V2 JoinSplit canonical admin_reserve)
// written when upgrading a devnet TaskParams body to enable isolated sessions.
const DefaultDevnetIsolatedSessionAdminReserve = uint64(100_000)

// EnableDevnetIsolatedSessions upgrades the live TaskParams body in place to
// schema_version 2 with isolated sessions enabled for both ACCOUNT and
// SHIELD_POOL funders if not already enabled, preserving every other live
// parameter field unchanged and archiving the superseded parameter version.
func (k Keeper) EnableDevnetIsolatedSessions(ctx context.Context) error {
	current, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	needsUpgrade := current.SchemaVersion < types.TaskParamsSchemaVersionV2 ||
		!current.IsolatedSession.IsolatedSessionEnabled ||
		!current.IsolatedSession.HasFunderKind(types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT) ||
		!current.IsolatedSession.HasFunderKind(types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL)
	if !needsUpgrade {
		return nil
	}

	params := current
	if params.SchemaVersion < types.TaskParamsSchemaVersionV2 {
		params.SchemaVersion = types.TaskParamsSchemaVersionV2
	}
	params.IsolatedSession.IsolatedSessionEnabled = true
	funderTypes := append([]types.SessionFunderKindV1(nil), params.IsolatedSession.IsolatedSessionFunderTypes...)
	if !params.IsolatedSession.HasFunderKind(types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT) {
		funderTypes = append(funderTypes, types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT)
	}
	if !params.IsolatedSession.HasFunderKind(types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL) {
		funderTypes = append(funderTypes, types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL)
	}
	params.IsolatedSession.IsolatedSessionFunderTypes = funderTypes
	if reserve, parseErr := shared.ParseAmount(params.IsolatedSession.IsolatedSessionAdminReserve); parseErr != nil || reserve == 0 {
		params.IsolatedSession.IsolatedSessionAdminReserve = shared.NewAmount(DefaultDevnetIsolatedSessionAdminReserve)
	}

	if err := params.Validate(); err != nil {
		return errorsmod.Wrap(err, "enable devnet isolated sessions: upgraded params body does not validate")
	}
	meta, err := k.GetTaskParamsMeta(ctx)
	if err != nil {
		return err
	}
	return k.writeParamsVersion(ctx, meta, current, params)
}
