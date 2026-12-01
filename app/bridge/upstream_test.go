package bridge

import (
	"strings"
	"testing"

	storetypes "cosmossdk.io/store/types"
	"github.com/cosmos/cosmos-sdk/codec"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/bcp-innovations/hyperlane-cosmos/util"
	ismkeeper "github.com/bcp-innovations/hyperlane-cosmos/x/core/01_interchain_security/keeper"
	ismtypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/01_interchain_security/types"
	corekeeper "github.com/bcp-innovations/hyperlane-cosmos/x/core/keeper"
	coretypes "github.com/bcp-innovations/hyperlane-cosmos/x/core/types"
	warpkeeper "github.com/bcp-innovations/hyperlane-cosmos/x/warp/keeper"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

// The adapter reads through the real upstream keeper: the ISM BridgeAdmin
// creates must come back with the members and threshold it was created with,
// and an ISM of another type must not read as a multisig.
func TestUpstreamAdapterReadsTheStoredIsm(t *testing.T) {
	key := storetypes.NewKVStoreKey(coretypes.ModuleName)
	ctx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("transient_test")).Ctx
	registry := codectypes.NewInterfaceRegistry()
	ismtypes.RegisterInterfaces(registry)
	coretypes.RegisterInterfaces(registry)
	addresses := addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix())
	gov, err := addresses.BytesToString(authtypes.NewModuleAddress("gov"))
	require.NoError(t, err)
	core := corekeeper.NewKeeper(codec.NewProtoCodec(registry), addresses, runtime.NewKVStoreService(key), gov, nil)
	adapter := NewUpstreamAdapter(&core, warpkeeper.Keeper{})

	validators := [][]byte{bytesOf(0x11, 20), bytesOf(0x22, 20), bytesOf(0x33, 20), bytesOf(0x44, 20)}
	id, err := NewBridgeAdmin(&core).CreateMessageIDMultisigISM(ctx, gov, validators, 3)
	require.NoError(t, err)
	facts, err := adapter.IsmFacts(ctx, id)
	require.NoError(t, err)
	require.Equal(t, hubIsm(gov, validators, 3), facts)

	noop, err := ismkeeper.NewMsgServerImpl(&core.IsmKeeper).CreateNoopIsm(ctx, &ismtypes.MsgCreateNoopIsm{Creator: gov})
	require.NoError(t, err)
	facts, err = adapter.IsmFacts(ctx, noop.Id.Bytes())
	require.NoError(t, err)
	require.False(t, facts.MessageIDMultisig)

	_, err = adapter.IsmFacts(ctx, util.CreateMockHexAddress("missing", 9).Bytes())
	require.Error(t, err)
}

func hubIsm(owner string, validators [][]byte, threshold uint32) hubtypes.BridgeUpstreamIsm {
	return hubtypes.BridgeUpstreamIsm{MessageIDMultisig: true, Owner: owner, Validators: validators, Threshold: threshold}
}

// The adapter must hand the guard the members upstream verification actually
// uses, in stored order, and refuse anything it cannot project faithfully.
func TestIsmFactsFromModule(t *testing.T) {
	id := util.CreateMockHexAddress("ism", 1)
	first, second := bytesOf(0x11, 20), bytesOf(0x22, 20)
	multisig := func() *ismtypes.MessageIdMultisigISM {
		return &ismtypes.MessageIdMultisigISM{
			Id: id, Owner: "gov",
			Validators: []string{util.EncodeEthHex(first), util.EncodeEthHex(second)},
			Threshold:  2,
		}
	}

	facts, err := ismFactsFromModule(id, multisig())
	require.NoError(t, err)
	require.True(t, facts.MessageIDMultisig)
	require.Equal(t, "gov", facts.Owner)
	require.Equal(t, [][]byte{first, second}, facts.Validators)
	require.Equal(t, uint32(2), facts.Threshold)

	// Upstream lowercases the stored string before matching, so upper-case hex
	// still names a live member.
	upper := multisig()
	upper.Validators[0] = "0x" + strings.ToUpper(upper.Validators[0][2:])
	facts, err = ismFactsFromModule(id, upper)
	require.NoError(t, err)
	require.Equal(t, first, facts.Validators[0])

	// Any other ISM type is reported as such, never as an empty multisig.
	for name, ism := range map[string]ismtypes.HyperlaneInterchainSecurityModule{
		"merkle root multisig": &ismtypes.MerkleRootMultisigISM{Id: id, Owner: "gov", Validators: multisig().Validators, Threshold: 2},
		"routing":              &ismtypes.RoutingISM{Id: id, Owner: "gov"},
		"noop":                 &ismtypes.NoopISM{Id: id, Owner: "gov"},
	} {
		facts, err := ismFactsFromModule(id, ism)
		require.NoError(t, err, name)
		require.False(t, facts.MessageIDMultisig, name)
	}

	for name, mutate := range map[string]func(*ismtypes.MessageIdMultisigISM){
		"different stored id": func(m *ismtypes.MessageIdMultisigISM) { m.Id = util.CreateMockHexAddress("ism", 2) },
		"no 0x prefix":        func(m *ismtypes.MessageIdMultisigISM) { m.Validators[0] = m.Validators[0][2:] },
		"not hex":             func(m *ismtypes.MessageIdMultisigISM) { m.Validators[0] = "0x" + strings.Repeat("zz", 20) },
		"raw32 validator":     func(m *ismtypes.MessageIdMultisigISM) { m.Validators[0] = util.EncodeEthHex(bytesOf(0x11, 32)) },
	} {
		t.Run(name, func(t *testing.T) {
			ism := multisig()
			mutate(ism)
			_, err := ismFactsFromModule(id, ism)
			require.Error(t, err)
		})
	}
}
