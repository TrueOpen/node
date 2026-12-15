package keeper

import "context"

// IsActiveTaskBuilderService reports whether submitter is the current service
// address of a Task Builder in the BuilderSet in force at this height: the
// authority every V1 Builder message (records, receipt batches, material
// attestations, heartbeats, outages, probes) is admitted under
// (dispatchSubmitterAuthority). The ante handler uses it to decide whether a
// Builder transaction may carry no fee; the message itself is still checked by
// its own handler.
func (k Keeper) IsActiveTaskBuilderService(ctx context.Context, submitter string) bool {
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return false
	}
	_, err = k.dispatchSubmitterAuthority(ctx, submitter, height)
	return err == nil
}
