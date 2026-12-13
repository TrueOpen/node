//go:build !c4integ

package module

import "github.com/TrueOpen/node/x/task/keeper"

// bindV1AuditHooks binds C2's consequences with the inert Verifier panel
// stand-in. MarkV1AuditWired is not called, so the V1 switch stays refused
// until C3 is wired.
func bindV1AuditHooks(k keeper.Keeper) {
	k.SetV1AuditHooks(keeper.NewV1ConsequenceHooks(k, keeper.NoopV1PanelHooks{}))
}
