package app

import (
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// ParamsTuneUpgradeName is the upgrade that applies the retuned stock values to
// a running chain without a governance proposal. It changes three parameters
// and no state shape, so it has no module migration.
const ParamsTuneUpgradeName = "params-tune-1"

// The values the stock Genesis seeds carry since node PR #49. A chain started
// from the seed has them already; a running chain gets them here.
const (
	tunedObjectiveForgerySlashBps          uint32 = 30
	tunedChallengeOpenBond                 uint64 = 100000
	tunedMaxOrderSequencesPerActiveSession uint32 = 65536
)

// tuneParams changes three parameters through the same Msg servers a passed
// governance proposal would call, with the governance module account as the
// authority. Every check of those servers still runs: the whole-params
// replacement, the expected_version check, the genesis-only and runtime-
// immutable field guards and the cross-module safety windows. A change they
// refuse fails the upgrade and halts the chain at that height instead of
// writing a parameter set they would not accept.
//
// It reads the live parameters and changes only the three fields, so nothing
// else the chain was tuned to is lost. A parameter set that already holds the
// value is left alone and keeps its version.
func (app *App) tuneParams(ctx sdk.Context) error {
	authority := authtypes.NewModuleAddress(govtypes.ModuleName).String()
	if err := app.tuneHubParams(ctx, authority); err != nil {
		return fmt.Errorf("hub params: %w", err)
	}
	if err := app.tuneTaskParams(ctx, authority); err != nil {
		return fmt.Errorf("task params: %w", err)
	}
	return nil
}

func (app *App) tuneHubParams(ctx sdk.Context, authority string) error {
	current, err := app.HubKeeper.Params.Get(ctx)
	if err != nil {
		return err
	}
	next := current
	next.Service.ObjectiveForgerySlashBps = tunedObjectiveForgerySlashBps
	if next.Equal(current) {
		return nil
	}
	meta, err := app.HubKeeper.GetHubParamsMeta(ctx)
	if err != nil {
		return err
	}
	return app.execAsAuthority(ctx, &hubtypes.MsgUpdateHubParams{
		ExpectedVersion: meta.ParamsVersion,
		Params:          next,
		Authority:       authority,
	})
}

func (app *App) tuneTaskParams(ctx sdk.Context, authority string) error {
	current, err := app.TaskKeeper.Params.Get(ctx)
	if err != nil {
		return err
	}
	next := current
	next.Challenge.ChallengeOpenBond = shared.NewAmount(tunedChallengeOpenBond)
	next.Session.MaxOrderSequencesPerActiveSession = tunedMaxOrderSequencesPerActiveSession
	if next.Equal(current) {
		return nil
	}
	meta, err := app.TaskKeeper.GetTaskParamsMeta(ctx)
	if err != nil {
		return err
	}
	return app.execAsAuthority(ctx, &tasktypes.MsgUpdateTaskParams{
		ExpectedVersion: meta.ParamsVersion,
		Params:          next,
		Authority:       authority,
	})
}

// execAsAuthority runs a Msg through the application's Msg service router, the
// path a governance proposal takes.
func (app *App) execAsAuthority(ctx sdk.Context, msg sdk.Msg) error {
	handler := app.MsgServiceRouter().Handler(msg)
	if handler == nil {
		return fmt.Errorf("no handler for %s", sdk.MsgTypeURL(msg))
	}
	if _, err := handler(ctx, msg); err != nil {
		return fmt.Errorf("%s: %w", sdk.MsgTypeURL(msg), err)
	}
	return nil
}
