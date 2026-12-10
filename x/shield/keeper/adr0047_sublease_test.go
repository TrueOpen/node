package keeper

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/TrueOpen/wire/dispatch"
	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/shield/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

type mockADR0047ShieldTaskKeeper struct {
	*mockShieldTaskKeeper
	allocations map[string]dispatch.SubLeaseAllocation
}

func (m *mockADR0047ShieldTaskKeeper) RegisterSubLeaseCert(_ context.Context, certProto tasktypes.SubLeaseCertV1, sessionPubCompressed []byte) ([32]byte, dispatch.SubLeaseAllocation, error) {
	var sid [32]byte
	copy(sid[:], certProto.SessionId)
	cert := dispatch.SubLeaseCert{
		ChainID:       certProto.ChainId,
		SessionID:     sid,
		NexusOperator: certProto.NexusOperatorAddress,
		EpochStart:    certProto.EpochStart,
		EpochEnd:      certProto.EpochEnd,
		SubLeaseSeq:   certProto.SubLeaseSeq,
		MaxCapMicro:   certProto.MaxCapMicro,
		SessionSig:    bytes.Clone(certProto.SessionSignature),
	}
	if err := cert.Verify(sessionPubCompressed); err != nil {
		return [32]byte{}, dispatch.SubLeaseAllocation{}, err
	}
	digest, err := cert.Digest()
	if err != nil {
		return [32]byte{}, dispatch.SubLeaseAllocation{}, err
	}
	rec, ok := m.sessions[string(certProto.SessionId)]
	if !ok {
		return [32]byte{}, dispatch.SubLeaseAllocation{}, fmt.Errorf("unknown session")
	}
	var existing []dispatch.SubLeaseAllocation
	for _, a := range m.allocations {
		existing = append(existing, a)
	}
	if err := dispatch.ValidateSessionSubLeaseEscrow(existing, 100, cert.MaxCapMicro, rec.balance); err != nil {
		return [32]byte{}, dispatch.SubLeaseAllocation{}, err
	}
	alloc := dispatch.SubLeaseAllocation{
		CertDigest:    digest,
		NexusOperator: cert.NexusOperator,
		MaxCapMicro:   cert.MaxCapMicro,
	}
	m.allocations[string(digest[:])] = alloc
	return digest, alloc, nil
}

func (m *mockADR0047ShieldTaskKeeper) TriggerSessionSubLeaseTakeover(_ context.Context, _ []byte, oldNexusOperator string, _ string, takeoverHeight uint64) (int, error) {
	count := 0
	for k, a := range m.allocations {
		if a.TakeoverHeight == 0 && (oldNexusOperator == "" || a.NexusOperator == oldNexusOperator) {
			a.TakeoverHeight = takeoverHeight
			m.allocations[k] = a
			count++
		}
	}
	return count, nil
}

func (m *mockADR0047ShieldTaskKeeper) SessionLockedSubLeaseCapAtHeight(_ context.Context, _ []byte, currentHeight uint64) (uint64, error) {
	var total uint64
	for _, a := range m.allocations {
		total += a.LockedCapAtHeight(currentHeight) - a.SettledMicro
	}
	return total, nil
}

func TestShieldedIsolatedSessionRollingSubLeaseAndDrainingTakeover(t *testing.T) {
	env := newShieldTestEnv(t)
	extTask := &mockADR0047ShieldTaskKeeper{
		mockShieldTaskKeeper: env.task,
		allocations:          map[string]dispatch.SubLeaseAllocation{},
	}
	env.k.taskKeeper = extTask

	var sessionID [32]byte
	copy(sessionID[:], bytes.Repeat([]byte{0xA5}, 32))
	extTask.sessions[string(sessionID[:])] = &mockShieldSessionRecord{
		refundOwnerBinding: bytes.Repeat([]byte{0xB6}, 32),
		balance:            1_000_000,
	}

	var privScalar secp.ModNScalar
	privScalar.SetInt(77)
	isolatedSessionPriv := secp.NewPrivateKey(&privScalar)
	isolatedSessionPub := isolatedSessionPriv.PubKey().SerializeCompressed()

	nexusA := "trueopen1w9chzut3w9chzut3w9chzut3w9chzut30plamu"
	nexusB := "trueopen1xvenxvenxvenxvenxvenxvenxvenxven7n5qcc"

	cert := dispatch.SubLeaseCert{
		ChainID:       env.ctx.ChainID(),
		SessionID:     sessionID,
		NexusOperator: nexusA,
		EpochStart:    10,
		EpochEnd:      12, // 2-Epoch (120s) rolling SubLeaseCert
		SubLeaseSeq:   1,
		MaxCapMicro:   600_000,
	}
	require.NoError(t, cert.Sign(isolatedSessionPriv))

	certProto := tasktypes.SubLeaseCertV1{
		ChainId:              cert.ChainID,
		SessionId:            sessionID[:],
		NexusOperatorAddress: cert.NexusOperator,
		EpochStart:           cert.EpochStart,
		EpochEnd:             cert.EpochEnd,
		SubLeaseSeq:          cert.SubLeaseSeq,
		MaxCapMicro:          cert.MaxCapMicro,
		SessionSignature:     cert.SessionSig,
	}

	// Unregistered session in x/shield must be rejected.
	_, _, err := env.k.RegisterShieldedSessionSubLeaseCert(env.ctx, certProto, isolatedSessionPub)
	require.ErrorContains(t, err, "not a registered x/shield isolated session")

	// Register active shielded session refund state in x/shield.
	require.NoError(t, env.k.SessionRefundStates.Set(env.ctx, types.Hash32Key(sessionID[:]), types.ShieldSessionRefundStateV1{
		SessionId:     sessionID[:],
		NextPayoutSeq: 1,
	}))

	// Valid 120s rolling SubLeaseCert succeeds.
	digest, alloc, err := env.k.RegisterShieldedSessionSubLeaseCert(env.ctx, certProto, isolatedSessionPub)
	require.NoError(t, err)
	require.Equal(t, uint64(600_000), alloc.MaxCapMicro)
	require.NotEqual(t, [32]byte{}, digest)

	// Trigger takeover to Nexus_B -> freezes Nexus_A sublease into 30-block DRAINING at height 200.
	transitioned, err := env.k.TriggerShieldedSessionTakeover(env.ctx, sessionID[:], nexusA, nexusB, 200)
	require.NoError(t, err)
	require.Equal(t, 1, transitioned)

	// Locked during [200, 230), 100% auto-unlocked at 230!
	lockedDuring, err := extTask.SessionLockedSubLeaseCapAtHeight(env.ctx, sessionID[:], 229)
	require.NoError(t, err)
	require.Equal(t, uint64(600_000), lockedDuring)

	lockedAfter30Blocks, err := extTask.SessionLockedSubLeaseCapAtHeight(env.ctx, sessionID[:], 230)
	require.NoError(t, err)
	require.Zero(t, lockedAfter30Blocks)

	// Once inactive, shielded session rejects new SubLeaseCerts.
	require.NoError(t, env.k.SessionRefundStates.Set(env.ctx, types.Hash32Key(sessionID[:]), types.ShieldSessionRefundStateV1{
		SessionId:     sessionID[:],
		NextPayoutSeq: 0,
	}))
	_, _, err = env.k.RegisterShieldedSessionSubLeaseCert(env.ctx, certProto, isolatedSessionPub)
	require.ErrorContains(t, err, "inactive")
}
