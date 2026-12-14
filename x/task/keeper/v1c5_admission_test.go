package keeper

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// C5 code audit round 1, C5-1: a refusal report counts only for a probe order
// the chain itself would have admitted at its issue height. These cases run
// the real admission on the dispatch fixture, which holds a real session.
func TestV1C5ProbeOrderAdmission(t *testing.T) {
	at := func(f *dispatchFixture, height int64) {
		f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(height))
	}
	params := func(t *testing.T, f *dispatchFixture) types.TaskParamsV1 {
		p, err := f.keeper.Params.Get(f.ctx)
		require.NoError(t, err)
		return p
	}
	admit := func(t *testing.T, f *dispatchFixture, signed types.SignedOrderV2, ticket *types.DispatchTicketV1) error {
		return f.keeper.v1ProbeOrderAdmission(f.ctx, signed, ticket, params(t, f), signed.Order.EarliestSubmitHeight)
	}
	fresh := func(t *testing.T) (*dispatchFixture, types.SignedOrderV2, *types.DispatchTicketV1) {
		f := newDispatchFixture(t)
		stream, err := f.keeper.ReadStream(f.ctx, f.sessionID)
		require.NoError(t, err)
		settled := max(stream.BoundChangeHeight, stream.SessionKeySetHeight)
		at(f, int64(settled+params(t, f).Dispatch.RecordDeadlineBlocks+5))
		signed := f.signedOrder(t, 0, f.delegateKey)
		return f, signed, f.entry(t, signed, f.hub.builders[0]).WinnerTicket
	}

	t.Run("an admissible order", func(t *testing.T) {
		f, signed, ticket := fresh(t)
		require.NoError(t, admit(t, f, signed, ticket))
	})
	t.Run("signed by a key that is not the session's", func(t *testing.T) {
		f, _, _ := fresh(t)
		signed := f.signedOrder(t, 0, secp.PrivKeyFromBytes(bytes32(0x77)))
		require.Error(t, admit(t, f, signed, f.entry(t, signed, f.hub.builders[0]).WinnerTicket))
	})
	t.Run("another BuilderSet", func(t *testing.T) {
		f, signed, _ := fresh(t)
		order := signed.Order
		order.BuilderSetHash = bytes32(0x45)
		resigned := signDispatchOrder(t, order, f.delegateKey)
		require.Error(t, admit(t, f, resigned, f.entry(t, resigned, f.hub.builders[0]).WinnerTicket))
	})
	t.Run("a stale binding generation", func(t *testing.T) {
		f, signed, ticket := fresh(t)
		ticket.BoundChangeHeight++
		require.Error(t, admit(t, f, signed, ticket))
	})
	t.Run("a session bound to another Builder", func(t *testing.T) {
		f, signed, ticket := fresh(t)
		ticket.BuilderAddress = f.hub.builders[1]
		require.Error(t, admit(t, f, signed, ticket))
	})
	t.Run("issued right after the session changed", func(t *testing.T) {
		f := newDispatchFixture(t)
		signed := f.signedOrder(t, 0, f.delegateKey)
		require.ErrorContains(t, admit(t, f, signed, f.entry(t, signed, f.hub.builders[0]).WinnerTicket), "record_deadline_blocks")
	})
	t.Run("an expired order", func(t *testing.T) {
		f, signed, ticket := fresh(t)
		require.Error(t, f.keeper.v1ProbeOrderAdmission(f.ctx, signed, ticket, params(t, f), signed.Order.OrderExpireHeight+1))
	})
	t.Run("the BuilderSet changed between the issue and the report (N1)", func(t *testing.T) {
		f, signed, ticket := fresh(t)
		issued := signed.Order.EarliestSubmitHeight
		require.NoError(t, admit(t, f, signed, ticket), "admissible while the set holds")
		f.keeper.hubKeeper = c5ChangingSetHub{dispatchTestHub: f.hub, changeAt: issued + 2}
		at(f, int64(issued+2))
		require.ErrorContains(t, admit(t, f, signed, ticket), "BuilderSet changed")
	})
	t.Run("the session key expires within the record deadline (N1)", func(t *testing.T) {
		f := newDispatchFixture(t)
		stream, err := f.keeper.ReadStream(f.ctx, f.sessionID)
		require.NoError(t, err)
		deadline := params(t, f).Dispatch.RecordDeadlineBlocks
		at(f, int64(stream.SessionKeyExpiryHeight-deadline+1))
		signed := f.signedOrder(t, 0, f.delegateKey)
		require.ErrorContains(t, admit(t, f, signed, f.entry(t, signed, f.hub.builders[0]).WinnerTicket), "session key expires")
		// The owner's own signature has no key to expire.
		owner := f.signedOrder(t, 0, f.ownerKey)
		require.NoError(t, admit(t, f, owner, f.entry(t, owner, f.hub.builders[0]).WinnerTicket))
	})
	t.Run("a task that already has a dispatch record", func(t *testing.T) {
		f, signed, ticket := fresh(t)
		entry := f.entry(t, signed, f.hub.builders[0])
		response, err := NewMsgServerImpl(f.keeper).RecordDispatch(f.ctx, &types.MsgRecordDispatch{SubmitterAddress: f.hub.builders[0], Entries: []*types.DispatchRecordEntryV1{dispatchEntryItem(entry)}})
		require.NoError(t, err)
		require.Equal(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, response.Results[0].Status)
		require.ErrorContains(t, admit(t, f, signed, ticket), "dispatch record")
	})
}

// c5ChangingSetHub serves another BuilderSet from changeAt on.
type c5ChangingSetHub struct {
	*dispatchTestHub
	changeAt uint64
}

func (h c5ChangingSetHub) GetBuilderSetForHeight(ctx sdk.Context, height uint64) (hubtypes.BuilderSetState, error) {
	set, err := h.dispatchTestHub.GetBuilderSetForHeight(ctx, height)
	if height >= h.changeAt {
		set.BuilderSetId, set.BuilderSetHash = "dispatch-test-set-2", bytes32(0x46)
	}
	return set, err
}
