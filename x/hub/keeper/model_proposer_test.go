package keeper_test

import (
	"bytes"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
)

// The model revenue payee of a task is the registrant of its model; a model
// that is not registered has none.
func TestGetModelProposerAddressReturnsTheRegistrant(t *testing.T) {
	f := initFixture(t)
	modelID := bytes.Repeat([]byte{0x4d}, 32)
	registrant := sdk.AccAddress(bytes.Repeat([]byte{0x6a}, 20)).String()
	require.NoError(t, f.keeper.Model.Set(f.ctx, modelID, types.ModelState{ModelId: modelID, ProposerAddress: registrant, LatestProfileVersion: 1}))

	got, err := f.keeper.GetModelProposerAddress(sdk.UnwrapSDKContext(f.ctx), modelID)
	require.NoError(t, err)
	require.Equal(t, registrant, got)

	_, err = f.keeper.GetModelProposerAddress(sdk.UnwrapSDKContext(f.ctx), bytes.Repeat([]byte{0x4e}, 32))
	require.Error(t, err)
	_, err = f.keeper.GetModelProposerAddress(sdk.UnwrapSDKContext(f.ctx), []byte{0x4d})
	require.Error(t, err, "a model id must be raw Hash32")
}
