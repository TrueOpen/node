package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math"
	"sort"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// ---- sampling ----------------------------------------------------------------

// v1PanelOnSampled records the panel of a task the draw selected. A task
// drawn without any verified beacon goes to the reference group alone
// (§3.1 第 1 条); every other task waits in the assignment queue, which the
// C3 block step drains in the same block, at most V1PanelAssignPerBlock per
// block.
func (k Keeper) v1PanelOnSampled(ctx context.Context, meta types.TaskAuditMetaState) error {
	taskKey := types.NewTaskKey(meta.TaskId)
	params, on, err := k.v1C3TaskParams(ctx, taskKey)
	if err != nil || !on {
		return err
	}
	if has, err := k.V1C3.Panel.Has(ctx, taskKey); err != nil || has {
		return err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return err
	}
	core, err := k.TaskCore.Get(ctx, taskKey)
	if err != nil {
		return err
	}
	env, err := k.v1OperatorEnvClass(ctx, meta.Worker)
	if err != nil {
		return err
	}
	backlog, err := k.v1Backlog(ctx, core.ModelId, env)
	if err != nil {
		return err
	}
	backlog.InflightPanels++
	upload := uint64(0)
	if lock, err := k.V1C2.MaterialLock.Get(ctx, taskKey); err == nil {
		upload = lock.DueHeight
	}
	panel := types.V1PanelAssignmentState{
		TaskId: v1CloneBytes(meta.TaskId), RequiredEnvClassId: env, Worker: meta.Worker, ModelId: v1CloneBytes(core.ModelId),
		Stage: types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_ASSIGNMENT, SampledHeight: height,
		UploadDeadlineHeight: upload, BacklogPauseSeqAtAssign: backlog.PauseSeq,
	}
	if err := k.v1SetBacklog(ctx, backlog); err != nil {
		return err
	}
	if meta.ForcedNoBeacon {
		if err := k.v1PanelToReference(ctx, &panel, types.ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_BEACON_DEGRADED_REF_ONLY, params, height); err != nil {
			return err
		}
		if err := emitTypedEvent(ctx, &types.EventV1PanelAssigned{TaskId: v1CloneBytes(meta.TaskId), Worker: meta.Worker, EnvClassId: env, ReferenceOnly: true}); err != nil {
			return err
		}
		return k.v1SavePanel(ctx, panel, 0)
	}
	if err := k.V1C3.AssignQueue.Set(ctx, types.NewDeadlineIndexKey(height, taskKey)); err != nil {
		return err
	}
	return k.v1SavePanel(ctx, panel, 0)
}

// v1SavePanel stores the panel and moves its due index from oldDue to the
// panel's next_due_height.
func (k Keeper) v1SavePanel(ctx context.Context, panel types.V1PanelAssignmentState, oldDue uint64) error {
	taskKey := types.NewTaskKey(panel.TaskId)
	if oldDue != 0 && oldDue != panel.NextDueHeight {
		if err := k.V1C3.PanelDue.Remove(ctx, types.NewDeadlineIndexKey(oldDue, taskKey)); err != nil {
			return err
		}
	}
	if panel.NextDueHeight != 0 {
		if err := k.V1C3.PanelDue.Set(ctx, types.NewDeadlineIndexKey(panel.NextDueHeight, taskKey)); err != nil {
			return err
		}
	}
	return k.V1C3.Panel.Set(ctx, taskKey, panel)
}

// ---- candidates ----------------------------------------------------------------

// v1Candidate is one eligible independent Verifier node.
type v1Candidate struct {
	operator  string
	addresses []string
	capacity  uint64
	inflight  uint64
}

// v1Entity is one independent Verifier entity: the candidates linked by a
// shared address, identified by SHA-256("TRUEOPEN_V1_ENTITY_V1" || the
// smallest operator address of the entity).
type v1Entity struct {
	id    []byte
	nodes []v1Candidate
	idle  []v1Candidate
}

// v1Pool is what the panel draw sees of one (model, environment class).
type v1Pool struct {
	entities    []v1Entity
	idle        []v1Entity
	refsIdle    []string
	refCapacity uint64
}

// v1AssociatedAddresses is an operator's address set A(u): the operator, its
// current service address, its stake owner, revenue recipient and every
// bond funder (§2.2).
func v1AssociatedAddresses(operator, service string, bond hubtypes.ServiceBondState) []string {
	set := []string{operator}
	for _, address := range append([]string{service, bond.StakeOwnerAddress, bond.RevenueRecipientAddress},
		append(append([]string(nil), bond.AuthorizedFunderAddresses...), bond.BondFunderAddresses...)...) {
		if address != "" {
			set = append(set, address)
		}
	}
	sort.Strings(set)
	out := set[:0]
	for i, address := range set {
		if i == 0 || address != set[i-1] {
			out = append(out, address)
		}
	}
	return out
}

// v1VerifierCapacity is a Verifier's in-flight cap.
func v1VerifierCapacity(bond hubtypes.ServiceBondState, exists bool, params types.TaskParamsV1) uint64 {
	if exists && bond.MaxConcurrentVerifications > 0 {
		return uint64(bond.MaxConcurrentVerifications)
	}
	return uint64(params.Verification.DefaultVerifierMaxConcurrent)
}

// v1VerifierEligible checks one independent Verifier of the pool against the
// task's model: an active bond of at least the Hub's minimum, the VERIFIER
// role, neither paused nor suspended, neither jailed nor tombstoned, an
// active service key, the model's verification (or effective audit)
// capability with fresh support, and separation from block production
// (IsConsensusIdentity, always enforced for Verifiers). It returns the
// operator's address set and capacity.
func (k Keeper) v1VerifierEligible(ctx context.Context, hub V1PanelHubKeeper, operator string, modelID []byte,
	minBond uint64, epoch uint64, params types.TaskParamsV1,
) (v1Candidate, bool) {
	bond, exists, err := hub.V1VerifierBond(ctx, operator)
	if err != nil || !exists || bond.Status != hubtypes.ServiceBondStatus_SERVICE_BOND_STATUS_ACTIVE ||
		bond.RoleLock != hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER ||
		bond.VerifierPaused || bond.VerifierAutoSuspended || bond.EffectiveActiveBond == 0 || bond.EffectiveActiveBond < minBond {
		return v1Candidate{}, false
	}
	service, ok := k.v1ServiceIdentityClear(ctx, operator)
	if !ok {
		return v1Candidate{}, false
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	raw, err := k.addressCodec.StringToBytes(operator)
	if err != nil {
		return v1Candidate{}, false
	}
	address := sdk.AccAddress(raw)
	if k.hubKeeper.GetNodeJailStatus(sdkCtx, address, hubtypes.ServiceBondRoleVerifier) != hubtypes.JailStatusNone ||
		k.hubKeeper.GetNodeTombstone(sdkCtx, address) {
		return v1Candidate{}, false
	}
	capability, ok := k.hubKeeper.GetModelCapability(sdkCtx, address, modelID)
	if !ok || capability.CapabilityVersion == 0 ||
		!(capability.VerificationCapability || (capability.AuditCapability && epoch >= capability.AuditEffectiveFromEpoch)) {
		return v1Candidate{}, false
	}
	support, ok := k.hubKeeper.GetModelSupport(sdkCtx, address, modelID)
	if !ok || !support.DeclaredSupport || support.SupportVersion == 0 || support.SupportFreshUntilEpoch == 0 || epoch >= support.SupportFreshUntilEpoch {
		return v1Candidate{}, false
	}
	inflight, err := k.v1Inflight(ctx, raw)
	if err != nil {
		return v1Candidate{}, false
	}
	return v1Candidate{
		operator: operator, addresses: v1AssociatedAddresses(operator, service, bond),
		capacity: v1VerifierCapacity(bond, true, params), inflight: inflight,
	}, true
}

// v1ServiceIdentityClear checks that the operator has an active service key
// and that neither the operator, its service address nor its service key is
// a consensus identity; it returns the service address.
func (k Keeper) v1ServiceIdentityClear(ctx context.Context, operator string) (string, bool) {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	raw, err := k.addressCodec.StringToBytes(operator)
	if err != nil {
		return "", false
	}
	node, ok := k.hubKeeper.GetCortexNode(sdkCtx, sdk.AccAddress(raw))
	if !ok || node.OperatorAddress != operator || node.ServiceKeyStatus != hubtypes.ServiceKeyStatusActive {
		return "", false
	}
	key, err := k.hubKeeper.GetCurrentServiceKey(ctx, shared.ParticipantTypeCortexNode, operator)
	if err != nil {
		return "", false
	}
	var service sdk.AccAddress
	if key.ServiceAddress != "" {
		if service, err = k.addressCodec.StringToBytes(key.ServiceAddress); err != nil {
			return "", false
		}
	}
	pubkey, err := hex.DecodeString(key.ServicePubkey)
	if err != nil {
		return "", false
	}
	overlaps, err := k.IsConsensusIdentity(ctx, sdk.AccAddress(raw), service, pubkey)
	if err != nil || overlaps {
		return "", false
	}
	return key.ServiceAddress, true
}

// v1WorkerAddresses is the audited Worker's address set.
func (k Keeper) v1WorkerAddresses(ctx context.Context, hub V1PanelHubKeeper, worker string) []string {
	bond, _, _ := hub.V1VerifierBond(ctx, worker)
	service := ""
	if key, err := k.hubKeeper.GetCurrentServiceKey(ctx, shared.ParticipantTypeCortexNode, worker); err == nil {
		service = key.ServiceAddress
	}
	return v1AssociatedAddresses(worker, service, bond)
}

// v1BuildPool collects the panel pool of a (model, environment class):
// every eligible independent Verifier of the class index other than the
// Worker and the reference Verifiers, less the Worker's whole address
// component (§3.1 第 2 条), grouped into entities; the idle entities (those
// with a node below its in-flight cap); and the idle reference Verifiers
// covering the pair. The class index holds at most V1MaxVerifiersPerEnvClass
// operators and the reference registry at most V1MaxReferenceVerifiers.
func (k Keeper) v1BuildPool(ctx context.Context, panel types.V1PanelAssignmentState, params types.TaskParamsV1, height uint64) (v1Pool, error) {
	var pool v1Pool
	hub, err := k.v1C3Hub()
	if err != nil {
		return pool, err
	}
	hubParams, err := hub.V1HubParams(ctx)
	if err != nil {
		return pool, err
	}
	minBond, err := shared.ParseAmount(hubParams.Service.ServiceBondMinInitial)
	if err != nil {
		return pool, err
	}
	epoch := uint64(0)
	if hubParams.Epoch.EpochLengthBlocks != 0 {
		epoch = height / hubParams.Epoch.EpochLengthBlocks
	}
	if err := k.v1ReferenceCandidates(ctx, hub, panel, params, &pool); err != nil {
		return pool, err
	}
	if panel.RequiredEnvClassId == "" {
		return pool, nil
	}
	var candidates []v1Candidate
	iter, err := k.V1C3.EnvPool.Iterate(ctx, collections.NewPrefixedPairRange[types.Hash32Key, types.AddrKey](types.V1EnvClassHash(panel.RequiredEnvClassId)))
	if err != nil {
		return pool, err
	}
	var operators []string
	for ; iter.Valid() && len(operators) < types.V1MaxVerifiersPerEnvClass; iter.Next() {
		key, err := iter.Key()
		if err != nil {
			_ = iter.Close()
			return pool, err
		}
		operator, err := k.v1C3AddrString(key.K2())
		if err != nil {
			continue
		}
		operators = append(operators, operator)
	}
	if err := iter.Close(); err != nil {
		return pool, err
	}
	for _, operator := range operators {
		if operator == panel.Worker {
			continue
		}
		if raw, err := k.addressCodec.StringToBytes(operator); err == nil {
			if isRef, _ := k.V1C3.Reference.Has(ctx, raw); isRef {
				continue
			}
		}
		if candidate, ok := k.v1VerifierEligible(ctx, hub, operator, panel.ModelId, minBond, epoch, params); ok {
			candidates = append(candidates, candidate)
		}
	}
	pool.entities = v1GroupEntities(candidates, k.v1WorkerAddresses(ctx, hub, panel.Worker))
	for _, entity := range pool.entities {
		if len(entity.idle) > 0 {
			pool.idle = append(pool.idle, entity)
		}
	}
	return pool, nil
}

// v1GroupEntities links candidates sharing any address (union-find over the
// candidates and the Worker), drops the Worker's component, and returns the
// remaining entities ordered by entity id. Candidates arrive in operator
// order; the result depends only on the candidates and their addresses.
func v1GroupEntities(candidates []v1Candidate, worker []string) []v1Entity {
	n := len(candidates)
	parent := make([]int, n+1)
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra == rb {
			return
		}
		if ra < rb {
			parent[rb] = ra
		} else {
			parent[ra] = rb
		}
	}
	owner := make(map[string]int, n*4+len(worker))
	link := func(index int, address string) {
		if first, seen := owner[address]; seen {
			union(first, index)
			return
		}
		owner[address] = index
	}
	for _, address := range worker {
		link(n, address)
	}
	for index, candidate := range candidates {
		for _, address := range candidate.addresses {
			link(index, address)
		}
	}
	workerRoot := find(n)
	byRoot := make(map[int]int)
	var entities []v1Entity
	for index, candidate := range candidates {
		root := find(index)
		if root == workerRoot {
			continue
		}
		slot, seen := byRoot[root]
		if !seen {
			slot = len(entities)
			byRoot[root] = slot
			entities = append(entities, v1Entity{})
		}
		entities[slot].nodes = append(entities[slot].nodes, candidate)
		if candidate.inflight < candidate.capacity {
			entities[slot].idle = append(entities[slot].idle, candidate)
		}
	}
	for i := range entities {
		smallest := entities[i].nodes[0].operator
		for _, node := range entities[i].nodes {
			if node.operator < smallest {
				smallest = node.operator
			}
		}
		sum := sha256.Sum256(append([]byte(types.V1EntityIDPrefix), []byte(smallest)...))
		entities[i].id = sum[:]
	}
	sort.Slice(entities, func(i, j int) bool { return bytes.Compare(entities[i].id, entities[j].id) < 0 })
	return entities
}

// v1ReferenceCandidates lists the idle active reference Verifiers covering
// the panel's (model, environment class), in operator order, and the
// reference capacity C_ref of the pair.
func (k Keeper) v1ReferenceCandidates(ctx context.Context, hub V1PanelHubKeeper, panel types.V1PanelAssignmentState, params types.TaskParamsV1, pool *v1Pool) error {
	refs, err := k.v1CoveringReferences(ctx, panel.ModelId, panel.RequiredEnvClassId)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		bond, exists, err := hub.V1VerifierBond(ctx, ref.OperatorAddress)
		if err != nil {
			return err
		}
		capacity := v1VerifierCapacity(bond, exists, params)
		pool.refCapacity += capacity
		if _, ok := k.v1ServiceIdentityClear(ctx, ref.OperatorAddress); !ok {
			continue
		}
		raw, err := k.addressCodec.StringToBytes(ref.OperatorAddress)
		if err != nil {
			continue
		}
		inflight, err := k.v1Inflight(ctx, raw)
		if err != nil {
			return err
		}
		if inflight < capacity {
			pool.refsIdle = append(pool.refsIdle, ref.OperatorAddress)
		}
	}
	return nil
}

// v1CoveringReferences lists the active reference Verifiers that cover a
// (model, environment class), in operator order.
func (k Keeper) v1CoveringReferences(ctx context.Context, modelID []byte, env string) ([]types.ReferenceVerifierState, error) {
	var out []types.ReferenceVerifierState
	if env == "" {
		return nil, nil
	}
	iter, err := k.V1C3.Reference.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	for count := 0; iter.Valid() && count < types.V1MaxReferenceVerifiers; iter.Next() {
		count++
		ref, err := iter.Value()
		if err != nil {
			return nil, err
		}
		if v1ReferenceCovers(ref, modelID, env) {
			out = append(out, ref)
		}
	}
	return out, nil
}

func v1ReferenceCovers(ref types.ReferenceVerifierState, modelID []byte, env string) bool {
	if !ref.Active {
		return false
	}
	model, class := false, false
	for _, id := range ref.ModelIds {
		if bytes.Equal(id, modelID) {
			model = true
			break
		}
	}
	for _, id := range ref.EnvClassIds {
		if id == env {
			class = true
			break
		}
	}
	return model && class
}

// ---- the draw ------------------------------------------------------------------

// v1Draw is a deterministic draw from the task's draw seed. Every value is
// SHA-256(prefix || seed || extra || uint32_be(step)) read as BigEndian
// uint64 of its first 8 bytes, accepted below the largest multiple of n
// (rejection sampling); step counts every hash of one prefix. After
// v1DrawMaxTries rejections the last value is taken modulo n (bias below
// 2^-58 per draw), so the loop is bounded.
type v1Draw struct {
	seed  []byte
	steps map[string]uint32
}

const v1DrawMaxTries = 64

func newV1Draw(seed []byte) *v1Draw { return &v1Draw{seed: seed, steps: map[string]uint32{}} }

func (d *v1Draw) index(prefix string, extra []byte, n int) int {
	if n <= 1 {
		return 0
	}
	limit := (math.MaxUint64 / uint64(n)) * uint64(n)
	var value uint64
	for try := 0; try < v1DrawMaxTries; try++ {
		step := d.steps[prefix]
		d.steps[prefix] = step + 1
		var counter [4]byte
		binary.BigEndian.PutUint32(counter[:], step)
		input := append(append(append([]byte(prefix), d.seed...), extra...), counter[:]...)
		sum := sha256.Sum256(input)
		value = binary.BigEndian.Uint64(sum[:8])
		if value < limit {
			break
		}
	}
	return int(value % uint64(n))
}

// pickEntities draws count distinct entities uniformly without replacement.
func (d *v1Draw) pickEntities(entities []v1Entity, count int) []v1Entity {
	remaining := append([]v1Entity(nil), entities...)
	var out []v1Entity
	for len(out) < count && len(remaining) > 0 {
		i := d.index(types.V1EntityDrawPrefix, nil, len(remaining))
		out = append(out, remaining[i])
		remaining = append(remaining[:i], remaining[i+1:]...)
	}
	return out
}

// pickNode draws one idle node of an entity uniformly.
func (d *v1Draw) pickNode(entity v1Entity) string {
	return entity.idle[d.index(types.V1EntityNodePrefix, entity.id, len(entity.idle))].operator
}

// pickRefs draws count distinct reference Verifiers uniformly.
func (d *v1Draw) pickRefs(refs []string, count int) []string {
	remaining := append([]string(nil), refs...)
	var out []string
	for len(out) < count && len(remaining) > 0 {
		i := d.index(types.V1ReferenceDrawPrefix, nil, len(remaining))
		out = append(out, remaining[i])
		remaining = append(remaining[:i], remaining[i+1:]...)
	}
	return out
}

// v1PanelPlan is the outcome of a panel draw.
type v1PanelPlan struct {
	primaries   []string
	primaryRef  []bool
	backupRef   string
	backupsInd  []string
	refMajority bool
	// noPanel: case C, the task goes to the reference group.
	noPanel bool
}

// v1PlanPanel applies §3.1 第 3 条:
//
//	A: M_avail >= min_independent_verifiers_pure and
//	   M_avail * 10000 >= M_total * min_avail_entity_share_bps_pure
//	   -> 3 primaries and backup_verifier_count substitutes from the idle
//	   entities, one node per entity;
//	B: otherwise, with M_avail >= 1 and two idle references -> 2 references
//	   and 1 independent, a reference and an independent substitute; with
//	   M_avail == 0 and three idle references -> 3 references and a reference
//	   substitute;
//	C: otherwise no initial panel.
func v1PlanPanel(pool v1Pool, params types.TaskParamsV1, seed []byte) v1PanelPlan {
	v := params.Verification
	draw := newV1Draw(seed)
	total, idle := uint64(len(pool.entities)), uint64(len(pool.idle))
	if idle >= uint64(v.MinIndependentVerifiersPure) && idle >= types.V1PanelPrimarySeats &&
		idle*uint64(types.BasisPointsMaximum) >= total*uint64(v.MinAvailEntityShareBpsPure) {
		picked := draw.pickEntities(pool.idle, types.V1PanelPrimarySeats+int(v.BackupVerifierCount))
		var plan v1PanelPlan
		for i, entity := range picked {
			node := draw.pickNode(entity)
			if i < types.V1PanelPrimarySeats {
				plan.primaries, plan.primaryRef = append(plan.primaries, node), append(plan.primaryRef, false)
			} else {
				plan.backupsInd = append(plan.backupsInd, node)
			}
		}
		return plan
	}
	plan := v1PanelPlan{refMajority: true}
	switch {
	case idle >= 1 && len(pool.refsIdle) >= 2:
		refs := draw.pickRefs(pool.refsIdle, 3)
		independents := draw.pickEntities(pool.idle, 2)
		plan.primaries = []string{refs[0], refs[1], draw.pickNode(independents[0])}
		plan.primaryRef = []bool{true, true, false}
		if len(refs) > 2 {
			plan.backupRef = refs[2]
		}
		if len(independents) > 1 {
			plan.backupsInd = []string{draw.pickNode(independents[1])}
		}
	case idle == 0 && len(pool.refsIdle) >= 3:
		refs := draw.pickRefs(pool.refsIdle, 4)
		plan.primaries, plan.primaryRef = refs[:3], []bool{true, true, true}
		if len(refs) > 3 {
			plan.backupRef = refs[3]
		}
	default:
		return v1PanelPlan{noPanel: true}
	}
	return plan
}

// v1PanelAssign draws the panel of a queued task.
func (k Keeper) v1PanelAssign(ctx context.Context, taskKey types.TaskKey, height uint64) error {
	panel, err := k.V1C3.Panel.Get(ctx, taskKey)
	if err != nil {
		return err
	}
	if err := k.V1C3.AssignQueue.Remove(ctx, types.NewDeadlineIndexKey(panel.SampledHeight, taskKey)); err != nil {
		return err
	}
	if panel.Stage != types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_ASSIGNMENT {
		return nil
	}
	params, _, err := k.v1C3TaskParams(ctx, taskKey)
	if err != nil {
		return err
	}
	meta, err := k.V1.AuditMeta.Get(ctx, taskKey)
	if err != nil {
		return errorsmod.Wrap(types.ErrInvariantBroken, "V1 panel without an audit record")
	}
	pool, err := k.v1BuildPool(ctx, panel, params, height)
	if err != nil {
		return err
	}
	plan := v1PlanPanel(pool, params, meta.DrawSeed)
	if plan.noPanel {
		if err := k.v1PanelToReference(ctx, &panel, types.ReferenceArbReasonV1_REFERENCE_ARB_REASON_V1_NO_INITIAL_PANEL, params, height); err != nil {
			return err
		}
		if err := emitTypedEvent(ctx, &types.EventV1PanelAssigned{TaskId: v1CloneBytes(panel.TaskId), Worker: panel.Worker,
			EnvClassId: panel.RequiredEnvClassId, ReferenceOnly: true}); err != nil {
			return err
		}
		return k.v1SavePanel(ctx, panel, 0)
	}
	panel.PrimaryVerifiers, panel.PrimaryIsReference = plan.primaries, plan.primaryRef
	panel.SeatOccupants = append([]string(nil), plan.primaries...)
	panel.SeatIsReference = append([]bool(nil), plan.primaryRef...)
	panel.BackupReferenceVerifier, panel.BackupIndependentVerifiers = plan.backupRef, plan.backupsInd
	panel.BackupIndActivated = make([]bool, len(plan.backupsInd))
	panel.IsReferenceMajority = plan.refMajority
	panel.Stage = types.V1PanelStageV1_V1_PANEL_STAGE_V1_AWAITING_MATERIAL
	for seat, operator := range plan.primaries {
		if err := k.v1OpenSeat(ctx, panel.TaskId, operator, uint32(seat), plan.primaryRef[seat], false); err != nil {
			return err
		}
	}
	if err := emitTypedEvent(ctx, &types.EventV1PanelAssigned{TaskId: v1CloneBytes(panel.TaskId), Worker: panel.Worker,
		EnvClassId: panel.RequiredEnvClassId, PrimaryVerifiers: append([]string(nil), plan.primaries...),
		IsReferenceMajority: plan.refMajority}); err != nil {
		return err
	}
	if lock, err := k.V1C2.MaterialLock.Get(ctx, taskKey); err == nil && lock.Phase == types.V1MaterialPhaseV1_V1_MATERIAL_PHASE_V1_LOCKED {
		// The material was locked while the panel waited in the queue.
		verifyDeadline, overflow := checkedHeightAdd(height, params.Verification.VerifyWindowBlocks)
		if overflow {
			return errorsmod.Wrap(types.ErrInvariantBroken, "verify window overflows")
		}
		panel.MaterialLockedHeight = height
		if err := k.v1PanelStartVerify(ctx, &panel, params, height, verifyDeadline); err != nil {
			return err
		}
	}
	return k.v1SavePanel(ctx, panel, 0)
}

// v1OpenSeat writes a seat and takes one of the Verifier's in-flight slots.
func (k Keeper) v1OpenSeat(ctx context.Context, taskID []byte, operator string, seat uint32, isReference, isBackup bool) error {
	raw, err := k.v1C3AddrKey("verifier", operator)
	if err != nil {
		return err
	}
	vote := types.V1PanelVoteState{
		TaskId: v1CloneBytes(taskID), Verifier: operator, SeatIndex: seat, IsReference: isReference, IsBackup: isBackup,
		HoldsInflight: true,
	}
	if err := k.V1C3.Vote.Set(ctx, collections.Join(types.Hash32Key(taskID), raw), vote); err != nil {
		return err
	}
	if err := k.V1C3.VerifierTaskIdx.Set(ctx, collections.Join(raw, types.Hash32Key(taskID))); err != nil {
		return err
	}
	return k.v1AddInflight(ctx, raw, 1)
}

// v1Inflight reads a Verifier's in-flight count.
func (k Keeper) v1Inflight(ctx context.Context, raw types.AddrKey) (uint64, error) {
	count, err := k.V1C3.Inflight.Get(ctx, raw)
	if errIsNotFound(err) {
		return 0, nil
	}
	return count, err
}

// v1AddInflight adds delta (+1 or -1) to a Verifier's in-flight count; a
// count of zero deletes the key.
func (k Keeper) v1AddInflight(ctx context.Context, raw types.AddrKey, delta int) error {
	count, err := k.v1Inflight(ctx, raw)
	if err != nil {
		return err
	}
	switch {
	case delta > 0:
		count++
	case count > 0:
		count--
	default:
		return errorsmod.Wrap(types.ErrInvariantBroken, "Verifier in-flight count underflows")
	}
	if count == 0 {
		return k.V1C3.Inflight.Remove(ctx, raw)
	}
	return k.V1C3.Inflight.Set(ctx, raw, count)
}
