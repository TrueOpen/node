package app

import (
	"errors"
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
// Its value is "<upgrade name>@<height>". Permitted strictly on allowlisted
// non-mainnet chain IDs.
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

// validateScheduledUpgradeStartup enforces startup-time safety rules for
// TRUEOPEN_SCHEDULE_UPGRADE (S-05 & F-10):
//  1. Forbidden on mainnet chain IDs (when chainID is already configured).
//  2. Upgrade plan name must be registered in UpgradeKeeper.HasHandler.
//  3. Must not conflict with an existing on-disk upgrade-info.json.
func (app *App) validateScheduledUpgradeStartup(chainID string, diskInfo upgradetypes.Plan) error {
	spec := app.scheduledUpgrade
	if spec == nil {
		return nil
	}
	if chainID != "" && IsMainnetChainID(chainID) {
		return fmt.Errorf("%s is forbidden on mainnet chain %q (all mainnet upgrades require on-chain governance)", ScheduleUpgradeEnv, chainID)
	}
	if !app.UpgradeKeeper.HasHandler(spec.name) {
		return fmt.Errorf("%s names unregistered upgrade plan %q (no UpgradeHandler registered)", ScheduleUpgradeEnv, spec.name)
	}
	if diskInfo.Name != "" && (diskInfo.Name != spec.name || diskInfo.Height != spec.height) {
		return fmt.Errorf(
			"on-disk upgrade-info.json (%s@%d) conflicts with %s (%s@%d); remove stale upgrade-info.json or align %s",
			diskInfo.Name, diskInfo.Height, ScheduleUpgradeEnv, spec.name, spec.height, ScheduleUpgradeEnv,
		)
	}
	return nil
}

// validateScheduledUpgradeState enforces loaded-state safety rules for
// TRUEOPEN_SCHEDULE_UPGRADE once the commit multistore is loaded (S-05):
//  1. Forbidden on mainnet chain IDs.
//  2. Upgrade plan name must be registered in UpgradeKeeper.HasHandler.
//  3. Must not overwrite an existing different governance upgrade plan.
func (app *App) validateScheduledUpgradeState(ctx sdk.Context) error {
	spec := app.scheduledUpgrade
	if spec == nil {
		return nil
	}
	if IsMainnetChainID(ctx.ChainID()) {
		return fmt.Errorf("%s is forbidden on mainnet chain %q (all mainnet upgrades require on-chain governance)", ScheduleUpgradeEnv, ctx.ChainID())
	}
	if !app.UpgradeKeeper.HasHandler(spec.name) {
		return fmt.Errorf("%s names unregistered upgrade plan %q (no UpgradeHandler registered)", ScheduleUpgradeEnv, spec.name)
	}
	existing, err := app.UpgradeKeeper.GetUpgradePlan(ctx)
	if err == nil {
		if existing.Name != spec.name || existing.Height != spec.height {
			return fmt.Errorf(
				"%s (%s@%d) refuses to overwrite existing scheduled governance upgrade plan (%s@%d)",
				ScheduleUpgradeEnv, spec.name, spec.height, existing.Name, existing.Height,
			)
		}
	} else if !errors.Is(err, upgradetypes.ErrNoUpgradePlanFound) {
		return fmt.Errorf("read existing upgrade plan for %s validation: %w", ScheduleUpgradeEnv, err)
	}
	return nil
}

// wireScheduledUpgrade makes block `height` schedule the upgrade for itself
// before the upgrade module's PreBlocker looks at the plan, so the standard
// module migrations and handler run in that same block.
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
	if spec == nil {
		return nil
	}
	if IsMainnetChainID(ctx.ChainID()) {
		return fmt.Errorf("%s is forbidden on mainnet chain %q (all mainnet upgrades require on-chain governance)", ScheduleUpgradeEnv, ctx.ChainID())
	}
	if ctx.BlockHeight() != spec.height {
		return nil
	}
	if !app.UpgradeKeeper.HasHandler(spec.name) {
		return fmt.Errorf("scheduled upgrade %q: %s names unregistered upgrade plan", spec.name, ScheduleUpgradeEnv)
	}
	done, err := app.UpgradeKeeper.GetDoneHeight(ctx, spec.name)
	if err != nil {
		return fmt.Errorf("scheduled upgrade %q: read done height: %w", spec.name, err)
	}
	if done != 0 {
		return nil
	}
	existing, err := app.UpgradeKeeper.GetUpgradePlan(ctx)
	if err == nil {
		if existing.Name == spec.name && existing.Height == spec.height {
			return nil
		}
		return fmt.Errorf(
			"scheduled upgrade %q: %s (%s@%d) refuses to overwrite existing scheduled governance upgrade plan (%s@%d)",
			spec.name, ScheduleUpgradeEnv, spec.name, spec.height, existing.Name, existing.Height,
		)
	} else if !errors.Is(err, upgradetypes.ErrNoUpgradePlanFound) {
		return fmt.Errorf("scheduled upgrade %q: read existing upgrade plan: %w", spec.name, err)
	}
	if err := app.UpgradeKeeper.ScheduleUpgrade(ctx, upgradetypes.Plan{Name: spec.name, Height: spec.height}); err != nil {
		return fmt.Errorf("scheduled upgrade %q: %w", spec.name, err)
	}
	return nil
}

// scheduledUpgradeAtNextBlock returns the plan of ScheduleUpgradeEnv when it
// starts in the next block and is not done.
func (app *App) scheduledUpgradeAtNextBlock(ctx sdk.Context) (upgradetypes.Plan, bool, error) {
	spec := app.scheduledUpgrade
	if spec == nil {
		return upgradetypes.Plan{}, false, nil
	}
	if err := app.validateScheduledUpgradeState(ctx); err != nil {
		return upgradetypes.Plan{}, false, err
	}
	if ctx.BlockHeight()+1 != spec.height {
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
