package cmd

// V1 chain integration test, third part: probe orders (C2 probe roots and
// reveals, C5 refusal reports) on the same application and message entry as
// TestV1ChainIntegration.

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// probeLeaf is H_FIELDS_V1("TRUEOPEN_PROBE_LEAF_V2", chain_id, salt,
// input_hash, target_worker (bech32 bytes), model_id, uint32_be(kind)), the
// leaf the Builder commits before it issues a probe order. With a one-leaf
// tree the leaf is the root.
func (c *v1Chain) probeLeaf(salt, input []byte, worker string, kind tasktypes.ProbeKindV1) []byte {
	c.t.Helper()
	leaf, err := shared.NewCanonicalHashBuilderV1(tasktypes.V1ProbeLeafDomain).
		Raw([]byte(realPanelChainID), salt, input, []byte(worker), c.modelID, shared.Uint32BE(uint32(kind))).Sum()
	require.NoError(c.t, err)
	return leaf
}

func (c *v1Chain) commitProbeRoot(root []byte) uint64 {
	c.t.Helper()
	var response tasktypes.MsgCommitProbeBatchRootResponse
	c.mustExec(&tasktypes.MsgCommitProbeBatchRoot{SlotHeight: uint64(c.height), CommitmentRoot: root, SubmitterAddress: c.builders[0]}, &response)
	return response.RootId
}

func v1cSeqBytes(label string, n uint64) []byte {
	return realHash(label, binary.BigEndian.AppendUint64(nil, n))
}

// reportRefusal commits a probe root for one probe order to worker, issues
// the order in the next block and reports the Worker's INVALID_TICKET reject
// of it, with the Worker's standing handraise and the Builder's handraise
// root.
func (c *v1Chain) reportRefusal(session []byte, worker realOperator, sequence uint64) (*tasktypes.MsgReportProbeRefusalResponse, error) {
	t := c.t
	t.Helper()
	salt, input := v1cSeqBytes("probe-salt", sequence), v1cSeqBytes("probe-input", sequence)
	rootID := c.commitProbeRoot(c.probeLeaf(salt, input, worker.address, tasktypes.ProbeKindV1_PROBE_KIND_V1_ROUTINE))
	c.run(1)
	ctx := c.ctx()
	issued := uint64(c.height + 1)
	builder := c.builders[0]
	builderKey := v1cOperatorSecp(c.builderKeys[builder])
	binding, err := c.app.HubKeeper.GetCurrentServiceKey(ctx, shared.ParticipantTypeBuilder, builder)
	require.NoError(t, err)
	root := &tasktypes.SignedHandraiseRootV1{ChainId: realPanelChainID, BuilderAddress: builder, RootHeight: issued, RootVersion: sequence,
		LeafCount: 1, Root: v1cSeqBytes("handraise-root", sequence), ServiceAuthorizationNonce: binding.AuthorizationNonce}
	signDispatchMaterial(t, "task.v1.SignedHandraiseRootV1", root, builderKey, func(s []byte) { root.BuilderServiceSignature = s })
	rootDigest := dispatchDigest(t, "task.v1.SignedHandraiseRootV1", root)
	d := c.buildDispatch(c.users[0], session, worker, sequence, issued, input, rootDigest[:])
	ticketHash := dispatchDigest(t, "task.v1.DispatchTicketV1", d.ticket)
	workerNonce := c.nonce(ctx, worker)
	reject := &tasktypes.DispatchRejectV1{SchemaVersion: 1, ChainId: realPanelChainID, TaskId: d.taskID[:], TaskHash: d.taskHash[:],
		DispatchTicketHash: ticketHash[:], Member: d.ticket.Target, ServiceAuthorizationNonce: workerNonce,
		RejectReason: tasktypes.DispatchRejectReasonV1_DISPATCH_REJECT_REASON_V1_INVALID_TICKET}
	signDispatchMaterial(t, "task.v1.DispatchRejectV1", reject, v1cOperatorSecp(worker), func(s []byte) { reject.ServiceSignature = s })
	handraise := &tasktypes.StandingHandraiseV1{SchemaVersion: 1, ChainId: realPanelChainID, BuilderAddress: builder, Member: d.ticket.Target,
		Profiles: []*tasktypes.DispatchProfileV1{{ModelId: c.modelID, ProfileVersion: 1}}, FreeSlotCount: 1,
		IssuedHeight: issued - 1, ExpiryHeight: issued + 100, HandraiseNonce: sequence, ServiceAuthorizationNonce: workerNonce}
	signDispatchMaterial(t, "task.v1.StandingHandraiseV1", handraise, v1cOperatorSecp(worker), func(s []byte) { handraise.ServiceSignature = s })
	result, err := c.exec(&tasktypes.MsgReportProbeRefusal{StandingHandraise: handraise, ProbeTicket: d.ticket, RootId: rootID,
		ProbeKind: tasktypes.ProbeKindV1_PROBE_KIND_V1_ROUTINE, Salt: salt, WorkerReject: reject, SignedProbeOrder: &d.signed,
		BoundHandraiseRoot: root, SubmitterAddress: builder})
	if err != nil {
		return nil, err
	}
	var response tasktypes.MsgReportProbeRefusalResponse
	require.NoError(t, response.Unmarshal(result.MsgResponses[0].Value))
	return &response, nil
}

func TestV1ChainProbes(t *testing.T) {
	c := bootV1Chain(t)
	c.run(1)
	c.register()
	epochLength := c.app.HubKeeper.GetHubParams(c.ctx()).EpochLengthBlocks
	c.runUntil(int(2*epochLength), "the first epoch with a candidate pool", func() bool {
		pool, err := c.app.HubKeeper.CurrentCandidatePool.Get(c.ctx())
		return err == nil && pool.Epoch >= 1 && uint64(c.height+1) > pool.Epoch*epochLength
	})
	sessionA := c.openSessionFor(c.users[0])
	sessionB := c.openSessionFor(c.users[1])
	c.run(1)
	conserved := func() { c.t.Helper(); c.requireConserved(sessionA, sessionB) }

	// ---- R. an escalation probe that ends HARD_REJECT is revealed and confirms the cheat ----
	cheater := c.workers[1]
	first := c.sampledWithPanel(sessionA, cheater, false)
	c.attest(first)
	c.votePanel(first, c.allVotes(first, v1HardRejectVote()))
	c.runUntil(20, "the conclusion", func() bool { return c.concluded(first) })
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT, c.meta(first).Conclusion)
	// The probe order comes from the same session: without the reveal a same
	// session hard reject is no cheat.
	stream, err := c.app.TaskKeeper.ReadStream(c.ctx(), tasktypes.NewSessionStoreKey(sessionA))
	require.NoError(t, err)
	sequence := stream.NextExpectedSequence
	salt, input := v1cSeqBytes("escalation-salt", sequence), v1cSeqBytes("escalation-input", sequence)
	rootID := c.commitProbeRoot(c.probeLeaf(salt, input, cheater.address, tasktypes.ProbeKindV1_PROBE_KIND_V1_ESCALATION))
	c.run(1)
	probe, result := c.recordDispatch(c.users[0], c.buildDispatch(c.users[0], sessionA, cheater, sequence, uint64(c.height+1), input, nil))
	require.Equalf(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, result.Status, "probe dispatch %+v", result)
	c.run(1)
	c.receipt(probe)
	probeMeta := c.drawn(probe)
	require.True(t, probeMeta.Sampled)
	require.Equal(t, tasktypes.AuditTriggerKindV1_AUDIT_TRIGGER_KIND_V1_ESCALATION, probeMeta.TriggerKind)
	c.runUntil(10, "the panel", func() bool { return c.hasPanel(probe) })
	c.attest(probe)
	c.votePanel(probe, c.allVotes(probe, v1HardRejectVote()))
	c.runUntil(20, "the conclusion", func() bool { return c.concluded(probe) })
	require.Equal(t, tasktypes.AuditConclusionV1_AUDIT_CONCLUSION_V1_HARD_REJECT, c.meta(probe).Conclusion)
	require.Empty(t, c.pendingCheatEffects(cheater.address), "a same-session hard reject alone confirms nothing")
	c.mustExec(&tasktypes.MsgRevealProbeTask{TaskId: probe.id, ProbeKind: tasktypes.ProbeKindV1_PROBE_KIND_V1_ESCALATION, RootId: rootID,
		Salt: salt, SubmitterAddress: c.builders[0]}, nil)
	require.True(t, c.meta(probe).IsProbeRevealed)
	require.Len(t, c.pendingCheatEffects(cheater.address), 1, "a revealed escalation probe that hard-rejects confirms the cheat")
	_, err = c.exec(&tasktypes.MsgRevealProbeTask{TaskId: probe.id, ProbeKind: tasktypes.ProbeKindV1_PROBE_KIND_V1_ESCALATION, RootId: rootID,
		Salt: salt, SubmitterAddress: c.builders[0]})
	require.Error(t, err, "a probe is revealed once")
	conserved()

	// ---- F. refusal reports: the threshold, three slashes per window, then a dispatch pause ----
	// A probe order is admissible only record_deadline_blocks after the
	// session's last change.
	params, err := c.app.TaskKeeper.Params.Get(c.ctx())
	require.NoError(t, err)
	stream, err = c.app.TaskKeeper.ReadStream(c.ctx(), tasktypes.NewSessionStoreKey(sessionA))
	require.NoError(t, err)
	settled := max(stream.BoundChangeHeight, stream.SessionKeySetHeight) + params.Dispatch.RecordDeadlineBlocks
	if uint64(c.height) < settled {
		c.run(int(settled-uint64(c.height)) + 1)
	}
	refuser := c.workers[2]
	bonds := []uint64{c.bond(refuser.address).ActiveBond}
	for i := uint64(1); i <= 8; i++ {
		response, err := c.reportRefusal(sessionA, refuser, 10_000+i)
		require.NoErrorf(t, err, "refusal report %d", i)
		bonds = append(bonds, c.bond(refuser.address).ActiveBond)
		t.Logf("refusal %d: in window %d, late booked %v, bond %d", i, response.RefusalsInWindow, response.LateBooked, bonds[i])
		require.Equal(t, uint32(i), response.RefusalsInWindow)
		require.Equal(t, i >= uint64(params.Verification.ProbeRefusalThreshold), response.LateBooked)
		c.run(1)
	}
	_, err = c.reportRefusal(sessionA, refuser, 10_001)
	require.Error(t, err, "the same probe order is reported once")
	slashes := 0
	for i := 1; i < len(bonds); i++ {
		if bonds[i] < bonds[i-1] {
			slashes++
		}
	}
	require.Equal(t, 3, slashes, "at most three refusal slashes in one window")
	require.Equal(t, bonds[7], bonds[8], "the eighth refusal slashes nothing")
	_, refused := c.dispatchTaskResult(c.users[1], sessionB, refuser)
	t.Logf("dispatch to the Worker after the cap: %+v", refused)
	require.NotEqual(t, shared.MutationStatusV1_MUTATION_STATUS_V1_APPLIED, refused.Status, "past the cap the Worker's dispatch is paused")
	conserved()
}
