package app

import (
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// WithFeeRuleV4 is the upgrade step that moves a fee rule 3 chain to fee rule
// 4 (the protocol fee split) with the recommended rates, as a new task params
// version. Tasks admitted before it settle under the rule they were admitted
// under.
//
// It is deliberately not part of plannedUpgrades: a running fee rule 3 network
// (the testnet) stays on fee rule 3, and a new network selects fee rule 4 in
// its genesis. A future migration plan may name it in its afterMigrations.
func (app *App) WithFeeRuleV4() func(ctx sdk.Context) error {
	return func(ctx sdk.Context) error {
		if err := app.TaskKeeper.MigrateFeeRuleV4(ctx); err != nil {
			return err
		}
		return app.TaskKeeper.EnsureParamsVersionInvariant(ctx)
	}
}
