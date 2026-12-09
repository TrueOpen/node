package app

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	upgradetypes "cosmossdk.io/x/upgrade/types"
	abci "github.com/cometbft/cometbft/abci/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
)

// ScheduleUpgradeEnv names the environment variable that makes a node enter a
// registered upgrade at one exact block height without a governance proposal.
// Its value is "<upgrade name>@<height>".
const ScheduleUpgradeEnv = "TRUEOPEN_SCHEDULE_UPGRADE"

// scheduledUpgrade is a registered upgrade that must start at one height.
type scheduledUpgrade struct {
	name   string
	height int64
}

// parseScheduledUpgrade reads "<name>@<height>". An empty value means no
// upgrade is scheduled. A value that is set but cannot be used is an error: a
// validator that silently ignored it would not enter the upgrade with the
// others and would fork away at that height.
func parseScheduledUpgrade(value string) (*scheduledUpgrade, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	name, heightText, ok := strings.Cut(value, "@")
	if !ok || name == "" || heightText == "" {
		return nil, fmt.Errorf("%s must look like <upgrade name>@<height>, got %q", ScheduleUpgradeEnv, value)
	}
	height, err := strconv.ParseInt(heightText, 10, 64)
	if err != nil || height <= 0 {
		return nil, fmt.Errorf("%s height must be a positive integer, got %q", ScheduleUpgradeEnv, heightText)
	}
	return &scheduledUpgrade{name: name, height: height}, nil
}

// wireScheduledUpgrade makes block `height` schedule the upgrade for itself
// before the upgrade module's PreBlocker looks at the plan, so the standard
// module migrations and handler run in that same block. The trigger depends
// only on the block height and on the chain state (an upgrade that is already
// done is never scheduled again), so every validator that carries the same
// value reaches the same state.
//
// Every validator must carry the same value, and the previous binary must stop
// at the block before it (halt-height). Without the value a node applies a
// different state at that height and halts on an app hash mismatch.
func (app *App) wireScheduledUpgrade(spec *scheduledUpgrade) {
	if spec == nil {
		return
	}
	app.scheduledUpgrade = spec
	inherited := app.App.BaseApp.PreBlocker()
	app.App.BaseApp.SetPreBlocker(func(ctx sdk.Context, req *abci.RequestFinalizeBlock) (*sdk.ResponsePreBlock, error) {
		if err := app.scheduleUpgradeAtHeight(ctx, spec); err != nil {
			return nil, err
		}
		if inherited == nil {
			return &sdk.ResponsePreBlock{}, nil
		}
		return inherited(ctx, req)
	})
}

// scheduleUpgradeAtHeight stores the plan when ctx is the block the upgrade is
// meant to start at and the upgrade has not been applied yet.
func (app *App) scheduleUpgradeAtHeight(ctx sdk.Context, spec *scheduledUpgrade) error {
	if ctx.BlockHeight() != spec.height {
		return nil
	}
	done, err := app.UpgradeKeeper.GetDoneHeight(ctx, spec.name)
	if err != nil {
		return fmt.Errorf("scheduled upgrade %q: read done height: %w", spec.name, err)
	}
	if done != 0 {
		return nil
	}
	if err := app.UpgradeKeeper.ScheduleUpgrade(ctx, upgradetypes.Plan{Name: spec.name, Height: spec.height}); err != nil {
		return fmt.Errorf("scheduled upgrade %q: %w", spec.name, err)
	}
	return nil
}

// scheduledUpgradeAtNextBlock returns the plan of ScheduleUpgradeEnv when it
// starts in the next block and is not done. The hook stores that plan only
// inside its own block, so the startup checks at the block before learn it
// here, as they would learn a plan that governance stored.
func (app *App) scheduledUpgradeAtNextBlock(ctx sdk.Context) (upgradetypes.Plan, bool, error) {
	spec := app.scheduledUpgrade
	if spec == nil || ctx.BlockHeight()+1 != spec.height {
		return upgradetypes.Plan{}, false, nil
	}
	done, err := app.UpgradeKeeper.GetDoneHeight(ctx, spec.name)
	if err != nil {
		return upgradetypes.Plan{}, false, fmt.Errorf("scheduled upgrade %q: read done height: %w", spec.name, err)
	}
	if done != 0 {
		return upgradetypes.Plan{}, false, nil
	}
	return upgradetypes.Plan{Name: spec.name, Height: spec.height}, true, nil
}

// scheduledUpgradeFromEnv reads ScheduleUpgradeEnv.
func scheduledUpgradeFromEnv() (*scheduledUpgrade, error) {
	return parseScheduledUpgrade(os.Getenv(ScheduleUpgradeEnv))
}
