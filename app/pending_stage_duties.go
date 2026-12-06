package app

import (
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"
)

// The Hub keeps pending_stage_duty_count per Cortex operator; Task decides what
// it counts. Each accepted hand-raise acquires one duty, and the assignment,
// the panel draw or round close, or task cleanup releases it. The count is
// therefore derived from Task state, and these helpers rebuild or check it
// from that state with one rule.

// recountPendingStageDuties sets every pending_stage_duty_count to the
// hand-raises Task holds for that operator and returns the operators whose
// count changed.
func (app *App) recountPendingStageDuties(ctx sdk.Context) ([]string, error) {
	holds, err := app.TaskKeeper.PendingStageDutyHolds(ctx)
	if err != nil {
		return nil, err
	}
	return app.HubKeeper.ReconcilePendingStageDutyCounts(ctx, holds)
}

// reconcilePendingStageDuties recounts the pending stage duties and logs the
// operators whose count it changed.
func (app *App) reconcilePendingStageDuties(ctx sdk.Context, reason string) error {
	changed, err := app.recountPendingStageDuties(ctx)
	if err != nil {
		return err
	}
	if len(changed) != 0 {
		ctx.Logger().Info("pending stage duty counts recounted", "reason", reason, "operators", changed)
	}
	return nil
}

// ensurePendingStageDutyCounts refuses state whose pending_stage_duty_count
// differs from the hand-raises Task holds. It recounts in a discarded cache,
// so the check and the repair cannot disagree.
func (app *App) ensurePendingStageDutyCounts(ctx sdk.Context) error {
	cache, _ := ctx.CacheContext()
	changed, err := app.recountPendingStageDuties(cache)
	if err != nil {
		return err
	}
	if len(changed) != 0 {
		return fmt.Errorf("pending_stage_duty_count of %d Cortex operators does not match the hand-raises Task holds (first: %s)", len(changed), changed[0])
	}
	return nil
}
