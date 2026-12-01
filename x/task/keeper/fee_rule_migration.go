package keeper

import (
	"context"

	errorsmod "cosmossdk.io/errors"

	"github.com/TrueOpen/node/x/task/types"
)

// MigrateFeeRuleV3 puts fee rule 3 in force: the live parameter body moves from
// fee rule 2 to fee rule 3 with a zero routing fee and a zero model revenue, as
// a new params version with its commitment, and the fee rule 2 body is archived
// unchanged under its own version. Governance raises the two rates afterwards.
//
// Nothing in flight changes. A task keeps the fee rule frozen in its budget at
// admission, so a task admitted under fee rule 2 settles under it, pays neither
// fee and keeps its plan hash; no payee is filled in for it.
//
// A body already on fee rule 3 is left alone, so the migration is safe to run
// on a chain that started on fee rule 3 and to run twice.
func (k Keeper) MigrateFeeRuleV3(ctx context.Context) error {
	current, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if current.Fee.FeeRuleVersion == types.TaskFeeRuleVersionV3 {
		return nil
	}
	params := current.WithFeeRuleV3()
	if err := params.Validate(); err != nil {
		return errorsmod.Wrap(err, "fee rule 3 migration: the live params body does not validate under fee rule 3")
	}
	meta, err := k.GetTaskParamsMeta(ctx)
	if err != nil {
		return err
	}
	return k.writeParamsVersion(ctx, meta, current, params)
}
