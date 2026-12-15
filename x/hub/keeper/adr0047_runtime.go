package keeper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"

	"cosmossdk.io/collections"
	"github.com/TrueOpen/wire/dispatch"
	sdk "github.com/cosmos/cosmos-sdk/types"

	internaltypes "github.com/TrueOpen/node/x/hub/internal/types"
	"github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
)

// SetOperatorADR0047Capability validates and persists an operator's ADR-0047
// hardware env_class_id, verification tracks, quantization spheres, staked Pool-P
// Prover bond ($2,000 floor), and 60% in-flight verification work-unit capacity.

// ResetDisabledADR0047InFlightWorkUnits zeroes any stale InFlightVerifyWorkUnits
// counters accumulated under pre-disablement binaries during the
// v0.6.12-multimodal-asr upgrade (R2-node-03).
func (k Keeper) ResetDisabledADR0047InFlightWorkUnits(ctx context.Context) error {
	iter, err := k.OperatorADR0047Capability.Iterate(ctx, nil)
	if err != nil {
		return err
	}
	type update struct {
		key string
		rec internaltypes.OperatorADR0047CapabilityRecord
	}
	var dirty []update
	for ; iter.Valid(); iter.Next() {
		kv, kvErr := iter.KeyValue()
		if kvErr != nil {
			_ = iter.Close()
			return kvErr
		}
		if kv.Value.InFlightVerifyWorkUnits != 0 {
			rec := kv.Value
			rec.InFlightVerifyWorkUnits = 0
			dirty = append(dirty, update{key: kv.Key, rec: rec})
		}
	}
	if err := iter.Close(); err != nil {
		return err
	}
	for _, u := range dirty {
		if err := k.OperatorADR0047Capability.Set(ctx, u.key, u.rec); err != nil {
			return err
		}
	}
	return nil
}
func (k Keeper) SetOperatorADR0047Capability(ctx context.Context, cap types.OperatorADR0047Capability) error {
	addrBytes, canonicalAddr, err := k.requireCanonicalAddress("operator_address", cap.OperatorAddress)
	if err != nil {
		return err
	}
	cap.OperatorAddress = canonicalAddr
	if cap.IsProver {
		bond, exists, err := k.loadServiceBond(ctx, canonicalAddr)
		if err != nil {
			return err
		}
		if exists && types.IsLiveServiceBondStatus(bond.Status) && cap.ProverBondMicro == 0 {
			cap.ProverBondMicro = bond.ActiveBond
		}
		if exists && (!types.IsLiveServiceBondStatus(bond.Status) || bond.ActiveBond < cap.ProverBondMicro) {
			return fmt.Errorf("Prover %s active ServiceBond %d does not cover ProverBondMicro %d", canonicalAddr, bond.ActiveBond, cap.ProverBondMicro)
		}
	}
	if err := cap.Validate(); err != nil {
		return err
	}
	rec := internaltypes.OperatorADR0047CapabilityRecord{
		OperatorAddress:             addrBytes,
		EnvClassId:                  cap.EnvClassID,
		SupportedTracks:             append([]string(nil), cap.SupportedTracks...),
		SupportedQuantSpheres:       append([]string(nil), cap.SupportedQuantSpheres...),
		HpkePubKey:                  bytes.Clone(cap.HPKEPubKey),
		IsProver:                    cap.IsProver,
		ProverBondMicro:             cap.ProverBondMicro,
		MaxEpochVerifyCapacityUnits: cap.MaxEpochVerifyCapacityUnits,
		InFlightVerifyWorkUnits:     cap.InFlightVerifyWorkUnits,
		EffectiveFromHeight:         cap.EffectiveFromHeight,
	}
	return k.OperatorADR0047Capability.Set(ctx, canonicalAddr, rec)
}

// GetOperatorADR0047Capability returns the stored ADR-0047 capability for operatorAddress.
func (k Keeper) GetOperatorADR0047Capability(ctx context.Context, operatorAddress string) (types.OperatorADR0047Capability, bool, error) {
	_, canonicalAddr, err := k.requireCanonicalAddress("operator_address", operatorAddress)
	if err != nil {
		return types.OperatorADR0047Capability{}, false, err
	}
	rec, err := k.OperatorADR0047Capability.Get(ctx, canonicalAddr)
	if errors.Is(err, collections.ErrNotFound) {
		return types.OperatorADR0047Capability{}, false, nil
	}
	if err != nil {
		return types.OperatorADR0047Capability{}, false, err
	}
	return types.OperatorADR0047Capability{
		OperatorAddress:             canonicalAddr,
		EnvClassID:                  rec.EnvClassId,
		SupportedTracks:             append([]string(nil), rec.SupportedTracks...),
		SupportedQuantSpheres:       append([]string(nil), rec.SupportedQuantSpheres...),
		HPKEPubKey:                  bytes.Clone(rec.HpkePubKey),
		IsProver:                    rec.IsProver,
		ProverBondMicro:             rec.ProverBondMicro,
		MaxEpochVerifyCapacityUnits: rec.MaxEpochVerifyCapacityUnits,
		InFlightVerifyWorkUnits:     rec.InFlightVerifyWorkUnits,
		EffectiveFromHeight:         rec.EffectiveFromHeight,
	}, true, nil
}

// SetProfileADR0047Gate configures an ADR-0047 ProfileVersion from_height activation
// gate, track/quantization binding, homogeneous env_class_id enforcement, and
// baseline verification work units for ceil(3.5 * W) deadline scaling.
func (k Keeper) SetProfileADR0047Gate(ctx context.Context, gate types.ProfileADR0047Gate) error {
	if err := gate.Validate(); err != nil {
		return err
	}
	if _, found, err := k.loadProfile(ctx, gate.ModelID, gate.ProfileVersion); err != nil {
		return err
	} else if !found {
		return fmt.Errorf("profile %x/%d is not registered", gate.ModelID, gate.ProfileVersion)
	}
	rec := internaltypes.ProfileADR0047GateRecord{
		ModelId:                    bytes.Clone(gate.ModelID),
		ProfileVersion:             gate.ProfileVersion,
		TrackId:                    gate.TrackID,
		QuantSphere:                gate.QuantSphere,
		RequiredEnvClassId:         gate.RequiredEnvClassID,
		RequireWorkerEnvClassMatch: gate.RequireWorkerEnvClassMatch || gate.RequiredEnvClassID == shared.EnvClassMatchSentinel,
		BaselineVerifyWorkUnits:    gate.BaselineVerifyWorkUnits,
		FromHeight:                 gate.FromHeight,
	}
	return k.ProfileADR0047Gate.Set(ctx, types.NewProfileStateKey(gate.ModelID, gate.ProfileVersion), rec)
}

// GetProfileADR0047Gate returns any configured ADR-0047 gate for (modelID, profileVersion).
func (k Keeper) GetProfileADR0047Gate(ctx context.Context, modelID []byte, profileVersion uint32) (types.ProfileADR0047Gate, bool, error) {
	if len(modelID) != shared.Hash32KeySize || profileVersion == 0 {
		return types.ProfileADR0047Gate{}, false, nil
	}
	rec, err := k.ProfileADR0047Gate.Get(ctx, types.NewProfileStateKey(modelID, profileVersion))
	if errors.Is(err, collections.ErrNotFound) {
		return types.ProfileADR0047Gate{}, false, nil
	}
	if err != nil {
		return types.ProfileADR0047Gate{}, false, err
	}
	return types.ProfileADR0047Gate{
		ModelID:                    bytes.Clone(rec.ModelId),
		ProfileVersion:             rec.ProfileVersion,
		TrackID:                    rec.TrackId,
		QuantSphere:                rec.QuantSphere,
		RequiredEnvClassID:         rec.RequiredEnvClassId,
		RequireWorkerEnvClassMatch: rec.RequireWorkerEnvClassMatch,
		BaselineVerifyWorkUnits:    rec.BaselineVerifyWorkUnits,
		FromHeight:                 rec.FromHeight,
	}, true, nil
}

// CheckProfileADR0047Admission enforces the ProfileVersion / from_height gate
// during task admission and profile transitions.
func (k Keeper) CheckProfileADR0047Admission(ctx context.Context, modelID []byte, profileVersion uint32, currentHeight uint64) error {
	gate, found, err := k.GetProfileADR0047Gate(ctx, modelID, profileVersion)
	if err != nil || !found {
		return err
	}
	if gate.FromHeight > 0 && currentHeight < gate.FromHeight {
		return fmt.Errorf("profile %x/%d capability gate is inactive until from_height %d (current=%d)",
			modelID, profileVersion, gate.FromHeight, currentHeight)
	}
	return nil
}

// CheckOperatorADR0047ProfileEligibility verifies that operatorAddress satisfies
// a profile's from_height gate, track_id, quant_sphere, homogeneous env_class_id,
// and 60% in-flight verification work-unit admission gate.
func (k Keeper) CheckOperatorADR0047ProfileEligibility(
	ctx context.Context,
	operatorAddress string,
	modelID []byte,
	profileVersion uint32,
	workerEnvClassID string,
	candidateVerifyWorkUnits uint64,
	currentHeight uint64,
) error {
	gate, hasGate, err := k.GetProfileADR0047Gate(ctx, modelID, profileVersion)
	if err != nil {
		return err
	}
	cap, hasCap, err := k.GetOperatorADR0047Capability(ctx, operatorAddress)
	if err != nil {
		return err
	}
	if hasCap && cap.EffectiveFromHeight > currentHeight {
		return fmt.Errorf("operator %s ADR-0047 capability not effective until height %d", operatorAddress, cap.EffectiveFromHeight)
	}
	if hasCap && cap.MaxEpochVerifyCapacityUnits > 0 && candidateVerifyWorkUnits > 0 {
		if !dispatch.ShouldVerifierHandraise(cap.InFlightVerifyWorkUnits, candidateVerifyWorkUnits, cap.MaxEpochVerifyCapacityUnits) {
			return fmt.Errorf("operator %s exceeds 60%% in-flight verification work-unit cap (%d + %d > 60%% of %d)",
				operatorAddress, cap.InFlightVerifyWorkUnits, candidateVerifyWorkUnits, cap.MaxEpochVerifyCapacityUnits)
		}
	}
	if !hasGate {
		return nil
	}
	if gate.FromHeight > 0 && currentHeight < gate.FromHeight {
		return fmt.Errorf("profile %x/%d capability gate not active until height %d", modelID, profileVersion, gate.FromHeight)
	}
	requiredEnv := gate.RequiredEnvClassID
	if requiredEnv == shared.EnvClassMatchSentinel {
		requiredEnv = workerEnvClassID
	} else if gate.RequireWorkerEnvClassMatch && requiredEnv == "" {
		requiredEnv = workerEnvClassID
	}
	requiresCapability := gate.TrackID != "" || gate.QuantSphere != "" || requiredEnv != ""
	if requiresCapability && !hasCap {
		return fmt.Errorf("operator %s lacks required ADR-0047 capability record for gated profile %x/%d",
			operatorAddress, modelID, profileVersion)
	}
	if !cap.SupportsTrack(gate.TrackID) {
		return fmt.Errorf("operator %s does not support required track %q", operatorAddress, gate.TrackID)
	}
	if !cap.SupportsQuantSphere(gate.QuantSphere) {
		return fmt.Errorf("operator %s does not support required quantization sphere %q", operatorAddress, gate.QuantSphere)
	}
	if requiredEnv != "" && cap.EnvClassID != requiredEnv {
		return fmt.Errorf("operator %s env_class_id %q does not match homogeneous requirement %q",
			operatorAddress, cap.EnvClassID, requiredEnv)
	}
	return nil
}

// AdjustVerifierInFlightWorkUnits updates an operator's tracked in-flight
// verification work units for the 60% handraise admission gate.
func (k Keeper) AdjustVerifierInFlightWorkUnits(ctx context.Context, operatorAddress string, delta int64) error {
	cap, found, err := k.GetOperatorADR0047Capability(ctx, operatorAddress)
	if err != nil || !found {
		return err
	}
	if delta >= 0 {
		next, addErr := dispatch.CheckedAddUint64(cap.InFlightVerifyWorkUnits, uint64(delta))
		if addErr != nil {
			return addErr
		}
		cap.InFlightVerifyWorkUnits = next
	} else {
		sub := uint64(-delta)
		if sub >= cap.InFlightVerifyWorkUnits {
			cap.InFlightVerifyWorkUnits = 0
		} else {
			cap.InFlightVerifyWorkUnits -= sub
		}
	}
	return k.SetOperatorADR0047Capability(ctx, cap)
}

// EligibleStakedProverPool returns all staked Pool-P Provers meeting
// ProverBond >= minBondMicro (default $2,000 = 2_000_000_000 micro), active
// non-tombstoned ServiceBond, and registered 33-byte HPKE public key, in
// deterministic ascending slot order.
func (k Keeper) EligibleStakedProverPool(ctx context.Context, minBondMicro uint64) ([]types.ProverCandidateMember, error) {
	if minBondMicro < types.MinimumProverBondMicro {
		minBondMicro = types.MinimumProverBondMicro
	}
	iter, err := k.OperatorADR0047Capability.Iterate(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer iter.Close()

	var out []types.ProverCandidateMember
	var syntheticSlot uint32 = 100_000
	for ; iter.Valid(); iter.Next() {
		operatorAddr, err := iter.Key()
		if err != nil {
			return nil, err
		}
		rec, err := iter.Value()
		if err != nil {
			return nil, err
		}
		if !rec.IsProver || rec.ProverBondMicro < minBondMicro || len(rec.HpkePubKey) != 33 {
			continue
		}
		bond, exists, err := k.loadServiceBond(ctx, operatorAddr)
		if err != nil {
			return nil, err
		}
		if !exists || bond.Status == types.ServiceBondStatusTombstoned || bond.ActiveBond < minBondMicro {
			continue
		}
		slot := syntheticSlot
		syntheticSlot++
		if slotRec, slotErr := k.ReadOperatorCandidateSlot(ctx, operatorAddr); slotErr == nil && slotRec.Slot > 0 {
			slot = slotRec.Slot
		}
		weight := rec.ProverBondMicro
		if bond.ActiveBond < weight {
			weight = bond.ActiveBond
		}
		out = append(out, types.ProverCandidateMember{
			Slot:            slot,
			OperatorAddress: operatorAddr,
			Weight:          weight,
			ProverBondMicro: weight,
			HPKEPubKey:      bytes.Clone(rec.HpkePubKey),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slot < out[j].Slot })
	return out, nil
}

// ApplyADR0047Slash executes an ADR-0047 bond slash (e.g. 25% = 2500 bps deterrent
// slash, or minor late fee slash) to Treasury, and when jail == true increments
// the operator's global jail/penalty state.
func (k Keeper) ApplyADR0047Slash(
	ctx context.Context,
	operatorAddress string,
	duty shared.Duty,
	slashBps uint32,
	jail bool,
	sourceTag string,
	sourceDigest []byte,
	height uint64,
) (uint64, bool, error) {
	if height == 0 {
		return 0, false, fmt.Errorf("slash height must be > 0")
	}
	if uint64(slashBps) > types.ObjectiveForgerySlashDenom {
		return 0, false, fmt.Errorf("slash_bps %d exceeds 10000", slashBps)
	}
	_, canonicalAddr, err := k.requireCanonicalAddress("operator_address", operatorAddress)
	if err != nil {
		return 0, false, err
	}
	role, err := roleFromDuty(duty)
	if err != nil {
		return 0, false, err
	}

	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cacheCtx, commit := sdkCtx.CacheContext()
	cctx := sdk.WrapSDKContext(cacheCtx)

	bond, exists, err := k.loadServiceBond(cctx, canonicalAddr)
	if err != nil {
		return 0, false, err
	}
	if !exists {
		return 0, false, fmt.Errorf("service bond for %s not found", canonicalAddr)
	}

	summarySeed := sha256.Sum256(append(append([]byte("TRUEOPEN_ADR0047_SLASH_V1:"+sourceTag+":"+canonicalAddr), sourceDigest...), dispatch.Uint64(height)...))
	var slashed uint64
	if slashBps > 0 && bond.ActiveBond > 0 {
		requested := types.SlashByFraction(bond.ActiveBond, uint64(slashBps), types.ObjectiveForgerySlashDenom)
		if requested > 0 {
			res, slashErr := k.applyServiceSlashInCache(cctx, ApplyServiceSlashRequest{
				OperatorAddress: canonicalAddr,
				Duty:            duty,
				TaskID:          summarySeed[:],
				Requested:       requested,
				Height:          height,
				SummaryID:       summarySeed[:],
				SourceKind:      types.SlashSourceKind_SLASH_SOURCE_KIND_ROLE_FAULT,
				SourceID:        summarySeed[:],
				Destination:     types.SlashDestination_SLASH_DESTINATION_TREASURY,
			})
			if slashErr != nil {
				return 0, false, slashErr
			}
			slashed = res.Applied
			if res.Applied > 0 || res.Unfilled > 0 {
				emitRoleSlashedEvent(cctx, duty, canonicalAddr, summarySeed[:], res, types.FaultTypeAnchorReject)
			}
		}
	}

	jailed := false
	if jail {
		if err := k.applyPenaltyForFault(cctx, canonicalAddr, duty, types.FaultTypeAnchorReject, height); err != nil {
			return 0, false, err
		}
		before, err := k.GetJail(cctx, canonicalAddr, role)
		if err != nil {
			return 0, false, err
		}
		after, tombstoned, err := k.incJail(cctx, canonicalAddr, role, height, types.EventLifecycleReason_EVENT_LIFECYCLE_REASON_OBJECTIVE_FAULT)
		if err != nil {
			return 0, false, err
		}
		jailed = tombstoned || after.JailCount > before.JailCount
	}

	commit()
	return slashed, jailed, nil
}
