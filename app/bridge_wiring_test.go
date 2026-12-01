package app

import (
	"testing"

	hlwarptypes "github.com/bcp-innovations/hyperlane-cosmos/x/warp/types"
	"github.com/stretchr/testify/require"
)

// The decorated MsgRemoteTransfer boundary exists only if the warp module the
// app mounts is the wrapper, not the upstream AppModule.
func TestWarpModuleIsMountedWithTheOutboundBoundary(t *testing.T) {
	app := bootAppMinimal(t)
	_, ok := app.ModuleManager.Modules[hlwarptypes.ModuleName].(bridgeWarpModule)
	require.True(t, ok, "warp is mounted as %T", app.ModuleManager.Modules[hlwarptypes.ModuleName])
}

// warp is registered outside the app config, so x/upgrade's depinject-built
// version map does not see it. If InitChain records no warp version, the first
// upgrade treats warp as a new module and re-runs its default InitGenesis.
func TestInitChainRecordsTheWarpModuleVersion(t *testing.T) {
	app := bootAppMinimal(t)
	versions, err := app.UpgradeKeeper.GetModuleVersionMap(app.NewContext(true))
	require.NoError(t, err)
	want := app.ModuleManager.GetVersionMap()
	require.Contains(t, versions, hlwarptypes.ModuleName)
	require.Equal(t, want, versions)
}
