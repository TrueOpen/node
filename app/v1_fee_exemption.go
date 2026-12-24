package app

import (
	"container/list"
	"context"
	"sort"
	"sync"

	"cosmossdk.io/core/address"
	storetypes "cosmossdk.io/store/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authsigning "github.com/cosmos/cosmos-sdk/x/auth/signing"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
)

// V1 protocol fee exemption (product decision 2026-12-15).
//
// On a chain that charges fees, the V1 protocol messages of the system's own
// Workers, Verifiers and Task Builders carry no fee; every other transaction
// still pays gas × the node's minimum gas price.
//
// The minimum gas price is a per-node mempool rule: the SDK fee checker applies
// it in CheckTx (and ReCheckTx) only, and a zero fee deducts nothing. So the
// whole exemption is to clear that floor for an exempt CheckTx, exactly as the
// bridge bootstrap exemption does. Block execution (FinalizeBlock, Prepare and
// ProcessProposal, simulate) never consults a minimum gas price, so a node with
// another local price accepts the same blocks and nothing here can make a block
// invalid.
//
// A transaction is exempt only when all of these hold:
//   - it carries no fee coin and no fee granter, has one signer, and 1..8 messages;
//   - every message type is in Phase0ParamsV1.fee_bypass_type_urls AND in
//     v1FeeExemptRoles below, and the signer holds one of the roles that
//     message names: a Worker or Verifier is the current, active Cortex service
//     address of an operator with a live service bond (REGISTERED or ACTIVE,
//     active bond > 0) whose role lock is VERIFIER for a Verifier and not
//     VERIFIER for a Worker; a Task Builder is the current service address of a
//     Builder in the BuilderSet in force (the authority the chain admits V1
//     Builder messages under);
//   - its gas_wanted is at most the per-transaction cap of the signer's role;
//   - in this node's mempool, the signer has fewer exempt transactions admitted
//     for this block than its role's per-block cap and the exempt gas admitted
//     for this block stays within Phase0ParamsV1.max_bypass_gas_per_block.
//
// A near miss is never an error: the transaction is simply not exempt and the
// ordinary fee rule applies (a zero-fee transaction is then refused in CheckTx
// with insufficient fee, and the sender pays). The role lookups run, metered, for
// every transaction whose messages are all listed, whatever its fee, gas or
// execution mode, so simulate, CheckTx and FinalizeBlock consume the same gas.
// With the Default (empty) list nothing is read and no gas changes.

type v1FeeRole uint8

const (
	v1FeeRoleWorker v1FeeRole = 1 << iota
	v1FeeRoleVerifier
	v1FeeRoleBuilder
)

// v1FeeExemptRoles names, for each V1 protocol message the exemption may
// cover, the roles that may send it free. A type listed in
// fee_bypass_type_urls but absent here (the bridge bootstrap message, say) is
// never exempt through this path.
var v1FeeExemptRoles = map[string]v1FeeRole{
	// Worker
	"/task.v1.MsgSubmitSignedMaterialReceipt": v1FeeRoleWorker,
	"/task.v1.MsgSubmitInferReceipt":          v1FeeRoleWorker | v1FeeRoleBuilder,
	// Verifier
	"/task.v1.MsgSubmitVerifyCommit":     v1FeeRoleVerifier,
	"/task.v1.MsgSubmitVerifyResult":     v1FeeRoleVerifier,
	"/task.v1.MsgSubmitReferenceVerdict": v1FeeRoleVerifier,
	"/task.v1.MsgReportDataUnavailable":  v1FeeRoleVerifier,
	// Task Builder
	"/task.v1.MsgRecordDispatch":              v1FeeRoleBuilder,
	"/task.v1.MsgBatchSubmitInferReceipts":    v1FeeRoleBuilder,
	"/task.v1.MsgAttestSlowReceipts":          v1FeeRoleBuilder,
	"/task.v1.MsgBatchAttestMaterialReceipts": v1FeeRoleBuilder,
	"/task.v1.MsgBuilderHeartbeat":            v1FeeRoleBuilder,
	"/task.v1.MsgSetInfraOutage":              v1FeeRoleBuilder,
	"/task.v1.MsgResolveMaterialDispute":      v1FeeRoleBuilder,
	"/task.v1.MsgBatchSubmitVerifyCommit":     v1FeeRoleBuilder,
	"/task.v1.MsgBatchSubmitVerifyResult":     v1FeeRoleBuilder,
	"/task.v1.MsgCommitProbeBatchRoot":        v1FeeRoleBuilder,
	"/task.v1.MsgRevealProbeTask":             v1FeeRoleBuilder,
	"/task.v1.MsgDeclareProbeBatch":           v1FeeRoleBuilder,
	"/task.v1.MsgReportProbeRefusal":          v1FeeRoleBuilder,
	"/task.v1.MsgRespondDispatchChallenge":    v1FeeRoleBuilder,
	"/task.v1.MsgRebutDispatchCompensation":   v1FeeRoleBuilder,
}

// v1FeeExemptionState is what the decorator reads from the chain.
type v1FeeExemptionState interface {
	V1FeeBypassParams(ctx context.Context) ([]string, uint64, error)
	V1FeeExemptCortexRole(ctx context.Context, serviceAddress string) (hubtypes.ServiceRoleLockV1, bool)
}

// v1BuilderServiceState answers whether an address is a current Task Builder
// service (x/task's dispatchSubmitterAuthority).
type v1BuilderServiceState interface {
	IsActiveTaskBuilderService(ctx context.Context, submitter string) bool
}

// v1FeeExemptionLimits are the mempool admission bounds of exempt transactions.
type v1FeeExemptionLimits struct {
	maxTxsPerCortexSigner  uint32
	maxTxsPerBuilderSigner uint32
	maxGasPerCortexTx      uint64
	maxGasPerBuilderTx     uint64
	maxMsgsPerTx           int
	failureThreshold       uint32
	failureWindowBlocks    int64
	failureCooldownBlocks  int64
	maxTrackedFailures     int
}

const (
	defaultV1FeeBypassFailureThreshold = uint32(2)
	// A failure is forgotten when the signer's next one comes more than this
	// many blocks later.
	defaultV1FeeBypassFailureWindowBlocks = int64(20)
	// The cooldown blocks every free message of the signer, also those of its
	// other tasks, so it stays far below the shortest protocol window a signer
	// has to meet (reupload_window_blocks, 150).
	defaultV1FeeBypassFailureCooldownBlocks = int64(20)
	defaultV1FeeBypassMaxTrackedFailures    = 4096
)

func recommendedV1FeeExemptionLimits() v1FeeExemptionLimits {
	return v1FeeExemptionLimits{
		maxTxsPerCortexSigner:  hubtypes.RecommendedV1FeeBypassMaxTxsPerCortexSignerPerBlock,
		maxTxsPerBuilderSigner: hubtypes.RecommendedV1FeeBypassMaxTxsPerBuilderSignerPerBlock,
		maxGasPerCortexTx:      hubtypes.RecommendedV1FeeBypassMaxGasPerCortexTx,
		maxGasPerBuilderTx:     hubtypes.RecommendedV1FeeBypassMaxGasPerBuilderTx,
		maxMsgsPerTx:           hubtypes.V1FeeBypassMaxMsgsPerTx,
		failureThreshold:       defaultV1FeeBypassFailureThreshold,
		failureWindowBlocks:    defaultV1FeeBypassFailureWindowBlocks,
		failureCooldownBlocks:  defaultV1FeeBypassFailureCooldownBlocks,
		maxTrackedFailures:     defaultV1FeeBypassMaxTrackedFailures,
	}
}

type v1FeeFailureEntry struct {
	signer              string
	consecutiveFailures uint32
	lastFailureHeight   int64
	cooldownUntilHeight int64
}

// v1FeeFailureCooldownTracker bounds local CheckTx zero-fee admission for
// signers whose finalized zero-fee protocol transactions repeatedly fail.
// It resides strictly in local node memory and is consulted only during
// CheckTx/ReCheckTx, never during FinalizeBlock, ProcessProposal, or simulate.
type v1FeeFailureCooldownTracker struct {
	threshold      uint32
	windowBlocks   int64
	cooldownBlocks int64
	maxEntries     int
	order          *list.List
	bySigner       map[string]*list.Element
}

func newV1FeeFailureCooldownTracker(threshold uint32, windowBlocks, cooldownBlocks int64, maxEntries int) v1FeeFailureCooldownTracker {
	return v1FeeFailureCooldownTracker{
		threshold:      threshold,
		windowBlocks:   windowBlocks,
		cooldownBlocks: cooldownBlocks,
		maxEntries:     maxEntries,
		order:          list.New(),
		bySigner:       make(map[string]*list.Element),
	}
}

func (t *v1FeeFailureCooldownTracker) isCoolingDown(signer string, height int64) bool {
	if t == nil || t.bySigner == nil {
		return false
	}
	elem, ok := t.bySigner[signer]
	if !ok {
		return false
	}
	entry := elem.Value.(*v1FeeFailureEntry)
	if entry.cooldownUntilHeight == 0 {
		return false
	}
	if height > entry.cooldownUntilHeight {
		t.order.Remove(elem)
		delete(t.bySigner, signer)
		return false
	}
	return true
}

func (t *v1FeeFailureCooldownTracker) recordSuccess(signer string, height int64) {
	if t == nil || t.bySigner == nil {
		return
	}
	elem, ok := t.bySigner[signer]
	if !ok {
		return
	}
	entry := elem.Value.(*v1FeeFailureEntry)
	if entry.cooldownUntilHeight != 0 && height <= entry.cooldownUntilHeight {
		return
	}
	t.order.Remove(elem)
	delete(t.bySigner, signer)
}

func (t *v1FeeFailureCooldownTracker) recordZeroFeeFailure(signer string, height int64) {
	if t == nil || t.threshold == 0 || t.cooldownBlocks <= 0 || t.maxEntries <= 0 || signer == "" {
		return
	}
	if t.order == nil {
		t.order = list.New()
	}
	if t.bySigner == nil {
		t.bySigner = make(map[string]*list.Element)
	}
	if elem, ok := t.bySigner[signer]; ok {
		entry := elem.Value.(*v1FeeFailureEntry)
		if entry.cooldownUntilHeight != 0 && height > entry.cooldownUntilHeight {
			entry.consecutiveFailures = 0
			entry.cooldownUntilHeight = 0
		}
		if entry.cooldownUntilHeight == 0 && height-entry.lastFailureHeight > t.windowBlocks {
			entry.consecutiveFailures = 0
		}
		entry.consecutiveFailures++
		entry.lastFailureHeight = height
		if entry.consecutiveFailures >= t.threshold {
			if nextUntil := height + t.cooldownBlocks; nextUntil > entry.cooldownUntilHeight {
				entry.cooldownUntilHeight = nextUntil
			}
		}
		t.order.MoveToBack(elem)
		return
	}
	for len(t.bySigner) >= t.maxEntries {
		front := t.order.Front()
		if front == nil {
			break
		}
		oldest := front.Value.(*v1FeeFailureEntry)
		t.order.Remove(front)
		delete(t.bySigner, oldest.signer)
	}
	entry := &v1FeeFailureEntry{
		signer:              signer,
		consecutiveFailures: 1,
		lastFailureHeight:   height,
	}
	if entry.consecutiveFailures >= t.threshold {
		entry.cooldownUntilHeight = height + t.cooldownBlocks
	}
	t.bySigner[signer] = t.order.PushBack(entry)
}

// v1FeeExemptionDecorator runs after the gas meter is set up and ValidateBasic
// has passed, immediately before the SDK fee decorator.
type v1FeeExemptionDecorator struct {
	hub     v1FeeExemptionState
	builder v1BuilderServiceState
	codec   address.Codec
	limits  v1FeeExemptionLimits

	// Mempool admission counters of the block being built: per signer, and the
	// exempt gas_wanted of all signers. They are reset when the CheckTx height
	// changes (after every commit, before the mempool is rechecked).
	mu        sync.Mutex
	height    int64
	perSigner map[string]uint32
	gas       uint64
	failures  v1FeeFailureCooldownTracker
}

func newV1FeeExemptionDecorator(hub v1FeeExemptionState, builder v1BuilderServiceState, codec address.Codec, limits v1FeeExemptionLimits) *v1FeeExemptionDecorator {
	return &v1FeeExemptionDecorator{
		hub:       hub,
		builder:   builder,
		codec:     codec,
		limits:    limits,
		perSigner: map[string]uint32{},
		failures:  newV1FeeFailureCooldownTracker(limits.failureThreshold, limits.failureWindowBlocks, limits.failureCooldownBlocks, limits.maxTrackedFailures),
	}
}

// v1FeeExemptCandidate is a transaction whose messages are all exemptable and
// whose signer holds the roles they need.
type v1FeeExemptCandidate struct {
	signer         string
	builder        bool
	gasWanted      uint64
	zeroFee        bool
	maxGasPerBlock uint64
}

// evaluate decides, from the transaction and the chain state alone, whether tx
// could be exempt. It never fails: anything unexpected makes it not exempt.
func (d *v1FeeExemptionDecorator) evaluate(ctx sdk.Context, tx sdk.Tx) (v1FeeExemptCandidate, bool) {
	var none v1FeeExemptCandidate
	msgs := tx.GetMsgs()
	if len(msgs) == 0 || len(msgs) > d.limits.maxMsgsPerTx {
		return none, false
	}
	needs := make([]v1FeeRole, len(msgs))
	for i, msg := range msgs {
		roles, known := v1FeeExemptRoles[sdk.MsgTypeURL(msg)]
		if !known {
			return none, false
		}
		needs[i] = roles
	}
	// Only now is anything read. The parameter read is not metered: it is one
	// bounded read, and leaving it out of the gas keeps every transaction's gas
	// unchanged while the list is empty.
	listed, maxGasPerBlock, err := d.hub.V1FeeBypassParams(ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()))
	if err != nil || len(listed) == 0 {
		return none, false
	}
	for _, msg := range msgs {
		url := sdk.MsgTypeURL(msg)
		if i := sort.SearchStrings(listed, url); i >= len(listed) || listed[i] != url {
			return none, false
		}
	}
	feeTx, ok := tx.(sdk.FeeTx)
	if !ok || len(feeTx.FeeGranter()) != 0 {
		return none, false
	}
	sigTx, ok := tx.(authsigning.SigVerifiableTx)
	if !ok {
		return none, false
	}
	signers, err := sigTx.GetSigners()
	if err != nil || len(signers) != 1 {
		return none, false
	}
	signer, err := d.codec.BytesToString(signers[0])
	if err != nil {
		return none, false
	}
	// The role lookups below are metered on ctx, for every listed transaction.
	cortexRole, isCortex := d.hub.V1FeeExemptCortexRole(ctx, signer)
	isBuilder := false
	builderChecked := false
	for _, roles := range needs {
		allowed := false
		if isCortex {
			if roles&v1FeeRoleVerifier != 0 && cortexRole == hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER {
				allowed = true
			}
			if roles&v1FeeRoleWorker != 0 && cortexRole != hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER {
				allowed = true
			}
		}
		if !allowed && roles&v1FeeRoleBuilder != 0 {
			if !builderChecked {
				isBuilder, builderChecked = d.builder.IsActiveTaskBuilderService(ctx, signer), true
			}
			allowed = isBuilder
		}
		if !allowed {
			return none, false
		}
	}
	candidate := v1FeeExemptCandidate{
		signer: signer, builder: isBuilder, gasWanted: feeTx.GetGas(),
		zeroFee: feeTx.GetFee().IsZero(), maxGasPerBlock: maxGasPerBlock,
	}
	maxGas := d.limits.maxGasPerCortexTx
	if candidate.builder {
		maxGas = d.limits.maxGasPerBuilderTx
	}
	if candidate.gasWanted == 0 || candidate.gasWanted > maxGas {
		return none, false
	}
	return candidate, true
}

// reserve books one exempt admission of c for the CheckTx height of ctx.
func (d *v1FeeExemptionDecorator) reserve(ctx sdk.Context, c v1FeeExemptCandidate) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	height := ctx.BlockHeight()
	if height != d.height {
		d.height, d.perSigner, d.gas = height, map[string]uint32{}, 0
	}
	if d.failures.isCoolingDown(c.signer, height) {
		return false
	}
	limit := d.limits.maxTxsPerCortexSigner
	if c.builder {
		limit = d.limits.maxTxsPerBuilderSigner
	}
	if d.perSigner[c.signer] >= limit || c.gasWanted > c.maxGasPerBlock || d.gas > c.maxGasPerBlock-c.gasWanted {
		return false
	}
	d.perSigner[c.signer]++
	d.gas += c.gasWanted
	return true
}

// release returns a reservation whose transaction was then refused.
func (d *v1FeeExemptionDecorator) release(ctx sdk.Context, c v1FeeExemptCandidate) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ctx.BlockHeight() != d.height {
		return
	}
	if d.perSigner[c.signer] > 0 {
		d.perSigner[c.signer]--
	}
	if d.gas >= c.gasWanted {
		d.gas -= c.gasWanted
	}
}

// observeFinalizedTx records the finalized execution outcome of a single-signer
// V1 protocol transaction in the node-local CheckTx cooldown tracker. The
// caller passes only successes and message execution failures
// (countsAsV1MessageFailure).
//
// An active cooldown entry remains in force until its expiry height elapses;
// only pre-threshold failure counts or expired cooldown entries are cleared on
// a succeeded execution. Failed zero-fee transactions are recorded only when
// the signer holds an active on-chain exemption role for every message in tx.
func (d *v1FeeExemptionDecorator) observeFinalizedTx(ctx sdk.Context, tx sdk.Tx, code uint32) {
	if d == nil || tx == nil {
		return
	}
	height := ctx.BlockHeight()
	if height <= 0 {
		return
	}
	msgs := tx.GetMsgs()
	if len(msgs) == 0 || len(msgs) > d.limits.maxMsgsPerTx {
		return
	}
	for _, msg := range msgs {
		if _, known := v1FeeExemptRoles[sdk.MsgTypeURL(msg)]; !known {
			return
		}
	}
	feeTx, ok := tx.(sdk.FeeTx)
	if !ok || len(feeTx.FeeGranter()) != 0 {
		return
	}
	sigTx, ok := tx.(authsigning.SigVerifiableTx)
	if !ok {
		return
	}
	signers, err := sigTx.GetSigners()
	if err != nil || len(signers) != 1 {
		return
	}
	signer, err := d.codec.BytesToString(signers[0])
	if err != nil || signer == "" {
		return
	}
	if code == 0 {
		d.mu.Lock()
		d.failures.recordSuccess(signer, height)
		d.mu.Unlock()
		return
	}
	if !feeTx.GetFee().IsZero() {
		return
	}
	candidate, eligible := d.evaluate(ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()), tx)
	if !eligible || !candidate.zeroFee || candidate.signer == "" {
		return
	}
	d.mu.Lock()
	d.failures.recordZeroFeeFailure(candidate.signer, height)
	d.mu.Unlock()
}

func (d *v1FeeExemptionDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	candidate, eligible := d.evaluate(ctx, tx)
	// Only an exempt CheckTx/ReCheckTx changes anything: no other mode reads the
	// minimum gas price, and a paying transaction needs no exemption.
	if !eligible || !candidate.zeroFee || simulate || !ctx.IsCheckTx() || ctx.MinGasPrices().IsZero() {
		return next(ctx, tx, simulate)
	}
	if !d.reserve(ctx, candidate) {
		ctx.Logger().Debug("V1 fee exemption: per-block cap reached; the ordinary fee applies",
			"signer", candidate.signer, "gas_wanted", candidate.gasWanted)
		return next(ctx, tx, simulate)
	}
	newCtx, err := next(ctx.WithMinGasPrices(sdk.DecCoins{}), tx, simulate)
	if err != nil {
		d.release(ctx, candidate)
		return newCtx, err
	}
	return newCtx.WithMinGasPrices(ctx.MinGasPrices()), nil
}
