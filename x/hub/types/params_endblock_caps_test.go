package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Every per-block limit of the dispatch weight group is a share of the global
// EndBlock budget, like the other EndBlock processors' limits.
func TestDispatchWeightPerBlockLimitsFitTheEndBlockBudget(t *testing.T) {
	require.NoError(t, validateEndBlockCaps(DefaultHubParams()))
	for name, set := range map[string]func(*HubParamsV2, uint32){
		"waitlist scan":  func(p *HubParamsV2, v uint32) { p.DispatchWeight.MaxCandidateSlotWaitlistScanPerRelease = v },
		"jail migration": func(p *HubParamsV2, v uint32) { p.DispatchWeight.MaxJailMigrationItemsPerBlock = v },
		"idle exit":      func(p *HubParamsV2, v uint32) { p.DispatchWeight.MaxIdleExitItemsPerBlock = v },
	} {
		p := DefaultHubParams()
		set(&p, p.QueryEvent.MaxEndblockVisitedItemsTotal)
		require.NoError(t, validateEndBlockCaps(p), name)
		set(&p, p.QueryEvent.MaxEndblockVisitedItemsTotal+1)
		require.ErrorContains(t, validateEndBlockCaps(p), "global EndBlock visited budget", name)
	}
}
