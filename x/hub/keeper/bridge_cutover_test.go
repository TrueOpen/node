package keeper_test

import (
	"bytes"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/keeper"
	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

var (
	nextBridgeIsmID          = bytes.Repeat([]byte{0x16}, 32)
	nextBridgeEvmIsmAddress  = bytes.Repeat([]byte{0x17}, 20)
	bridgeCutoverProposalID  = uint64(20)
	bridgeConfirmProposalID  = uint64(21)
	bridgeUnfreezeProposalID = uint64(22)
)

func acceptedBridgeAction(f *fixture, proposalID uint64) keeper.AcceptedGovernanceActionContext {
	return keeper.AcceptedGovernanceActionContext{
		AuthorityAddress: sdk.AccAddress(f.keeper.GetAuthority()).String(),
		ProposalID:       proposalID,
		Accepted:         true,
	}
}

// beginBridgeKeyRotation drives what the governance executor does for one
// RotateBridgeSigner + BeginBridgeCutover proposal: rotate the first signer,
// create the next ISM from the post-rotation rows, repoint the Mailbox at it,
// then run Begin. It returns the next signer set hash.
func beginBridgeKeyRotation(t *testing.T, f *fixture, upstream *matchingBridgeUpstream, operator string) []byte {
	t.Helper()
	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	current, err := f.keeper.BridgeSignerSet.Get(f.ctx)
	require.NoError(t, err)

	rotated := bridgeTestSigner(t, chainID, operator, 0x41, 2)
	require.NoError(t, f.keeper.ExecuteRotateBridgeSignerV1(f.ctx, acceptedBridgeAction(f, bridgeCutoverProposalID),
		types.RotateBridgeSignerV1{
			ProposalId: bridgeCutoverProposalID, TargetOperator: operator, ExpectedKeyVersion: 1,
			NextBridgeSignerAddressRaw20: rotated.BridgeSignerAddressRaw20,
			NextBridgeSignerPopSignature: rotated.PopSignature,
		}))

	next := bridgeIsmFromSignerRows(t, f)
	upstream.isms[string(nextBridgeIsmID)] = next
	upstream.mailbox.DefaultIsm = nextBridgeIsmID

	require.NoError(t, f.keeper.ExecuteBeginBridgeCutoverV1(f.ctx, acceptedBridgeAction(f, bridgeCutoverProposalID),
		types.BeginBridgeCutoverV1{
			ProposalId:           bridgeCutoverProposalID,
			ExpectedCurrentIsmId: current.LocalIsmId, ExpectedCurrentSignerSetHash: current.LocalSignerSetHash,
			NextSignerSet: next.Validators, NextThreshold: next.Threshold,
			EvmIngressPauseTxHash: bytes.Repeat([]byte{0x31}, 32), EvmIngressPauseBlockNumber: 20,
			EvmIngressPauseBlockHash: bytes.Repeat([]byte{0x32}, 32),
			Reason:                   types.BridgeCutoverReasonV1_BRIDGE_CUTOVER_REASON_V1_KEY_ROTATION,
		}, nextBridgeIsmID))
	cutover, err := f.keeper.BridgeCutover.Get(f.ctx)
	require.NoError(t, err)
	return cutover.NextSignerSetHash
}

func confirmBridgeKeyRotation(t *testing.T, f *fixture, nextHash []byte) {
	t.Helper()
	control, err := f.keeper.BridgeControl.Get(f.ctx)
	require.NoError(t, err)
	require.NoError(t, f.keeper.ExecuteConfirmBridgeCutoverV1(f.ctx, acceptedBridgeAction(f, bridgeConfirmProposalID),
		types.ConfirmBridgeCutoverV1{
			ProposalId: bridgeConfirmProposalID, CutoverProposalId: bridgeCutoverProposalID,
			ExpectedLocalIsmId: nextBridgeIsmID, ExpectedSignerSetHash: nextHash,
			EvmIsmAddress: nextBridgeEvmIsmAddress, EvmSignerSetHash: nextHash,
			EvmChainId: 1, EvmBlockNumber: 30, EvmBlockHash: bytes.Repeat([]byte{0x42}, 32),
			DeploymentManifestHash: control.DeploymentManifestHash,
			InflightManifestHash:   bytes.Repeat([]byte{0x43}, 32), InflightMessageCount: 0,
		}))
}

func bridgeStatus(t *testing.T, f *fixture) types.BridgeStatusViewV1 {
	t.Helper()
	response, err := keeper.NewQueryServerImpl(f.keeper).BridgeStatus(f.ctx, &types.QueryBridgeStatusRequest{})
	require.NoError(t, err)
	return response.Status
}

// Begin repoints the Mailbox at the next ISM but leaves BridgeSignerSet on the
// previous set until unfreeze. Every check that reads the live Mailbox must
// therefore follow the cutover row while PENDING, and the status must report
// the stage honestly: the live local ISM, the last confirmed EVM deployment,
// and I-BRIDGE-1 false until the EVM side is confirmed.
func TestBridgeCutoverQueriesBetweenBeginConfirmAndUnfreeze(t *testing.T) {
	f := initFixture(t)
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(5))
	installBridge(t, f, 1_000, 1_000)
	upstream := attachMatchingBridgeUpstream(t, f)
	previous, err := f.keeper.BridgeSignerSet.Get(f.ctx)
	require.NoError(t, err)

	active := bridgeStatus(t, f)
	require.True(t, active.InvariantBridge_1Ok)
	require.Equal(t, previous.LocalIsmId, active.LocalIsmId)

	nextHash := beginBridgeKeyRotation(t, f, upstream, hubAddress(t, 0xb0))
	require.NotEqual(t, previous.LocalSignerSetHash, nextHash)

	// Begin → Confirm.
	pending := bridgeStatus(t, f)
	require.Equal(t, types.BridgeLifecycleV1_BRIDGE_LIFECYCLE_V1_PENDING_EVM_CONFIRMATION, pending.Lifecycle)
	require.True(t, pending.Frozen)
	require.Equal(t, bridgeCutoverProposalID, pending.GetCutoverProposalId())
	require.Equal(t, nextBridgeIsmID, pending.LocalIsmId)
	require.Equal(t, nextHash, pending.LocalSignerSetHash)
	require.Equal(t, previous.ConfirmedEvmIsmAddress, pending.ConfirmedEvmIsmAddress)
	require.Equal(t, previous.ConfirmedEvmSignerSetHash, pending.ConfirmedEvmSignerSetHash)
	require.False(t, pending.InvariantBridge_1Ok, "the EVM side still verifies with the previous set")
	stored, err := f.keeper.BridgeSignerSet.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, previous.LocalIsmId, stored.LocalIsmId, "BridgeSignerSet is promoted only on unfreeze")

	_, err = f.keeper.PrepareBridgeTransfer(f.ctx, bridgeTransfer(keeper.BridgeInbound, 1, 0x11))
	require.ErrorContains(t, err, "frozen")
	require.ErrorContains(t, unfreezeBridge(t, f, bridgeUnfreezeProposalID,
		types.BridgeLifecycleV1_BRIDGE_LIFECYCLE_V1_PENDING_EVM_CONFIRMATION), "not confirmed")

	// Mid-cutover the live ISM is still checked member by member: the next id
	// carrying the pre-rotation members must not pass.
	next := upstream.isms[string(nextBridgeIsmID)]
	upstream.isms[string(nextBridgeIsmID)] = upstream.isms[string(previous.LocalIsmId)]
	require.ErrorContains(t, f.keeper.ValidateBridgeUpstream(f.ctx), "do not hash to the committed signer set")
	upstream.isms[string(nextBridgeIsmID)] = next

	// Confirm → Unfreeze.
	confirmBridgeKeyRotation(t, f, nextHash)
	confirmed := bridgeStatus(t, f)
	require.True(t, confirmed.Frozen)
	require.Equal(t, nextBridgeEvmIsmAddress, confirmed.ConfirmedEvmIsmAddress)
	require.Equal(t, nextHash, confirmed.ConfirmedEvmSignerSetHash)
	require.True(t, confirmed.InvariantBridge_1Ok)
	require.Equal(t, uint64(30), confirmed.GetEvmConfirmationBlockNumber())

	require.NoError(t, unfreezeBridge(t, f, bridgeUnfreezeProposalID,
		types.BridgeLifecycleV1_BRIDGE_LIFECYCLE_V1_PENDING_EVM_CONFIRMATION))
	thawed := bridgeStatus(t, f)
	require.Equal(t, types.BridgeLifecycleV1_BRIDGE_LIFECYCLE_V1_ACTIVE, thawed.Lifecycle)
	require.False(t, thawed.Frozen)
	require.Nil(t, thawed.XCutoverProposalId)
	require.Equal(t, nextBridgeIsmID, thawed.LocalIsmId)
	require.Equal(t, nextHash, thawed.ConfirmedEvmSignerSetHash)
	require.True(t, thawed.InvariantBridge_1Ok)
	require.NoError(t, runBridgeTransfer(t, f, bridgeTransfer(keeper.BridgeInbound, 1, 0x11)))
}

// Begin must re-read the ISM it repointed to. If the Mailbox ends up on an ISM
// whose members are not the next set, Begin fails and the proposal's cache —
// rotation, cutover row and freeze included — is discarded by x/gov.
func TestBridgeBeginCutoverRejectsAnIsmThatIsNotTheNextSet(t *testing.T) {
	f := initFixture(t)
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(5))
	installBridge(t, f, 1_000, 1_000)
	upstream := attachMatchingBridgeUpstream(t, f)
	current, err := f.keeper.BridgeSignerSet.Get(f.ctx)
	require.NoError(t, err)
	stale := upstream.isms[string(current.LocalIsmId)]

	operator := hubAddress(t, 0xb0)
	rotated := bridgeTestSigner(t, sdk.UnwrapSDKContext(f.ctx).ChainID(), operator, 0x41, 2)
	require.NoError(t, f.keeper.ExecuteRotateBridgeSignerV1(f.ctx, acceptedBridgeAction(f, bridgeCutoverProposalID),
		types.RotateBridgeSignerV1{
			ProposalId: bridgeCutoverProposalID, TargetOperator: operator, ExpectedKeyVersion: 1,
			NextBridgeSignerAddressRaw20: rotated.BridgeSignerAddressRaw20,
			NextBridgeSignerPopSignature: rotated.PopSignature,
		}))
	next := bridgeIsmFromSignerRows(t, f)
	// The new id exists but still carries the pre-rotation members.
	upstream.isms[string(nextBridgeIsmID)] = stale
	upstream.mailbox.DefaultIsm = nextBridgeIsmID

	err = f.keeper.ExecuteBeginBridgeCutoverV1(f.ctx, acceptedBridgeAction(f, bridgeCutoverProposalID),
		types.BeginBridgeCutoverV1{
			ProposalId:           bridgeCutoverProposalID,
			ExpectedCurrentIsmId: current.LocalIsmId, ExpectedCurrentSignerSetHash: current.LocalSignerSetHash,
			NextSignerSet: next.Validators, NextThreshold: next.Threshold,
			EvmIngressPauseTxHash: bytes.Repeat([]byte{0x31}, 32), EvmIngressPauseBlockNumber: 20,
			EvmIngressPauseBlockHash: bytes.Repeat([]byte{0x32}, 32),
			Reason:                   types.BridgeCutoverReasonV1_BRIDGE_CUTOVER_REASON_V1_KEY_ROTATION,
		}, nextBridgeIsmID)
	require.ErrorContains(t, err, "repointed local ISM")
}

// A chain exported mid-cutover carries the previous committed signer fields,
// the cutover row and the already-rotated signer rows. That document must
// re-import, round-trip to a fixed point, and pass the live upstream check
// against the next ISM, both before and after the EVM side is confirmed.
func TestBridgePendingCutoverGenesisRoundTrip(t *testing.T) {
	for _, confirm := range []bool{false, true} {
		name := "before confirm"
		if confirm {
			name = "after confirm"
		}
		t.Run(name, func(t *testing.T) {
			f := initFixture(t)
			f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(5))
			chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
			genesis := hubGenesisWithBridge(t, chainID)
			require.NoError(t, f.keeper.InitGenesis(f.ctx, *genesis))
			upstream := attachMatchingBridgeUpstream(t, f)
			nextHash := beginBridgeKeyRotation(t, f, upstream, genesis.ValidatorBridgeSigners[0].OperatorAddress)
			if confirm {
				confirmBridgeKeyRotation(t, f, nextHash)
			}

			exported, err := f.keeper.ExportGenesis(f.ctx)
			require.NoError(t, err)
			require.Equal(t, types.BridgeLifecycleV1_BRIDGE_LIFECYCLE_V1_PENDING_EVM_CONFIRMATION, exported.Bridge.Lifecycle)
			require.NotNil(t, exported.Bridge.Cutover)
			require.Equal(t, genesis.Bridge.LocalSignerSetHash, exported.Bridge.LocalSignerSetHash,
				"the committed fields keep the previous set until unfreeze")
			require.Equal(t, confirm, exported.Bridge.Cutover.XConfirmedEvmIsmAddress != nil)
			require.NoError(t, types.ValidateBridgeGenesis(chainID, exported.Bridge, exported.ValidatorBridgeSigners, exported.Params.Bridge))

			restarted := initFixture(t)
			restarted.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(restarted.ctx).WithBlockHeight(5))
			require.NoError(t, restarted.keeper.InitGenesis(restarted.ctx, *exported))
			reexported, err := restarted.keeper.ExportGenesis(restarted.ctx)
			require.NoError(t, err)
			require.True(t, proto.Equal(&exported.Bridge, &reexported.Bridge), "a second round trip must be a fixed point")

			// What InitChain runs once the Hyperlane modules have imported too.
			restartedUpstream := attachMatchingBridgeUpstream(t, restarted)
			restartedUpstream.mailbox.DefaultIsm = nextBridgeIsmID
			restartedUpstream.isms[string(nextBridgeIsmID)] = bridgeIsmFromSignerRows(t, restarted)
			require.NoError(t, restarted.keeper.ValidateBridgeUpstream(restarted.ctx))
			status := bridgeStatus(t, restarted)
			require.Equal(t, nextBridgeIsmID, status.LocalIsmId)
			require.Equal(t, confirm, status.InvariantBridge_1Ok)

			if confirm {
				require.NoError(t, unfreezeBridge(t, restarted, bridgeUnfreezeProposalID,
					types.BridgeLifecycleV1_BRIDGE_LIFECYCLE_V1_PENDING_EVM_CONFIRMATION))
			}
		})
	}
}

// The pending branch still binds every field it can: the rows must project
// onto the cutover's next set and the committed fields must agree with each
// other.
func TestBridgePendingCutoverGenesisRejectsInconsistentSets(t *testing.T) {
	f := initFixture(t)
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(5))
	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	genesis := hubGenesisWithBridge(t, chainID)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *genesis))
	upstream := attachMatchingBridgeUpstream(t, f)
	nextHash := beginBridgeKeyRotation(t, f, upstream, genesis.ValidatorBridgeSigners[0].OperatorAddress)
	confirmBridgeKeyRotation(t, f, nextHash)
	exported, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		mutate func(*types.GenesisState)
		want   string
	}{
		"rows are not the next set": {
			mutate: func(g *types.GenesisState) { g.ValidatorBridgeSigners = genesis.ValidatorBridgeSigners },
			want:   "next_signer_set_hash",
		},
		"next count disagrees with the rows": {
			mutate: func(g *types.GenesisState) { g.ValidatorBridgeSigners = g.ValidatorBridgeSigners[:3] },
			want:   "next_signer_count",
		},
		"committed sets disagree": {
			mutate: func(g *types.GenesisState) { g.Bridge.ConfirmedEvmSignerSetHash = bytes.Repeat([]byte{0x99}, 32) },
			want:   "I-BRIDGE-1",
		},
		"committed threshold not derived": {
			mutate: func(g *types.GenesisState) { g.Bridge.Threshold = 2 },
			want:   "derived",
		},
		"confirmed EVM set is not the next set": {
			mutate: func(g *types.GenesisState) {
				g.Bridge.Cutover.XConfirmedEvmSignerSetHash = &types.BridgeCutoverGenesisV1_ConfirmedEvmSignerSetHash{
					ConfirmedEvmSignerSetHash: bytes.Repeat([]byte{0x98}, 32),
				}
			},
			want: "confirmed_evm_signer_set_hash",
		},
		"thawed": {
			mutate: func(g *types.GenesisState) { g.Bridge.Frozen = false },
			want:   "must be frozen",
		},
	} {
		t.Run(name, func(t *testing.T) {
			document := proto.Clone(exported).(*types.GenesisState)
			tc.mutate(document)
			restarted := initFixture(t)
			require.ErrorContains(t, restarted.keeper.InitGenesis(restarted.ctx, *document), tc.want)
		})
	}
}

// I-BRIDGE-3 is a two-way pairing of bootstrap mode and genesis allocation,
// recomputed from state: the status reports it, Genesis refuses a broken pair,
// and unfreeze will not reopen a bridge that breaks it.
func TestBridgeBootstrapAllocationInvariant(t *testing.T) {
	for name, tc := range map[string]struct {
		mode      types.BridgeBootstrapModeV1
		allocated uint64
		ok        bool
	}{
		"disabled with allocation":  {types.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_DISABLED, 100, true},
		"disabled without":          {types.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_DISABLED, 0, false},
		"armed without allocation":  {types.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_ARMED, 0, true},
		"armed with allocation":     {types.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_ARMED, 100, false},
		"consumed without":          {types.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_CONSUMED, 0, true},
		"consumed with allocation":  {types.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_CONSUMED, 100, false},
		"unspecified mode, nothing": {types.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_UNSPECIFIED, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			err := types.RequireBridgeBootstrapAllocation(tc.mode, shared.NewAmount(tc.allocated))
			require.Equal(t, tc.ok, err == nil, "%v", err)

			// Status: same state, recomputed at query time. The bank holds the
			// allocation so I-BRIDGE-2 is not what decides the answer.
			f := initFixture(t)
			f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(5))
			installBridge(t, f, 1_000, 1_000)
			f.bank.add(bridgeHolder, bridgeTestDenom, tc.allocated)
			require.NoError(t, f.keeper.BridgeSupply.Set(f.ctx, types.BridgeSupplyState{
				GenesisAllocated: shared.NewAmount(tc.allocated), CumulativeBridgeMinted: shared.NewAmount(0),
				CumulativeBridgeBurned: shared.NewAmount(0),
			}))
			bootstrap, err := f.keeper.ReadBridgeBootstrapValue(f.ctx)
			require.NoError(t, err)
			bootstrap.Mode = tc.mode
			switch tc.mode {
			case types.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_CONSUMED:
				bootstrap.XConsumedHeight = &types.BridgeBootstrapState_ConsumedHeight{ConsumedHeight: 3}
			case types.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_ARMED:
			default:
				bootstrap = types.BridgeBootstrapState{Mode: tc.mode}
			}
			require.NoError(t, f.keeper.WriteBridgeBootstrapValue(f.ctx, bootstrap))
			status := bridgeStatus(t, f)
			require.True(t, status.InvariantBridge_2Ok)
			require.Equal(t, tc.ok, status.InvariantBridge_3Ok)

			unfreeze := unfreezeBridge(t, f, bridgeUnfreezeProposalID, types.BridgeLifecycleV1_BRIDGE_LIFECYCLE_V1_ACTIVE)
			if tc.ok {
				require.NoError(t, unfreeze)
			} else {
				require.ErrorContains(t, unfreeze, "I-BRIDGE-3")
			}
		})
	}
}

// Genesis enforces the same pairing. The shapes that only a running chain can
// produce (CONSUMED) are exercised as an export would carry them.
func TestBridgeGenesisRejectsABrokenBootstrapAllocationPair(t *testing.T) {
	chainID := sdk.UnwrapSDKContext(initFixture(t).ctx).ChainID()
	consumed := func(g *types.GenesisState) {
		g.Bridge.Bootstrap.Mode = types.BridgeBootstrapModeV1_BRIDGE_BOOTSTRAP_MODE_V1_CONSUMED
		g.Bridge.Bootstrap.XConsumedHeight = &types.BridgeBootstrapGenesisV1_ConsumedHeight{ConsumedHeight: 3}
	}
	allocate := func(g *types.GenesisState) { g.Bridge.Supply.GenesisAllocated = shared.NewAmount(100) }
	disable := func(g *types.GenesisState) { g.Bridge.Bootstrap = disabledBridgeBootstrapGenesis }

	for name, tc := range map[string]struct {
		mutations []func(*types.GenesisState)
		ok        bool
	}{
		"armed with zero allocation":    {nil, true},
		"consumed with zero allocation": {[]func(*types.GenesisState){consumed}, true},
		"disabled with an allocation":   {[]func(*types.GenesisState){disable, allocate}, true},
		"disabled with zero allocation": {[]func(*types.GenesisState){disable}, false},
		"armed with an allocation":      {[]func(*types.GenesisState){allocate}, false},
		"consumed with an allocation":   {[]func(*types.GenesisState){consumed, allocate}, false},
	} {
		t.Run(name, func(t *testing.T) {
			genesis := hubGenesisWithBridge(t, chainID)
			for _, mutate := range tc.mutations {
				mutate(genesis)
			}
			f := initFixture(t)
			allocated, err := shared.ParseAmount(genesis.Bridge.Supply.GenesisAllocated)
			require.NoError(t, err)
			f.bank.add(bridgeHolder, genesis.Bridge.Route.BusinessDenom, allocated)
			err = f.keeper.InitGenesis(f.ctx, *genesis)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "I-BRIDGE-3")
			}
		})
	}
}
