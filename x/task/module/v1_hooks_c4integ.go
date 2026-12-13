//go:build c4integ

package module

import "github.com/TrueOpen/node/x/task/keeper"

// c4IntegHooks is the C4 integration-test stand-in for C3 (build tag
// c4integ only; never in a release build): it lets the V1 switch open so a
// local stack can run sample -> upload -> receipt -> lock -> download. It does
// NOT conclude every sampled task; sampled tasks stay open until the life cap.
type c4IntegHooks struct {
	keeper.V1ConsequenceHooks
}

func (c4IntegHooks) ConcludesEverySampledTask() {}

func bindV1AuditHooks(k keeper.Keeper) {
	k.SetV1AuditHooks(c4IntegHooks{keeper.NewV1ConsequenceHooks(k, keeper.NoopV1PanelHooks{})})
	if err := k.MarkV1AuditWired(); err != nil {
		panic(err)
	}
}
