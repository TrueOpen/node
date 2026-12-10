package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/TrueOpen/wire/dispatch"
	sdk "github.com/cosmos/cosmos-sdk/types"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

type adr0047TestSlashRecord struct {
	operator string
	duty     shared.Duty
	slashBps uint32
	jail     bool
	tag      string
	slashed  uint64
}

// adr0047TestHub extends dispatchTestHub with types.ADR0047HubKeeper so all
// x/task ADR-0047 state machines (25% slashing+jail, Pool-P $2,000 Prover floor,
// homogeneous env_class_id, 60% handraise cap, and ProfileVersion/from_height gates)
// are exercised end-to-end.
type adr0047TestHub struct {
	*dispatchTestHub
	capabilities map[string]hubtypes.OperatorADR0047Capability
	gates        map[string]hubtypes.ProfileADR0047Gate
	slashes      []adr0047TestSlashRecord
	earnings     map[string]uint64
}

var _ types.ADR0047HubKeeper = (*adr0047TestHub)(nil)

func newADR0047TestHub(base *dispatchTestHub) *adr0047TestHub {
	if base.effectiveBonds == nil {
		base.effectiveBonds = map[string]uint64{}
	}
	return &adr0047TestHub{
		dispatchTestHub: base,
		capabilities:    map[string]hubtypes.OperatorADR0047Capability{},
		gates:           map[string]hubtypes.ProfileADR0047Gate{},
		earnings:        map[string]uint64{},
	}
}

func profileGateMapKey(modelID []byte, version uint32) string {
	return fmt.Sprintf("%x:%d", modelID, version)
}

func (h *adr0047TestHub) CreditTaskSettlementEarnings(_ context.Context, _ []byte, _ []byte, credits []hubtypes.TaskEarningsCredit, _ uint64) error {
	for _, c := range credits {
		amt, err := shared.ParseAmount(c.Amount)
		if err != nil {
			return err
		}
		h.earnings[c.Beneficiary] += amt
	}
	return nil
}

func (h *adr0047TestHub) CreditTaskMaintenance(_ context.Context, _ []byte, _ shared.Amount, _ uint64) error {
	return nil
}

func (h *adr0047TestHub) ReleaseTaskLiabilities(_ context.Context, _ string, _ string, _ uint64) error {
	return nil
}

func (h *adr0047TestHub) ReleaseTaskLiabilityWithoutCredit(_ context.Context, _ []byte, _ shared.Duty, _ string, _ uint64) error {
	return nil
}

func (h *adr0047TestHub) GetServiceBondFacts(_ sdk.Context, operator string) hubtypes.ServiceBondFacts {
	bond := uint64(4_000_000)
	if b, ok := h.effectiveBonds[operator]; ok {
		bond = b
	}
	return hubtypes.ServiceBondFacts{
		ActiveBond:    bond,
		EffectiveBond: bond,
		Found:         true,
	}
}

func (h *adr0047TestHub) GetOperatorADR0047Capability(_ context.Context, operatorAddress string) (hubtypes.OperatorADR0047Capability, bool, error) {
	c, ok := h.capabilities[operatorAddress]
	return c, ok, nil
}

func (h *adr0047TestHub) SetOperatorADR0047Capability(_ context.Context, cap hubtypes.OperatorADR0047Capability) error {
	if err := cap.Validate(); err != nil {
		return err
	}
	h.capabilities[cap.OperatorAddress] = cap
	return nil
}

func (h *adr0047TestHub) GetProfileADR0047Gate(_ context.Context, modelID []byte, profileVersion uint32) (hubtypes.ProfileADR0047Gate, bool, error) {
	g, ok := h.gates[profileGateMapKey(modelID, profileVersion)]
	return g, ok, nil
}

func (h *adr0047TestHub) SetProfileADR0047Gate(_ context.Context, gate hubtypes.ProfileADR0047Gate) error {
	if err := gate.Validate(); err != nil {
		return err
	}
	h.gates[profileGateMapKey(gate.ModelID, gate.ProfileVersion)] = gate
	return nil
}

func (h *adr0047TestHub) CheckProfileADR0047Admission(_ context.Context, modelID []byte, profileVersion uint32, currentHeight uint64) error {
	g, ok := h.gates[profileGateMapKey(modelID, profileVersion)]
	if !ok {
		return nil
	}
	if g.FromHeight > 0 && currentHeight < g.FromHeight {
		return fmt.Errorf("profile %x/%d inactive until from_height %d (current=%d)", modelID, profileVersion, g.FromHeight, currentHeight)
	}
	return nil
}

func (h *adr0047TestHub) CheckOperatorADR0047ProfileEligibility(_ context.Context, operatorAddress string, modelID []byte, profileVersion uint32, workerEnvClassID string, candidateVerifyWorkUnits uint64, currentHeight uint64) error {
	g, hasGate := h.gates[profileGateMapKey(modelID, profileVersion)]
	c, hasCap := h.capabilities[operatorAddress]
	if hasCap && c.EffectiveFromHeight > currentHeight {
		return fmt.Errorf("capability not effective yet")
	}
	if hasCap && c.MaxEpochVerifyCapacityUnits > 0 && candidateVerifyWorkUnits > 0 {
		if !dispatch.ShouldVerifierHandraise(c.InFlightVerifyWorkUnits, candidateVerifyWorkUnits, c.MaxEpochVerifyCapacityUnits) {
			return fmt.Errorf("exceeds 60%% in-flight verification work-unit cap")
		}
	}
	if !hasGate {
		return nil
	}
	if g.FromHeight > 0 && currentHeight < g.FromHeight {
		return fmt.Errorf("profile gate inactive until height %d", g.FromHeight)
	}
	reqEnv := g.RequiredEnvClassID
	if reqEnv == shared.EnvClassMatchSentinel || (g.RequireWorkerEnvClassMatch && reqEnv == "") {
		reqEnv = workerEnvClassID
	}
	if (g.TrackID != "" || g.QuantSphere != "" || reqEnv != "") && !hasCap {
		return fmt.Errorf("missing ADR0047 capability")
	}
	if !c.SupportsTrack(g.TrackID) {
		return fmt.Errorf("unsupported track %q", g.TrackID)
	}
	if !c.SupportsQuantSphere(g.QuantSphere) {
		return fmt.Errorf("unsupported quant sphere %q", g.QuantSphere)
	}
	if reqEnv != "" && c.EnvClassID != reqEnv {
		return fmt.Errorf("env_class_id mismatch: %q != %q", c.EnvClassID, reqEnv)
	}
	return nil
}

func (h *adr0047TestHub) AdjustVerifierInFlightWorkUnits(_ context.Context, operatorAddress string, delta int64) error {
	c, ok := h.capabilities[operatorAddress]
	if !ok {
		return nil
	}
	if delta >= 0 {
		c.InFlightVerifyWorkUnits += uint64(delta)
	} else if uint64(-delta) >= c.InFlightVerifyWorkUnits {
		c.InFlightVerifyWorkUnits = 0
	} else {
		c.InFlightVerifyWorkUnits -= uint64(-delta)
	}
	h.capabilities[operatorAddress] = c
	return nil
}

func (h *adr0047TestHub) EligibleStakedProverPool(_ context.Context, minBondMicro uint64) ([]hubtypes.ProverCandidateMember, error) {
	if minBondMicro < hubtypes.MinimumProverBondMicro {
		minBondMicro = hubtypes.MinimumProverBondMicro
	}
	var out []hubtypes.ProverCandidateMember
	var slot uint32 = 10
	for addr, c := range h.capabilities {
		if c.IsProver && c.ProverBondMicro >= minBondMicro && len(c.HPKEPubKey) == 33 {
			out = append(out, hubtypes.ProverCandidateMember{
				Slot:            slot,
				OperatorAddress: addr,
				Weight:          c.ProverBondMicro,
				ProverBondMicro: c.ProverBondMicro,
				HPKEPubKey:      bytes.Clone(c.HPKEPubKey),
			})
			slot++
		}
	}
	return out, nil
}

func (h *adr0047TestHub) ApplyADR0047Slash(_ context.Context, operatorAddress string, duty shared.Duty, slashBps uint32, jail bool, sourceTag string, _ []byte, _ uint64) (uint64, bool, error) {
	bond := uint64(4_000_000_000)
	if b, ok := h.effectiveBonds[operatorAddress]; ok {
		bond = b
	}
	slashed := (bond * uint64(slashBps)) / 10_000
	h.effectiveBonds[operatorAddress] = bond - slashed
	h.slashes = append(h.slashes, adr0047TestSlashRecord{
		operator: operatorAddress,
		duty:     duty,
		slashBps: slashBps,
		jail:     jail,
		tag:      sourceTag,
		slashed:  slashed,
	})
	return slashed, jail, nil
}

type mockShieldHook struct {
	refunds []uint64
	closed  bool
}

func (m *mockShieldHook) ReserveShieldPartialWithdrawSlot(context.Context) error { return nil }
func (m *mockShieldHook) ReleaseShieldPartialWithdrawSlot(context.Context) error { return nil }
func (m *mockShieldHook) OnShieldSessionRefund(_ context.Context, _ []byte, _ []byte, amount uint64, isFinalClose bool) error {
	m.refunds = append(m.refunds, amount)
	if isFinalClose {
		m.closed = true
	}
	return nil
}

func setBlockHeight(f *dispatchFixture, height uint64) {
	f.ctx = sdk.WrapSDKContext(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(height)))
}

func registerExtraOperator(t *testing.T, f *dispatchFixture, seed byte) (string, *secp.PrivateKey, []byte) {
	t.Helper()
	priv := secp.PrivKeyFromBytes(bytes32(seed))
	evmAddr := shared.EVMAddressFromSecp256k1PublicKey(priv.PubKey())
	bech, err := f.keeper.addressCodec.BytesToString(evmAddr[:])
	require.NoError(t, err)
	f.hub.keys[bech] = priv
	return bech, priv, priv.PubKey().SerializeCompressed()
}

// 1. Custodial (:3110) SessionKey + x/shield SHIELD_POOL isolated session rolling 120s
// SubLeaseCert, PreDispatchTicket, and 30-block (~20s) DRAINING takeover state machine.
func TestADR0047SubLeaseCustodialAndShieldedAnd30BlockDrainingTakeover(t *testing.T) {
	f := newDispatchFixtureAtHeight(t, 120, func(p *types.TaskParamsV1) {
		p.SchemaVersion = types.TaskParamsSchemaVersionV2
		p.IsolatedSession.IsolatedSessionEnabled = true
		p.IsolatedSession.IsolatedSessionAdminReserve = shared.NewAmount(50_000)
		p.IsolatedSession.IsolatedSessionFunderTypes = []types.SessionFunderKindV1{
			types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_ACCOUNT,
			types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
		}
	})
	extHub := newADR0047TestHub(f.hub)
	f.keeper.hubKeeper = extHub

	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	nexusA := f.hub.builders[0]
	nexusAPriv := f.hub.keys[nexusA]
	nexusB := f.hub.builders[1]
	delegatePub := f.delegateKey.PubKey().SerializeCompressed()

	var sid [32]byte
	copy(sid[:], f.sessionID)

	// A. Custodial :3110 SessionKey signs 2-Epoch (120s) rolling SubLeaseCert for Nexus_A.
	certA := dispatch.SubLeaseCert{
		ChainID:       chainID,
		SessionID:     sid,
		NexusOperator: nexusA,
		EpochStart:    1,
		EpochEnd:      3, // 2-Epoch (120s) rolling window
		SubLeaseSeq:   1,
		MaxCapMicro:   1_200_000, // session balance is 2,000,000
	}
	require.NoError(t, certA.Sign(f.delegateKey))

	certAProto := types.SubLeaseCertV1{
		ChainId:              certA.ChainID,
		SessionId:            f.sessionID,
		NexusOperatorAddress: certA.NexusOperator,
		EpochStart:           certA.EpochStart,
		EpochEnd:             certA.EpochEnd,
		SubLeaseSeq:          certA.SubLeaseSeq,
		MaxCapMicro:          certA.MaxCapMicro,
		SessionSignature:     certA.SessionSig,
	}
	certADigest, allocA, err := f.keeper.RegisterSubLeaseCert(f.ctx, certAProto, delegatePub)
	require.NoError(t, err)
	require.Equal(t, uint64(1_200_000), allocA.MaxCapMicro)

	// Non-monotonic sub_lease_seq must be rejected!
	_, _, err = f.keeper.RegisterSubLeaseCert(f.ctx, certAProto, delegatePub)
	require.ErrorContains(t, err, "sub_lease_seq must strictly increase")

	// Over-allocating beyond session_escrow (1,200,000 + 900,000 > 2,000,000) must fail!
	overCert := certA
	overCert.SubLeaseSeq = 2
	overCert.MaxCapMicro = 900_000
	require.NoError(t, overCert.Sign(f.delegateKey))
	_, _, err = f.keeper.RegisterSubLeaseCert(f.ctx, types.SubLeaseCertV1{
		ChainId:              overCert.ChainID,
		SessionId:            f.sessionID,
		NexusOperatorAddress: overCert.NexusOperator,
		EpochStart:           overCert.EpochStart,
		EpochEnd:             overCert.EpochEnd,
		SubLeaseSeq:          overCert.SubLeaseSeq,
		MaxCapMicro:          overCert.MaxCapMicro,
		SessionSignature:     overCert.SessionSig,
	}, delegatePub)
	require.ErrorIs(t, err, dispatch.ErrSubLeaseCapExceeded)

	// B. Trigger Takeover from Nexus_A -> Nexus_B at height 150!
	setBlockHeight(f, 150)
	transitioned, err := f.keeper.TriggerSessionSubLeaseTakeover(f.ctx, f.sessionID, nexusA, nexusB, 150)
	require.NoError(t, err)
	require.Equal(t, 1, transitioned)

	// During 30-block DRAINING [150, 180):
	// 1) Tail PreDispatchTicket issued strictly BEFORE TakeoverHeight (IssuedHeight=148 < 150) SUCCEEDS!
	setBlockHeight(f, 160)
	tailTicket := dispatch.PreDispatchTicket{
		ChainID:            chainID,
		SessionID:          sid,
		SubLeaseDigest:     certADigest,
		NexusOperator:      nexusA,
		WorkerOperator:     f.worker,
		TicketSeq:          1,
		MaxFeeMicro:        300_000,
		MaxAuditWorkTokens: 4_096,
		IssuedHeight:       148,
		ExpiryHeight:       175,
		InputPromptHash:    sha256.Sum256([]byte("tail-prompt-before-takeover")),
	}
	require.NoError(t, tailTicket.Sign(nexusAPriv))
	_, err = f.keeper.ClaimPreDispatchTicket(f.ctx, types.PreDispatchTicketV1{
		ChainId:               tailTicket.ChainID,
		SessionId:             f.sessionID,
		SubLeaseDigest:        certADigest[:],
		NexusOperatorAddress:  tailTicket.NexusOperator,
		WorkerOperatorAddress: tailTicket.WorkerOperator,
		TicketSeq:             tailTicket.TicketSeq,
		MaxFeeMicro:           tailTicket.MaxFeeMicro,
		MaxAuditWorkTokens:    tailTicket.MaxAuditWorkTokens,
		IssuedHeight:          tailTicket.IssuedHeight,
		ExpiryHeight:          tailTicket.ExpiryHeight,
		InputPromptHash:       tailTicket.InputPromptHash[:],
		NexusSignature:        tailTicket.NexusSig,
	}, 250_000)
	require.NoError(t, err)
	require.Equal(t, uint64(250_000), extHub.earnings[f.worker])

	// 2) Post-takeover PreDispatchTicket from old Nexus_A (IssuedHeight=150 >= TakeoverHeight=150) REJECTED!
	badTail := tailTicket
	badTail.TicketSeq = 2
	badTail.IssuedHeight = 150
	require.NoError(t, badTail.Sign(nexusAPriv))
	_, err = f.keeper.ClaimPreDispatchTicket(f.ctx, types.PreDispatchTicketV1{
		ChainId:               badTail.ChainID,
		SessionId:             f.sessionID,
		SubLeaseDigest:        certADigest[:],
		NexusOperatorAddress:  badTail.NexusOperator,
		WorkerOperatorAddress: badTail.WorkerOperator,
		TicketSeq:             badTail.TicketSeq,
		MaxFeeMicro:           badTail.MaxFeeMicro,
		MaxAuditWorkTokens:    badTail.MaxAuditWorkTokens,
		IssuedHeight:          badTail.IssuedHeight,
		ExpiryHeight:          badTail.ExpiryHeight,
		InputPromptHash:       badTail.InputPromptHash[:],
		NexusSignature:        badTail.NexusSig,
	}, 100_000)
	require.ErrorContains(t, err, "issued_height 150 >= takeover_height 150 rejected during DRAINING")

	// 3) While DRAINING (height 179 < 180), Nexus_A's unused 950,000 remains frozen, so Nexus_B
	// cannot yet lock 1,500,000 (1,200,000 + 1,500,000 > 2,000,000).
	setBlockHeight(f, 179)
	certB := dispatch.SubLeaseCert{
		ChainID:       chainID,
		SessionID:     sid,
		NexusOperator: nexusB,
		EpochStart:    1,
		EpochEnd:      3,
		SubLeaseSeq:   2,
		MaxCapMicro:   1_500_000,
	}
	require.NoError(t, certB.Sign(f.delegateKey))
	certBProto := types.SubLeaseCertV1{
		ChainId:              certB.ChainID,
		SessionId:            f.sessionID,
		NexusOperatorAddress: certB.NexusOperator,
		EpochStart:           certB.EpochStart,
		EpochEnd:             certB.EpochEnd,
		SubLeaseSeq:          certB.SubLeaseSeq,
		MaxCapMicro:          certB.MaxCapMicro,
		SessionSignature:     certB.SessionSig,
	}
	_, _, err = f.keeper.RegisterSubLeaseCert(f.ctx, certBProto, delegatePub)
	require.ErrorIs(t, err, dispatch.ErrSubLeaseCapExceeded)

	// 4) At height 180 (TakeoverHeight + 30 blocks!), 100% of unused (1,200,000 - 250,000 = 950,000)
	// unlocks automatically! Remaining escrow is 2,000,000 - 250,000 = 1,750,000 >= 1,500,000,
	// so Nexus_B's SubLeaseCert now SUCCEEDS!
	setBlockHeight(f, 180)
	_, allocB, err := f.keeper.RegisterSubLeaseCert(f.ctx, certBProto, delegatePub)
	require.NoError(t, err)
	require.Equal(t, uint64(1_500_000), allocB.MaxCapMicro)

	// C. Privacy-isolated x/shield SHIELD_POOL session rolling 120s SubLeaseCert!
	shieldHook := &mockShieldHook{}
	f.keeper.SetShieldRefundHook(shieldHook)
	params, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	adminReserve, err := shared.ParseAmount(params.IsolatedSession.IsolatedSessionAdminReserve)
	require.NoError(t, err)
	require.NoError(t, f.bank.setBalance(f.ctx, sdk.AccAddress(bytes.Repeat([]byte{0xEE}, 20)), 0))
	// Fund shield_pool module account so CreateShieldedIsolatedSession transfers initial_deposit + admin_reserve.
	shieldModCoins, err := f.keeper.sessionCoins(f.ctx, 5_000_000+adminReserve)
	require.NoError(t, err)
	require.NoError(t, f.bank.SendCoinsFromAccountToModule(f.ctx, sdk.AccAddress(f.ownerRaw), shared.ShieldPoolModuleName, shieldModCoins))

	isoOwnerPriv := secp.PrivKeyFromBytes(bytes32(0x71))
	isoOwnerPub := isoOwnerPriv.PubKey().SerializeCompressed()
	_, isoOwnerAcc, err := types.ParseIsolatedOwnerPubKey(isoOwnerPub)
	require.NoError(t, err)

	isoSessPriv := secp.PrivKeyFromBytes(bytes32(0x72))
	isoSessPub := isoSessPriv.PubKey().SerializeCompressed()
	isoSessEVM := shared.EVMAddressFromSecp256k1PublicKey(isoSessPriv.PubKey())

	nexusBRaw, _, err := f.keeper.canonicalAddress("nexus_b", nexusB)
	require.NoError(t, err)
	refundBinding := bytes.Repeat([]byte{0x33}, 32)
	grant := &types.SessionKeyGrantV1{
		SessionKey:   isoSessEVM[:],
		ExpiryHeight: 600,
		SpendCap:     shared.NewAmount(3_000_000),
	}
	proofDigest, err := types.IsolatedSessionOwnerProofDigest(types.IsolatedSessionOwnerProofInput{
		ChainID:        chainID,
		OwnerPubkey:    isoOwnerPub,
		OwnerAddress:   isoOwnerAcc,
		FunderKind:     types.SessionFunderKindV1_SESSION_FUNDER_KIND_V1_SHIELD_POOL,
		RefundKind:     types.SessionRefundKindV1_SESSION_REFUND_KIND_V1_SHIELD_NOTE,
		RefundTarget:   refundBinding,
		InitialBuilder: nexusBRaw,
		InitialDeposit: 3_000_000,
		AdminReserve:   adminReserve,
		SessionKey:     grant,
	})
	require.NoError(t, err)
	ownerProofSig := dispatch.SignDigest(isoOwnerPriv, proofDigest)

	shieldRes, err := f.keeper.CreateShieldedIsolatedSession(f.ctx, types.ShieldedSessionCreateRequest{
		OwnerPubkey:         isoOwnerPub,
		OwnerProofSignature: ownerProofSig,
		InitialBuilder:      nexusB,
		SessionKey:          grant,
		InitialDeposit:      shared.NewAmount(3_000_000),
		AdminReserve:        shared.NewAmount(adminReserve),
		RefundOwnerBinding:  refundBinding,
	})
	require.NoError(t, err)

	var shieldSID [32]byte
	copy(shieldSID[:], shieldRes.SessionID)
	shieldCert := dispatch.SubLeaseCert{
		ChainID:       chainID,
		SessionID:     shieldSID,
		NexusOperator: nexusB,
		EpochStart:    1,
		EpochEnd:      3,
		SubLeaseSeq:   1,
		MaxCapMicro:   2_000_000,
	}
	require.NoError(t, shieldCert.Sign(isoSessPriv))
	_, shieldAlloc, err := f.keeper.RegisterSubLeaseCert(f.ctx, types.SubLeaseCertV1{
		ChainId:              shieldCert.ChainID,
		SessionId:            shieldRes.SessionID,
		NexusOperatorAddress: shieldCert.NexusOperator,
		EpochStart:           shieldCert.EpochStart,
		EpochEnd:             shieldCert.EpochEnd,
		SubLeaseSeq:          shieldCert.SubLeaseSeq,
		MaxCapMicro:          shieldCert.MaxCapMicro,
		SessionSignature:     shieldCert.SessionSig,
	}, isoSessPub)
	require.NoError(t, err)
	require.Equal(t, uint64(2_000_000), shieldAlloc.MaxCapMicro)
}

// 2. 2D (fee_micro, audit_work_tokens) MST2D 1:1 conservation settlement,
// Worker-Epoch stratified audit sampler, and AnchorLateWindow one-time grace vs 25% Slashing + Jail.
func TestADR0047MST2DVoucherConservationStratifiedWorkSamplerAndLateWindowSlashing(t *testing.T) {
	f := newDispatchFixtureAtHeight(t, 120)
	extHub := newADR0047TestHub(f.hub)
	worker2, worker2Priv, _ := registerExtraOperator(t, f, 0x22)
	extHub.effectiveBonds[f.worker] = 2_000_000 // $2 bond vs $1.00 revenue => p_audit = 100% (10000 bps)!
	extHub.effectiveBonds[worker2] = 10_000_000_000
	f.keeper.hubKeeper = extHub

	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	nexus := f.hub.builders[0]
	nexusPriv := f.hub.keys[nexus]
	workerPriv := f.hub.keys[f.worker]

	var sid [32]byte
	copy(sid[:], f.sessionID)
	cert := dispatch.SubLeaseCert{
		ChainID:       chainID,
		SessionID:     sid,
		NexusOperator: nexus,
		EpochStart:    1,
		EpochEnd:      2,
		SubLeaseSeq:   1,
		MaxCapMicro:   1_800_000,
	}
	require.NoError(t, cert.Sign(f.delegateKey))
	certDigest, _, err := f.keeper.RegisterSubLeaseCert(f.ctx, types.SubLeaseCertV1{
		ChainId:              cert.ChainID,
		SessionId:            f.sessionID,
		NexusOperatorAddress: cert.NexusOperator,
		EpochStart:           cert.EpochStart,
		EpochEnd:             cert.EpochEnd,
		SubLeaseSeq:          cert.SubLeaseSeq,
		MaxCapMicro:          cert.MaxCapMicro,
		SessionSignature:     cert.SessionSig,
	}, f.delegateKey.PubKey().SerializeCompressed())
	require.NoError(t, err)

	// Build a 5-leaf 2D MST across heterogeneous request workloads (long prefill + decode).
	leaves := []dispatch.MSTLeaf2D{
		{PayloadHash: sha256.Sum256([]byte("leaf-0")), FeeMicro: 150_000, AuditWorkTokens: 1_000},
		{PayloadHash: sha256.Sum256([]byte("leaf-1")), FeeMicro: 250_000, AuditWorkTokens: 4_000},
		{PayloadHash: sha256.Sum256([]byte("leaf-2")), FeeMicro: 350_000, AuditWorkTokens: 8_000},
		{PayloadHash: sha256.Sum256([]byte("leaf-3")), FeeMicro: 100_000, AuditWorkTokens: 500},
		{PayloadHash: sha256.Sum256([]byte("leaf-4")), FeeMicro: 150_000, AuditWorkTokens: 2_500},
	}
	mstRoot, err := dispatch.BuildMST2D(dispatch.DomainMST2DV1, leaves)
	require.NoError(t, err)
	require.Equal(t, uint64(1_000_000), mstRoot.FeeMicro)
	require.Equal(t, uint64(16_000), mstRoot.AuditWorkTokens)

	// Reject tampered 1:1 fee conservation!
	badVoucher := dispatch.DualSignedCumulativeVoucher{
		ChainID:                   chainID,
		SessionID:                 sid,
		SubLeaseDigest:            certDigest,
		NexusOperator:             nexus,
		WorkerOperator:            f.worker,
		Epoch:                     1,
		VoucherSeq:                1,
		CumulativeFeeMicro:        1_000_001, // mismatch vs mstRoot.FeeMicro=1,000,000!
		CumulativeAuditWorkTokens: mstRoot.AuditWorkTokens,
		EpochMSTRoot:              mstRoot,
		LeafCount:                 uint64(len(leaves)),
	}
	badDigest, err := badVoucher.Digest()
	require.NoError(t, err)
	badVoucher.NexusSig = dispatch.SignDigest(nexusPriv, badDigest)
	badVoucher.WorkerSig = dispatch.SignDigest(workerPriv, badDigest)
	_, err = f.keeper.SettleDualSignedCumulativeVoucher(f.ctx, types.DualSignedCumulativeVoucherV1{
		ChainId:                   badVoucher.ChainID,
		SessionId:                 f.sessionID,
		SubLeaseDigest:            certDigest[:],
		NexusOperatorAddress:      badVoucher.NexusOperator,
		WorkerOperatorAddress:     badVoucher.WorkerOperator,
		Epoch:                     badVoucher.Epoch,
		VoucherSeq:                badVoucher.VoucherSeq,
		CumulativeFeeMicro:        badVoucher.CumulativeFeeMicro,
		CumulativeAuditWorkTokens: badVoucher.CumulativeAuditWorkTokens,
		EpochMstRoot: types.MSTNode2DV1{
			Hash:            mstRoot.Hash[:],
			FeeMicro:        mstRoot.FeeMicro,
			AuditWorkTokens: mstRoot.AuditWorkTokens,
		},
		LeafCount:       badVoucher.LeafCount,
		NexusSignature:  badVoucher.NexusSig,
		WorkerSignature: badVoucher.WorkerSig,
	})
	require.ErrorIs(t, err, dispatch.ErrVoucherConservationMismatch)

	// Settle valid 1:1 conserved DualSignedCumulativeVoucher!
	goodVoucher := badVoucher
	goodVoucher.CumulativeFeeMicro = mstRoot.FeeMicro
	goodDigest, err := goodVoucher.Digest()
	require.NoError(t, err)
	goodVoucher.NexusSig = dispatch.SignDigest(nexusPriv, goodDigest)
	goodVoucher.WorkerSig = dispatch.SignDigest(workerPriv, goodDigest)
	deltaFee, err := f.keeper.SettleDualSignedCumulativeVoucher(f.ctx, types.DualSignedCumulativeVoucherV1{
		ChainId:                   goodVoucher.ChainID,
		SessionId:                 f.sessionID,
		SubLeaseDigest:            certDigest[:],
		NexusOperatorAddress:      goodVoucher.NexusOperator,
		WorkerOperatorAddress:     goodVoucher.WorkerOperator,
		Epoch:                     goodVoucher.Epoch,
		VoucherSeq:                goodVoucher.VoucherSeq,
		CumulativeFeeMicro:        goodVoucher.CumulativeFeeMicro,
		CumulativeAuditWorkTokens: goodVoucher.CumulativeAuditWorkTokens,
		EpochMstRoot: types.MSTNode2DV1{
			Hash:            mstRoot.Hash[:],
			FeeMicro:        mstRoot.FeeMicro,
			AuditWorkTokens: mstRoot.AuditWorkTokens,
		},
		LeafCount:       goodVoucher.LeafCount,
		NexusSignature:  goodVoucher.NexusSig,
		WorkerSignature: goodVoucher.WorkerSig,
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1_000_000), deltaFee)

	streamAfter, err := f.keeper.ReadStream(f.ctx, f.sessionID)
	require.NoError(t, err)
	require.Equal(t, "1000000", streamAfter.Balance.AtomicUnits) // 2,000,000 - 1,000,000 debited!

	// Evaluate Worker-Epoch stratified audit at H+2: gamma=3, s=2500 bps => rate = 10000 bps (100% triggered), k=2 work offsets!
	beacon := sha256.Sum256([]byte("beacon-h-plus-2-epoch-1"))
	triggered, rateBps, offsets, err := f.keeper.EvaluateWorkerEpochStratifiedAudit(f.ctx, f.worker, 1, beacon, 10)
	require.NoError(t, err)
	require.True(t, triggered)
	require.Equal(t, uint64(10_000), rateBps)
	require.Len(t, offsets, 2)

	// Simulate first late miss -> enters one-time AnchorLateWindow grace (minor 50 bps = 5,000 micro late fee, NO 25% slash, NO jail!).
	setBlockHeight(f, 135) // past OpeningDeadlineHeight (122 + 10 = 132)
	inLateGrace, deterrentSlashed, slashedAmt, err := f.keeper.AdvanceWorkerEpochAuditDeadline(f.ctx, f.worker, 1, 15, 1, 50)
	require.NoError(t, err)
	require.True(t, inLateGrace)
	require.False(t, deterrentSlashed)
	require.Zero(t, slashedAmt)
	require.Empty(t, extHub.slashes)

	// Submit valid MST2D work-offset proofs inside AnchorLateWindow for both drawn work offsets!
	for slot, targetOffset := range offsets {
		leafIdx, selLeaf, proofSteps, localOff, selErr := dispatch.SelectMST2DByWorkOffset(dispatch.DomainMST2DV1, leaves, targetOffset)
		require.NoError(t, selErr)
		protoSteps := make([]types.MSTProofStep2DV1, len(proofSteps))
		for i, ps := range proofSteps {
			hCopy := append([]byte(nil), ps.Sibling.Hash[:]...)
			protoSteps[i] = types.MSTProofStep2DV1{
				Sibling: types.MSTNode2DV1{
					Hash:            hCopy,
					FeeMicro:        ps.Sibling.FeeMicro,
					AuditWorkTokens: ps.Sibling.AuditWorkTokens,
				},
				IsRight: ps.IsRight,
			}
		}
		verifiedLocal, subErr := f.keeper.SubmitWorkerEpochWorkOffsetProof(
			f.ctx, f.worker, 1, slot, selLeaf, leafIdx, protoSteps, nil,
		)
		require.NoError(t, subErr)
		require.Equal(t, localOff, verifiedLocal)
	}

	// Finalize PASS -> unlocks remaining 995,000 micro (1,000,000 - 5,000 minor late fee) to Worker!
	slashedOnPass, err := f.keeper.FinalizeWorkerEpochAuditVerdict(f.ctx, f.worker, 1, true)
	require.NoError(t, err)
	require.Zero(t, slashedOnPass)
	require.Equal(t, uint64(995_000), extHub.earnings[f.worker])

	// Now test Worker2 overdue refusal / FAIL -> triggers 25% (2500 bps) Slashing + Jail!
	w2Leaf := []dispatch.MSTLeaf2D{{PayloadHash: sha256.Sum256([]byte("w2-leaf")), FeeMicro: 200_000, AuditWorkTokens: 2_000}}
	w2Root, err := dispatch.BuildMST2D(dispatch.DomainMST2DV1, w2Leaf)
	require.NoError(t, err)
	extHub.effectiveBonds[worker2] = 400_000 // forces 100% audit trigger
	v2 := dispatch.DualSignedCumulativeVoucher{
		ChainID:                   chainID,
		SessionID:                 sid,
		SubLeaseDigest:            certDigest,
		NexusOperator:             nexus,
		WorkerOperator:            worker2,
		Epoch:                     2,
		VoucherSeq:                1,
		CumulativeFeeMicro:        200_000,
		CumulativeAuditWorkTokens: 2_000,
		EpochMSTRoot:              w2Root,
		LeafCount:                 1,
	}
	v2Digest, err := v2.Digest()
	require.NoError(t, err)
	v2.NexusSig = dispatch.SignDigest(nexusPriv, v2Digest)
	v2.WorkerSig = dispatch.SignDigest(worker2Priv, v2Digest)
	_, err = f.keeper.SettleDualSignedCumulativeVoucher(f.ctx, types.DualSignedCumulativeVoucherV1{
		ChainId:                   v2.ChainID,
		SessionId:                 f.sessionID,
		SubLeaseDigest:            certDigest[:],
		NexusOperatorAddress:      v2.NexusOperator,
		WorkerOperatorAddress:     v2.WorkerOperator,
		Epoch:                     v2.Epoch,
		VoucherSeq:                v2.VoucherSeq,
		CumulativeFeeMicro:        v2.CumulativeFeeMicro,
		CumulativeAuditWorkTokens: v2.CumulativeAuditWorkTokens,
		EpochMstRoot: types.MSTNode2DV1{
			Hash:            w2Root.Hash[:],
			FeeMicro:        w2Root.FeeMicro,
			AuditWorkTokens: w2Root.AuditWorkTokens,
		},
		LeafCount:       1,
		NexusSignature:  v2.NexusSig,
		WorkerSignature: v2.WorkerSig,
	})
	require.NoError(t, err)
	trig2, _, _, err := f.keeper.EvaluateWorkerEpochStratifiedAudit(f.ctx, worker2, 2, beacon, 5)
	require.NoError(t, err)
	require.True(t, trig2)

	// Finalize FAIL / OBJECTIVE_FAULT -> 25% (2500 bps) Slashing + Jail!
	slashedW2, err := f.keeper.FinalizeWorkerEpochAuditVerdict(f.ctx, worker2, 2, false)
	require.NoError(t, err)
	require.Equal(t, uint64(100_000), slashedW2) // 25% of 400,000
	require.Len(t, extHub.slashes, 1)
	require.Equal(t, uint32(2500), extHub.slashes[0].slashBps)
	require.True(t, extHub.slashes[0].jail)
}

// 3. M=5 rotating GlobalMicrobatchAnchor (0.5 TPS) + 3.0s direct-shard escape hatch + >20s true chain-halt zero-fault refund.
func TestADR0047RotatingGlobalMicrobatchEscapeHatchAndTrueChainHaltExpiry(t *testing.T) {
	f := newDispatchFixtureAtHeight(t, 120)
	extHub := newADR0047TestHub(f.hub)
	f.keeper.hubKeeper = extHub
	// Expand committee to M=5 staked builders/aggregators.
	agg4, _, _ := registerExtraOperator(t, f, 0x14)
	agg5, _, _ := registerExtraOperator(t, f, 0x15)
	committee := []string{f.hub.builders[0], f.hub.builders[1], f.hub.builders[2], agg4, agg5}
	require.NoError(t, f.keeper.ConfigureRotatingAggregatorCommittee(f.ctx, committee))

	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()
	nexus := f.hub.builders[0]
	nexusPriv := f.hub.keys[nexus]
	nexusAddr20, err := dispatch.AddressBytes(nexus)
	require.NoError(t, err)
	var addr20 [20]byte
	copy(addr20[:], nexusAddr20)

	makeShardHeader := func(seq uint64, prevAcc [32]byte, fee, work uint64) (dispatch.ShardMicrobatchHeader, types.ShardMicrobatchHeaderV1) {
		root, bErr := dispatch.BuildMST2D(dispatch.DomainMST2DV1, []dispatch.MSTLeaf2D{{
			PayloadHash:     sha256.Sum256([]byte(fmt.Sprintf("mb-%d", seq))),
			FeeMicro:        fee,
			AuditWorkTokens: work,
		}})
		require.NoError(t, bErr)
		hdr := dispatch.ShardMicrobatchHeader{
			NexusAddr20:  addr20,
			MBSeq:        seq,
			WindowUnixMs: 1_765_000_000_000 + seq*2_000,
			MSTRoot:      root,
			LeafCount:    1,
			PrevChainAcc: prevAcc,
		}
		hdr.ChainAcc = dispatch.AdvanceChainAcc(prevAcc, hdr.MBSeq, hdr.MSTRoot)
		sigDigest := hdr.SigningDigest(chainID)
		sig := dispatch.SignDigest(nexusPriv, sigDigest)
		copy(hdr.NexusSig[:], sig)
		return hdr, types.ShardMicrobatchHeaderV1{
			NexusOperatorAddress: nexus,
			MbSeq:                hdr.MBSeq,
			WindowUnixMs:         hdr.WindowUnixMs,
			MstRoot: types.MSTNode2DV1{
				Hash:            hdr.MSTRoot.Hash[:],
				FeeMicro:        hdr.MSTRoot.FeeMicro,
				AuditWorkTokens: hdr.MSTRoot.AuditWorkTokens,
			},
			LeafCount:      hdr.LeafCount,
			PrevChainAcc:   hdr.PrevChainAcc[:],
			ChainAcc:       hdr.ChainAcc[:],
			NexusSignature: hdr.NexusSig[:],
		}
	}

	var genesisAcc [32]byte
	h1, h1Proto := makeShardHeader(1, genesisAcc, 100_000, 1_000)
	h2, h2Proto := makeShardHeader(2, h1.ChainAcc, 120_000, 1_200)
	h3, h3Proto := makeShardHeader(3, h2.ChainAcc, 130_000, 1_300)
	h4, h4Proto := makeShardHeader(4, h3.ChainAcc, 140_000, 1_400)
	h5, h5Proto := makeShardHeader(5, h4.ChainAcc, 150_000, 1_500)

	// At height 124: (124 / 4) mod 5 = 31 mod 5 = 1 => primary=committee[1], backup=committee[2] (not eligible since 124%4 == 0 < 2).
	setBlockHeight(f, 124)
	gRoot1, err := dispatch.BuildMST2D(dispatch.DomainGlobalMicrobatchV1, []dispatch.MSTLeaf2D{{
		PayloadHash:     h1.ChainAcc,
		FeeMicro:        h1.MSTRoot.FeeMicro,
		AuditWorkTokens: h1.MSTRoot.AuditWorkTokens,
	}})
	require.NoError(t, err)

	// Backup aggregator before 2 missed blocks must be rejected!
	_, err = f.keeper.AnchorGlobalMicrobatch(f.ctx, types.GlobalMicrobatchAnchorV1{
		AggregatorOperatorAddress: committee[2],
		GlobalSeq:                 1,
		ShardHeaders:              []types.ShardMicrobatchHeaderV1{h1Proto},
		GlobalMstRoot: types.MSTNode2DV1{
			Hash:            gRoot1.Hash[:],
			FeeMicro:        gRoot1.FeeMicro,
			AuditWorkTokens: gRoot1.AuditWorkTokens,
		},
	})
	require.ErrorContains(t, err, "unauthorized at height 124")

	// Primary aggregator committee[1] succeeds!
	appliedCount, err := f.keeper.AnchorGlobalMicrobatch(f.ctx, types.GlobalMicrobatchAnchorV1{
		AggregatorOperatorAddress: committee[1],
		GlobalSeq:                 1,
		ShardHeaders:              []types.ShardMicrobatchHeaderV1{h1Proto},
		GlobalMstRoot: types.MSTNode2DV1{
			Hash:            gRoot1.Hash[:],
			FeeMicro:        gRoot1.FeeMicro,
			AuditWorkTokens: gRoot1.AuditWorkTokens,
		},
	})
	require.NoError(t, err)
	require.Equal(t, 1, appliedCount)

	// At height 130: (130 / 4) mod 5 = 32 mod 5 = 2 (primary=committee[2]), 130 % 4 = 2 >= 2 => backup committee[3] takeover eligible!
	setBlockHeight(f, 130)
	gRoot2, err := dispatch.BuildMST2D(dispatch.DomainGlobalMicrobatchV1, []dispatch.MSTLeaf2D{{
		PayloadHash:     h2.ChainAcc,
		FeeMicro:        h2.MSTRoot.FeeMicro,
		AuditWorkTokens: h2.MSTRoot.AuditWorkTokens,
	}})
	require.NoError(t, err)
	appliedCount, err = f.keeper.AnchorGlobalMicrobatch(f.ctx, types.GlobalMicrobatchAnchorV1{
		AggregatorOperatorAddress: committee[3],
		GlobalSeq:                 2,
		ShardHeaders:              []types.ShardMicrobatchHeaderV1{h2Proto},
		GlobalMstRoot: types.MSTNode2DV1{
			Hash:            gRoot2.Hash[:],
			FeeMicro:        gRoot2.FeeMicro,
			AuditWorkTokens: gRoot2.AuditWorkTokens,
		},
	})
	require.NoError(t, err)
	require.Equal(t, 1, appliedCount)

	// 3.0s Direct-Shard Escape Hatch: Nexus submits bundle [mb_seq=2, 3, 4, 5] (4 microbatches).
	// Prefix mb_seq=2 was already anchored by GlobalSeq=2 above -> automatically skipped idempotently, advancing cursor to 5!
	setBlockHeight(f, 136)
	appliedEscape, finalAcc, err := f.keeper.AnchorShardMicrobatchRange(f.ctx, types.ShardMicrobatchRangeBundleV1{
		NexusOperatorAddress: nexus,
		Headers:              []types.ShardMicrobatchHeaderV1{h2Proto, h3Proto, h4Proto, h5Proto},
	})
	require.NoError(t, err)
	require.Len(t, appliedEscape, 3) // mb_seq 3, 4, 5 applied; mb_seq 2 skipped idempotently!
	require.Equal(t, h5.ChainAcc, finalAcc)

	curSeq, curAcc, err := f.keeper.GetShardMicrobatchCursor(f.ctx, nexus)
	require.NoError(t, err)
	require.Equal(t, uint64(5), curSeq)
	require.Equal(t, h5.ChainAcc, curAcc)

	// True Chain-Halt (>20,000 ms) Bidirectional Zero-Fault Refund vs Normal Block Production!
	taskID := bytes32(0x99)
	taskKey := types.NewTaskKey(taskID)
	streamBefore, err := f.keeper.ReadStream(f.ctx, f.sessionID)
	require.NoError(t, err)
	balBefore, err := shared.ParseAmount(streamBefore.Balance)
	require.NoError(t, err)

	// Reserve 400,000 micro on session for an in-flight task.
	prevStream := streamBefore
	streamBefore.FrozenTotal = shared.NewAmount(400_000)
	streamBefore.OpenPendingCount = 1
	require.NoError(t, f.keeper.replaceStreamState(f.ctx, prevStream, streamBefore))
	require.NoError(t, f.keeper.TaskCore.Set(f.ctx, taskKey, types.TaskCoreState{
		TaskId:         taskID,
		SessionId:      f.sessionID,
		OrderSequence:  0,
		UserAddress:    f.owner,
		TaskPhase:      types.TaskPhase_TASK_PHASE_INFER_PENDING,
		FinalityStatus: shared.TaskFinalityStatusV1_TASK_FINALITY_STATUS_V1_PENDING,
	}))
	require.NoError(t, f.keeper.TaskBudget.Set(f.ctx, taskKey, types.TaskBudgetState{
		TaskId:                 taskID,
		OriginalReservedAmount: shared.NewAmount(400_000),
		ReservedAmount:         shared.NewAmount(400_000),
		BudgetStatus:           types.TaskBudgetStatus_TASK_BUDGET_STATUS_RESERVED,
	}))

	// Normal block delta (500 ms) and exact 20,000 ms boundary MUST be rejected!
	_, _, err = f.keeper.ExpireTaskOnChainHalt(f.ctx, taskID, 1_000_000, 1_000_500)
	require.ErrorIs(t, err, ErrChainNotHalted)
	_, _, err = f.keeper.ExpireTaskOnChainHalt(f.ctx, taskID, 1_000_000, 1_020_000)
	require.ErrorIs(t, err, ErrChainNotHalted)

	// True CometBFT chain halt (20,001 ms > 20,000 ms) => EXPIRED_CHAIN_HALT 100% refund, 0% worker slash!
	refunded, status, err := f.keeper.ExpireTaskOnChainHalt(f.ctx, taskID, 1_000_000, 1_020_001)
	require.NoError(t, err)
	require.Equal(t, uint64(400_000), refunded)
	require.Equal(t, TerminalStatusExpiredChainHalt, status)
	require.Empty(t, f.hub.roleFaults)

	streamAfter, err := f.keeper.ReadStream(f.ctx, f.sessionID)
	require.NoError(t, err)
	balAfter, err := shared.ParseAmount(streamAfter.Balance)
	require.NoError(t, err)
	require.Equal(t, balBefore, balAfter)
	require.Equal(t, "0", streamAfter.FrozenTotal.AtomicUnits)
}

// 4. H+2 5-Party {P1, P2, V1, V2, V3} joint VRF draw + KC_tag + OpeningDAReceipt +
// ProverCustodyAck + 96B Chaum-Pedersen DLEQ adjudication + MalformedOpeningReport (<0.5s DATA_FAULT).
func TestADR0047FivePartyDrawKCTagOpeningDAProverCustodyDLEQAndMalformedOpening(t *testing.T) {
	f := newDispatchFixtureAtHeight(t, 200)
	extHub := newADR0047TestHub(f.hub)
	f.keeper.hubKeeper = extHub
	chainID := sdk.UnwrapSDKContext(f.ctx).ChainID()

	p1Addr, p1Priv, p1Pub := registerExtraOperator(t, f, 0x31)
	p2Addr, p2Priv, p2Pub := registerExtraOperator(t, f, 0x32)
	pUnderAddr, _, pUnderPub := registerExtraOperator(t, f, 0x33)
	v1Addr, v1Priv, v1Pub := registerExtraOperator(t, f, 0x41)
	v2Addr, v2Priv, v2Pub := registerExtraOperator(t, f, 0x42)
	v3Addr, v3Priv, v3Pub := registerExtraOperator(t, f, 0x43)
	outsiderAddr, outsiderPriv, _ := registerExtraOperator(t, f, 0x44)
	_ = outsiderAddr

	extHub.effectiveBonds[f.worker] = 4_000_000_000 // $4,000 Worker bond
	extHub.effectiveBonds[p1Addr] = 2_500_000_000

	proverPool := []FivePartyParticipantCandidate{
		{Slot: 11, OperatorAddress: p1Addr, Weight: 2_500_000_000, BondMicro: 2_500_000_000, PubKey33: p1Pub},
		{Slot: 12, OperatorAddress: p2Addr, Weight: 3_000_000_000, BondMicro: 3_000_000_000, PubKey33: p2Pub},
		// Under-bonded ($1,500 < $2,000 Pool-P floor) must be filtered out automatically!
		{Slot: 13, OperatorAddress: pUnderAddr, Weight: 9_000_000_000, BondMicro: 1_500_000_000, PubKey33: pUnderPub},
	}
	verifierPool := []FivePartyParticipantCandidate{
		{Slot: 21, OperatorAddress: v1Addr, Weight: 1_000_000, BondMicro: 2_000_000_000, PubKey33: v1Pub, EnvClassID: "sm90"},
		{Slot: 22, OperatorAddress: v2Addr, Weight: 1_000_000, BondMicro: 2_000_000_000, PubKey33: v2Pub, EnvClassID: "sm90"},
		{Slot: 23, OperatorAddress: v3Addr, Weight: 1_000_000, BondMicro: 2_000_000_000, PubKey33: v3Pub, EnvClassID: "sm90"},
	}
	privByPubHex := map[string]*secp.PrivateKey{
		hex.EncodeToString(p1Pub): p1Priv,
		hex.EncodeToString(p2Pub): p2Priv,
		hex.EncodeToString(v1Pub): v1Priv,
		hex.EncodeToString(v2Pub): v2Priv,
		hex.EncodeToString(v3Pub): v3Priv,
	}

	// Case A: Honest Worker envelope + OpeningDAReceipt (>=2/3 Panel) + ProverCustodyAck + malicious Prover framing rejected with ErrNoDecryptionFault!
	setBlockHeight(f, 200)
	taskA := sha256.Sum256([]byte("task-five-party-honest"))
	segA := sha256.Sum256([]byte("seg-five-party-honest"))
	beacon := sha256.Sum256([]byte("beacon-h-plus-2-joint"))
	viewA, err := f.keeper.DrawJointFivePartyAtHPlus2(
		f.ctx, taskA, segA, f.worker, nil, beacon, proverPool, verifierPool, "sm90", 100, 50_000,
	)
	require.NoError(t, err)
	require.NotEqual(t, pUnderAddr, viewA.PartyOperators[0])
	require.NotEqual(t, pUnderAddr, viewA.PartyOperators[1])
	_, backupBeforeHalf, _ := viewA.ActiveProverOperatorsAtHeight(249)
	require.False(t, backupBeforeHalf)
	_, backupAtHalf, _ := viewA.ActiveProverOperatorsAtHeight(250) // 200 + 0.5*100 = 250!
	require.True(t, backupAtHalf)

	cekA := sha256.Sum256([]byte("honest-cek-a"))
	plaintextA := []byte("canonical-fp8-boundary-capsule-opening-payload")
	envA, err := dispatch.SealKeyCommittingOpening(cekA, segA, viewA.PartyPubKeys, plaintextA)
	require.NoError(t, err)

	recipientsA := make([]types.RecipientWrappedKeyV1, dispatch.FivePartyCount)
	for i := 0; i < dispatch.FivePartyCount; i++ {
		recipientsA[i] = types.RecipientWrappedKeyV1{
			EphemeralPubKey: envA.Recipients[i].EphemeralPubKey[:],
			WrappedCek:      envA.Recipients[i].WrappedCEK[:],
		}
	}
	require.NoError(t, f.keeper.CommitKeyCommittingOpeningHeader(f.ctx, types.KeyCommittingOpeningHeaderV1{
		TaskId:           taskA[:],
		SegmentDigest:    segA[:],
		KcTag:            envA.KCTag[:],
		CiphertextSha256: envA.CiphertextSHA256[:],
		Recipients:       recipientsA,
	}))

	// Before CustodyAck or 2/3 OpeningDAReceipt, ProverMissSlash MUST be rejected!
	setBlockHeight(f, 260)
	_, err = f.keeper.ApplyProverMissSlash(f.ctx, taskA, segA, 500)
	require.ErrorContains(t, err, "neither P1 ProverCustodyAck nor >= 2/3 Panel OpeningDAReceipt")

	// Outsider / 1-of-3 OpeningDAReceipt MUST be rejected!
	daBase := dispatch.OpeningDAReceipt{
		ChainID:          chainID,
		TaskID:           taskA,
		SegmentDigest:    segA,
		CiphertextSHA256: envA.CiphertextSHA256,
		KCTag:            envA.KCTag,
	}
	daDigest := daBase.Digest()
	outsiderSig := dispatch.SignDigest(outsiderPriv, daDigest)
	err = f.keeper.RecordOpeningDAReceipt(f.ctx, types.OpeningDAReceiptV1{
		TaskId:           taskA[:],
		SegmentDigest:    segA[:],
		CiphertextSha256: envA.CiphertextSHA256[:],
		KcTag:            envA.KCTag[:],
		Votes: []types.PanelCustodyVoteV1{
			{VerifierIndex: 0, Signature: outsiderSig},
			{VerifierIndex: 1, Signature: outsiderSig},
		},
	})
	require.Error(t, err)

	// Valid >= 2/3 (V1 + V2) staked Panel signatures -> discharges Worker timeout implication!
	v0Priv := privByPubHex[hex.EncodeToString(viewA.PartyPubKeys[dispatch.PartyIndexVerifier1])]
	v1PanelPriv := privByPubHex[hex.EncodeToString(viewA.PartyPubKeys[dispatch.PartyIndexVerifier2])]
	sigV0 := dispatch.SignDigest(v0Priv, daDigest)
	sigV1 := dispatch.SignDigest(v1PanelPriv, daDigest)
	require.NoError(t, f.keeper.RecordOpeningDAReceipt(f.ctx, types.OpeningDAReceiptV1{
		TaskId:           taskA[:],
		SegmentDigest:    segA[:],
		CiphertextSha256: envA.CiphertextSHA256[:],
		KcTag:            envA.KCTag[:],
		Votes: []types.PanelCustodyVoteV1{
			{VerifierIndex: 0, Signature: sigV0},
			{VerifierIndex: 1, Signature: sigV1},
		},
	}))
	viewAAfterDA, _, err := f.keeper.GetFivePartySegmentAudit(f.ctx, taskA, segA)
	require.NoError(t, err)
	require.True(t, viewAAfterDA.WorkerTimeoutDischarged)

	// Also verify explicit ProverCustodyAck signed by P1 and subsequent ApplyProverMissSlash!
	drawnP1Priv := privByPubHex[hex.EncodeToString(viewA.PartyPubKeys[dispatch.PartyIndexPrimaryProv])]
	custodyAck := dispatch.ProverCustodyAck{
		ChainID:          chainID,
		TaskID:           taskA,
		SegmentDigest:    segA,
		CiphertextSHA256: envA.CiphertextSHA256,
		KCTag:            envA.KCTag,
		IsBackupProver:   false,
	}
	custodyAck.ProverSig = dispatch.SignDigest(drawnP1Priv, custodyAck.Digest())
	require.NoError(t, f.keeper.RecordProverCustodyAck(f.ctx, custodyAck))
	slashedP1Miss, err := f.keeper.ApplyProverMissSlash(f.ctx, taskA, segA, 500)
	require.NoError(t, err)
	require.Greater(t, slashedP1Miss, uint64(0))

	// Malicious P1 attempting to frame honest Worker with 96B DLEQ proof -> deterministically ErrNoDecryptionFault!
	_, err = dispatch.ProveDLEQDecryptionFault(envA, dispatch.PartyIndexPrimaryProv, drawnP1Priv)
	require.ErrorIs(t, err, dispatch.ErrNoDecryptionFault)

	// Even if malicious P1 crafts a valid 96B Chaum-Pedersen DLEQ proof of S_0 = sk_0 * R_0
	// (by locally mutating KC_tag to bypass ProveDLEQDecryptionFault's guard) and submits it
	// on-chain against honest Worker's committed header, AdjudicateDLEQDecryptionFault MUST
	// deterministically reject with dispatch.ErrNoDecryptionFault!
	locallyMutated := envA
	locallyMutated.KCTag[0] ^= 0x01
	craftedDLEQ96, err := dispatch.ProveDLEQDecryptionFault(locallyMutated, dispatch.PartyIndexPrimaryProv, drawnP1Priv)
	require.NoError(t, err)
	_, err = f.keeper.AdjudicateDLEQDecryptionFault(f.ctx, types.DLEQFaultProofReportV1{
		TaskId:                  taskA[:],
		SegmentDigest:           segA[:],
		PartyIndex:              dispatch.PartyIndexPrimaryProv,
		ReporterOperatorAddress: viewA.PartyOperators[dispatch.PartyIndexPrimaryProv],
		DleqProof:               craftedDLEQ96[:],
	}, envA.Ciphertext)
	require.ErrorIs(t, err, dispatch.ErrNoDecryptionFault)

	// Case B: Dishonest Worker feeds fake wrapped key to P1 -> 96B Chaum-Pedersen DLEQ slashes Worker 25% + Jail!
	taskB := sha256.Sum256([]byte("task-five-party-fake-key"))
	segB := sha256.Sum256([]byte("seg-five-party-fake-key"))
	viewB, err := f.keeper.DrawJointFivePartyAtHPlus2(
		f.ctx, taskB, segB, f.worker, nil, beacon, proverPool, verifierPool, "sm90", 100, 50_000,
	)
	require.NoError(t, err)
	envB, err := dispatch.SealKeyCommittingOpening(cekA, segB, viewB.PartyPubKeys, plaintextA)
	require.NoError(t, err)
	// Corrupt P1's wrapped CEK byte!
	envB.Recipients[dispatch.PartyIndexPrimaryProv].WrappedCEK[0] ^= 0xFF
	recipientsB := make([]types.RecipientWrappedKeyV1, dispatch.FivePartyCount)
	for i := 0; i < dispatch.FivePartyCount; i++ {
		recipientsB[i] = types.RecipientWrappedKeyV1{
			EphemeralPubKey: envB.Recipients[i].EphemeralPubKey[:],
			WrappedCek:      envB.Recipients[i].WrappedCEK[:],
		}
	}
	require.NoError(t, f.keeper.CommitKeyCommittingOpeningHeader(f.ctx, types.KeyCommittingOpeningHeaderV1{
		TaskId:           taskB[:],
		SegmentDigest:    segB[:],
		KcTag:            envB.KCTag[:],
		CiphertextSha256: envB.CiphertextSHA256[:],
		Recipients:       recipientsB,
	}))
	p1PrivB := privByPubHex[hex.EncodeToString(viewB.PartyPubKeys[dispatch.PartyIndexPrimaryProv])]
	validDLEQ96, err := dispatch.ProveDLEQDecryptionFault(envB, dispatch.PartyIndexPrimaryProv, p1PrivB)
	require.NoError(t, err)
	require.Len(t, validDLEQ96, 96)

	slashedDLEQ, err := f.keeper.AdjudicateDLEQDecryptionFault(f.ctx, types.DLEQFaultProofReportV1{
		TaskId:                  taskB[:],
		SegmentDigest:           segB[:],
		PartyIndex:              dispatch.PartyIndexPrimaryProv,
		ReporterOperatorAddress: viewB.PartyOperators[dispatch.PartyIndexPrimaryProv],
		DleqProof:               validDLEQ96[:],
	}, envB.Ciphertext)
	require.NoError(t, err)
	require.Equal(t, uint64(1_000_000_000), slashedDLEQ) // 25% of $4,000 = $1,000!

	// Case C: Honest encryption but corrupt payload -> MalformedOpeningReport (exit 30) wakes {V1,V2,V3} <0.5s DATA_FAULT vote!
	taskC := sha256.Sum256([]byte("task-five-party-malformed"))
	segC := sha256.Sum256([]byte("seg-five-party-malformed"))
	// Fund task_challenge_effect so reporting Prover receives ProverBaseFeeMicro=50,000!
	feeCoins, err := f.keeper.sessionCoins(f.ctx, 50_000)
	require.NoError(t, err)
	require.NoError(t, f.bank.SendCoinsFromAccountToModule(f.ctx, sdk.AccAddress(f.ownerRaw), types.ChallengeEffectModuleName, feeCoins))

	viewC, err := f.keeper.DrawJointFivePartyAtHPlus2(
		f.ctx, taskC, segC, f.worker, nil, beacon, proverPool, verifierPool, "sm90", 100, 50_000,
	)
	require.NoError(t, err)
	envC, err := dispatch.SealKeyCommittingOpening(cekA, segC, viewC.PartyPubKeys, []byte("TRUNCATED_BAD_TENSOR_BYTES"))
	require.NoError(t, err)
	recipientsC := make([]types.RecipientWrappedKeyV1, dispatch.FivePartyCount)
	for i := 0; i < dispatch.FivePartyCount; i++ {
		recipientsC[i] = types.RecipientWrappedKeyV1{
			EphemeralPubKey: envC.Recipients[i].EphemeralPubKey[:],
			WrappedCek:      envC.Recipients[i].WrappedCEK[:],
		}
	}
	require.NoError(t, f.keeper.CommitKeyCommittingOpeningHeader(f.ctx, types.KeyCommittingOpeningHeaderV1{
		TaskId:           taskC[:],
		SegmentDigest:    segC[:],
		KcTag:            envC.KCTag[:],
		CiphertextSha256: envC.CiphertextSHA256[:],
		Recipients:       recipientsC,
	}))
	p1OperatorC := viewC.PartyOperators[dispatch.PartyIndexPrimaryProv]
	require.NoError(t, f.keeper.ReportMalformedOpening(f.ctx, types.MalformedOpeningReportV1{
		TaskId:                taskC[:],
		SegmentDigest:         segC[:],
		ProverOperatorAddress: p1OperatorC,
		FaultOffset:           12,
		FaultExitCode:         30, // DATA_FAULT
	}))

	// 2 of 3 Panel Verifiers run <0.5s `go_verifier --check-opening-only` and vote DATA_FAULT!
	mDigest0 := MalformedOpeningVoteSigningDigest(chainID, taskC, segC, 0, true)
	mSig0 := dispatch.SignDigest(privByPubHex[hex.EncodeToString(viewC.PartyPubKeys[dispatch.PartyIndexVerifier1])], mDigest0)
	resolved, _, _, err := f.keeper.SubmitMalformedOpeningPanelVote(f.ctx, taskC, segC, 0, true, mSig0)
	require.NoError(t, err)
	require.False(t, resolved)

	mDigest1 := MalformedOpeningVoteSigningDigest(chainID, taskC, segC, 1, true)
	mSig1 := dispatch.SignDigest(privByPubHex[hex.EncodeToString(viewC.PartyPubKeys[dispatch.PartyIndexVerifier2])], mDigest1)
	resolved, slashedMalformed, paidProver, err := f.keeper.SubmitMalformedOpeningPanelVote(f.ctx, taskC, segC, 1, true, mSig1)
	require.NoError(t, err)
	require.True(t, resolved)
	require.Equal(t, uint64(750_000_000), slashedMalformed) // 25% of remaining $3,000 Worker bond = $750!
	require.Equal(t, uint64(50_000), paidProver)
	require.Equal(t, uint64(50_000), extHub.earnings[p1OperatorC])
}

// 5. Multimodal homogeneous env_class_id 3-Verifier panel draw, ceil(3.5 * W) scaled
// verify deadline, ProfileVersion/from_height gating, and new ADR-0047 tracks.
func TestADR0047HomogeneousEnvClassPanelScaledVerifyDeadlineAndProfileFromHeight(t *testing.T) {
	f := newDispatchFixtureAtHeight(t, 120)
	extHub := newADR0047TestHub(f.hub)
	f.keeper.hubKeeper = extHub

	// Verify new ADR-0047 tracks in profileAllowsTaskType & validateExecutionProfile.
	require.True(t, profileAllowsTaskType(shared.TrackSLP9VL, []shared.TaskType{shared.TaskType_TASK_TYPE_MULTIMODAL}, shared.TaskType_TASK_TYPE_MULTIMODAL))
	require.True(t, profileAllowsTaskType(shared.TrackSLP9Enc, []shared.TaskType{shared.TaskType_TASK_TYPE_EMBEDDING}, shared.TaskType_TASK_TYPE_EMBEDDING))
	require.True(t, profileAllowsTaskType(shared.TrackIVC4DistilledVideo, []shared.TaskType{shared.TaskType_TASK_TYPE_VIDEO_GENERATION}, shared.TaskType_TASK_TYPE_VIDEO_GENERATION))
	require.True(t, profileAllowsTaskType(shared.TrackSpeechTranscribeV1, []shared.TaskType{shared.TaskType_TASK_TYPE_SPEECH_GENERATION}, shared.TaskType_TASK_TYPE_SPEECH_GENERATION))

	modelID := bytes32(0x55)
	require.NoError(t, extHub.SetProfileADR0047Gate(f.ctx, hubtypes.ProfileADR0047Gate{
		ModelID:                    modelID,
		ProfileVersion:             1,
		TrackID:                    shared.TrackIVC4DistilledVideo,
		QuantSphere:                shared.QuantSphereW8A8G128,
		RequiredEnvClassID:         shared.EnvClassMatchSentinel,
		RequireWorkerEnvClassMatch: true,
		BaselineVerifyWorkUnits:    1_000,
		FromHeight:                 150,
	}))
	require.NoError(t, extHub.SetOperatorADR0047Capability(f.ctx, hubtypes.OperatorADR0047Capability{
		OperatorAddress:       f.worker,
		EnvClassID:            "sm90-h100-cuda12.6",
		SupportedTracks:       []string{shared.TrackIVC4DistilledVideo},
		SupportedQuantSpheres: []string{shared.QuantSphereW8A8G128},
	}))

	pool := []dispatch.EnvClassMember{
		{Slot: 1, Weight: 5_000_000, EnvClassID: "sm89-l40s-cuda12.6"},
		{Slot: 2, Weight: 1_000_000, EnvClassID: "sm90-h100-cuda12.6"},
		{Slot: 3, Weight: 8_000_000, EnvClassID: "sm89-l40s-cuda12.6"},
		{Slot: 4, Weight: 1_500_000, EnvClassID: "sm90-h100-cuda12.6"},
		{Slot: 5, Weight: 2_000_000, EnvClassID: "sm90-h100-cuda12.6"},
	}
	seed := sha256.Sum256([]byte("homogeneous-ivc4-panel-draw"))

	// Before from_height=150 -> rejected!
	_, _, err := f.keeper.DrawHomogeneousMultimodalPanel(f.ctx, modelID, 1, "sm90-h100-cuda12.6", pool, seed, 3, 149)
	require.ErrorContains(t, err, "from_height 150")

	// At from_height=150 -> strictly draws slots {2, 4, 5} (all sm90-h100-cuda12.6, zero sm89 contamination)!
	drawnSlots, resolvedEnv, err := f.keeper.DrawHomogeneousMultimodalPanel(f.ctx, modelID, 1, "sm90-h100-cuda12.6", pool, seed, 3, 150)
	require.NoError(t, err)
	require.Equal(t, "sm90-h100-cuda12.6", resolvedEnv)
	require.Len(t, drawnSlots, 3)
	for _, s := range drawnSlots {
		require.Contains(t, []uint32{2, 4, 5}, s)
	}

	// Verify ceil(3.5 * W) scaled verify vote window on TaskKey!
	taskID := bytes32(0xAB)
	taskKey := types.NewTaskKey(taskID)
	require.NoError(t, f.keeper.TaskCore.Set(f.ctx, taskKey, types.TaskCoreState{
		TaskId:         taskID,
		ModelId:        modelID,
		ProfileVersion: 1,
	}))
	require.NoError(t, f.keeper.WriteTaskAssignment(f.ctx, taskKey, types.TaskAssignmentState{
		TaskId:       taskID,
		WinnerWorker: f.worker,
	}))
	require.NoError(t, f.keeper.TaskBudget.Set(f.ctx, taskKey, types.TaskBudgetState{
		TaskId:          taskID,
		MaxOutputTokens: 2_000, // 2x baseline (1,000)
	}))
	// baseWindow = 20 blocks, W = 2000 / 1000 = 2.0 => ceil(3.5 * 20 * 2.0) = 140 blocks!
	scaled := f.keeper.ComputeTaskScaledVerifyVoteWindowBlocks(f.ctx, taskKey, 20)
	require.Equal(t, uint64(140), scaled)
}

// 6. Cross-language fixed byte vectors shared verbatim with trueopen-sdk/test/unit/adr0047.test.ts.
func TestADR0047CrossLanguageGoldenVectors(t *testing.T) {
	privBytes, err := hex.DecodeString("0101010101010101010101010101010101010101010101010101010101010101")
	require.NoError(t, err)
	priv := secp.PrivKeyFromBytes(privBytes)
	pubHex := hex.EncodeToString(priv.PubKey().SerializeCompressed())
	require.Equal(t, "031b84c5567b126440995d3ed5aaba0565d71e1834604819ff9c17f5e9d5dd078f", pubHex)

	var sid [32]byte
	for i := 0; i < 32; i++ {
		sid[i] = byte(i + 1)
	}
	cert := dispatch.SubLeaseCert{
		ChainID:       "trueopen-devnet-1",
		SessionID:     sid,
		NexusOperator: "trueopen1w9chzut3w9chzut3w9chzut3w9chzut30plamu",
		EpochStart:    100,
		EpochEnd:      102,
		SubLeaseSeq:   7,
		MaxCapMicro:   2_500_000,
	}
	digest, err := cert.Digest()
	require.NoError(t, err)
	require.NoError(t, cert.Sign(priv))
	require.NoError(t, cert.Verify(priv.PubKey().SerializeCompressed()))

	emptyRoot, err := dispatch.BuildMST2D(dispatch.DomainMST2DV1, nil)
	require.NoError(t, err)

	makePayload := func(tag byte) [32]byte {
		var h [32]byte
		for i := range h {
			h[i] = tag + byte(i)
		}
		return h
	}
	leaves := []dispatch.MSTLeaf2D{
		{PayloadHash: makePayload(0x10), FeeMicro: 120_000, AuditWorkTokens: 1_024},
		{PayloadHash: makePayload(0x20), FeeMicro: 230_000, AuditWorkTokens: 2_048},
		{PayloadHash: makePayload(0x30), FeeMicro: 340_000, AuditWorkTokens: 4_096},
		{PayloadHash: makePayload(0x40), FeeMicro: 110_000, AuditWorkTokens: 512},
		{PayloadHash: makePayload(0x50), FeeMicro: 200_000, AuditWorkTokens: 3_000},
	}
	root5, err := dispatch.BuildMST2D(dispatch.DomainMST2DV1, leaves)
	require.NoError(t, err)
	require.Equal(t, uint64(1_000_000), root5.FeeMicro)
	require.Equal(t, uint64(10_680), root5.AuditWorkTokens)

	selIdx, selLeaf, proof, localOff, err := dispatch.SelectMST2DByWorkOffset(dispatch.DomainMST2DV1, leaves, 5_000)
	require.NoError(t, err)
	require.Equal(t, uint64(2), selIdx)
	require.Equal(t, uint64(1_928), localOff) // 5000 - (1024 + 2048) = 1928
	ok, gotLocal := dispatch.VerifyMST2DWorkSelectionProof(dispatch.DomainMST2DV1, root5, selLeaf, selIdx, uint64(len(leaves)), 5_000, proof)
	require.True(t, ok)
	require.Equal(t, localOff, gotLocal)

	require.Equal(t, "2254164268d3075477850ed391824213925ac1c40fb63bcaccd0679c60ef8b3d", hex.EncodeToString(digest[:]))
	require.Equal(t, "86d177c53c427eed7c7eaf8a0faf9613a3012393b1896610bcb26ec4c7d9b0e636340cf2d25b20de95de4cc01fb2c298267fece10479ddefa98021d924e81409", hex.EncodeToString(cert.SessionSig))
	require.Equal(t, "7b6a40fa367d401852b92e15d17c891adc9cadef6405e921cbaf9ee0a73c894e", hex.EncodeToString(emptyRoot.Hash[:]))
	require.Equal(t, "840ab8f286d619214f59359621e29a848aceb5975080b99bf29237c5af38e123", hex.EncodeToString(root5.Hash[:]))
}
