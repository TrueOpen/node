package keeper

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"sort"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	shared "github.com/TrueOpen/node/x/shared/types"
	"github.com/TrueOpen/node/x/task/types"
)

// V1 protocol, C3: the registries — the operator's reference Verifier group
// (x/gov), the operator's own exempt validators (x/gov), and the environment
// class a node declares. All three messages are refused while the V1
// protocol is off in the parameters in force, so a chain that never enables
// it writes none of these stores.

const maxReferenceEntriesPerTx = 16

func (k Keeper) v1RequireOn(ctx context.Context) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if !v1TaskEnabled(params) {
		return errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "the V1 protocol is not enabled")
	}
	return nil
}

func (k Keeper) v1RequireGovernance(authority string) error {
	raw, err := k.addressCodec.StringToBytes(authority)
	if err != nil || !bytes.Equal(raw, k.authority) {
		return status.Error(codes.PermissionDenied, "signer is not x/gov")
	}
	return nil
}

// SetReferenceVerifiers registers the reference Verifier group. An entry
// replaces the operator's row; an inactive entry without models removes it.
// The coverage of every (model, environment class) the old or new row named
// is refreshed (R3-08).
func (m msgServer) SetReferenceVerifiers(ctx context.Context, req *types.MsgSetReferenceVerifiers) (*types.MsgSetReferenceVerifiersResponse, error) {
	if req == nil || len(req.Entries) == 0 || len(req.Entries) > maxReferenceEntriesPerTx {
		return nil, errorsmod.Wrapf(types.ErrInvalidV1PanelRegistry, "entries must hold 1..%d rows", maxReferenceEntriesPerTx)
	}
	if err := m.k.v1RequireGovernance(req.Authority); err != nil {
		return nil, err
	}
	if err := m.k.v1RequireOn(ctx); err != nil {
		return nil, err
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	type pair struct {
		model []byte
		env   string
	}
	var touched []pair
	for _, entry := range req.Entries {
		raw, operator, err := m.k.canonicalAddress("operator_address", entry.OperatorAddress)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if seen[operator] {
			return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "entries repeat an operator")
		}
		seen[operator] = true
		if len(entry.ModelIds) > types.V1MaxReferenceModels || len(entry.EnvClassIds) > types.V1MaxReferenceEnvClasses {
			return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "too many models or environment classes")
		}
		for i, model := range entry.ModelIds {
			if len(model) != types.Hash32Len || (i > 0 && bytes.Compare(entry.ModelIds[i-1], model) >= 0) {
				return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "model_ids must be strictly ascending Hash32 values")
			}
		}
		for i, env := range entry.EnvClassIds {
			if !hubtypes.ValidEnvClassIDV1(env) || (i > 0 && entry.EnvClassIds[i-1] >= env) {
				return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "env_class_ids must be strictly ascending valid ids")
			}
		}
		old, err := m.k.V1C3.Reference.Get(ctx, raw)
		exists := err == nil
		if err != nil && !errIsNotFound(err) {
			return nil, err
		}
		if exists {
			for _, model := range old.ModelIds {
				for _, env := range old.EnvClassIds {
					touched = append(touched, pair{model, env})
				}
			}
		} else {
			count, err := v1CountKeys(ctx, m.k.V1C3.Reference, types.V1MaxReferenceVerifiers)
			if err != nil {
				return nil, err
			}
			if count >= types.V1MaxReferenceVerifiers {
				return nil, errorsmod.Wrapf(types.ErrInvalidV1PanelRegistry, "at most %d reference Verifiers", types.V1MaxReferenceVerifiers)
			}
		}
		if !entry.Active && len(entry.ModelIds) == 0 {
			if exists {
				if err := m.k.V1C3.Reference.Remove(ctx, raw); err != nil {
					return nil, err
				}
			}
			continue
		}
		state := types.ReferenceVerifierState{OperatorAddress: operator, Active: entry.Active,
			ModelIds: entry.ModelIds, EnvClassIds: entry.EnvClassIds}
		if err := m.k.V1C3.Reference.Set(ctx, raw, state); err != nil {
			return nil, err
		}
		for _, model := range entry.ModelIds {
			for _, env := range entry.EnvClassIds {
				touched = append(touched, pair{model, env})
			}
		}
	}
	sort.SliceStable(touched, func(i, j int) bool {
		if c := bytes.Compare(touched[i].model, touched[j].model); c != 0 {
			return c < 0
		}
		return touched[i].env < touched[j].env
	})
	for i, p := range touched {
		if i > 0 && bytes.Equal(touched[i-1].model, p.model) && touched[i-1].env == p.env {
			continue
		}
		if err := m.k.v1RefreshCoverage(ctx, p.model, p.env, height); err != nil {
			return nil, err
		}
	}
	return &types.MsgSetReferenceVerifiersResponse{Updated: uint32(len(req.Entries))}, nil
}

func v1CountKeys[K, V any](ctx context.Context, m collections.Map[K, V], limit int) (int, error) {
	iter, err := m.Iterate(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer iter.Close()
	count := 0
	for ; iter.Valid() && count < limit; iter.Next() {
		count++
	}
	return count, nil
}

// SetOperatorExemptValidators registers or removes validators the operator
// runs, exempt from the third-party Worker separation.
func (m msgServer) SetOperatorExemptValidators(ctx context.Context, req *types.MsgSetOperatorExemptValidators) (*types.MsgSetOperatorExemptValidatorsResponse, error) {
	if req == nil || len(req.ValidatorAddresses) == 0 || len(req.ValidatorAddresses) > types.V1MaxExemptValidatorsPerTx {
		return nil, errorsmod.Wrapf(types.ErrInvalidV1PanelRegistry, "validator_addresses must hold 1..%d addresses", types.V1MaxExemptValidatorsPerTx)
	}
	if err := m.k.v1RequireGovernance(req.Authority); err != nil {
		return nil, err
	}
	if err := m.k.v1RequireOn(ctx); err != nil {
		return nil, err
	}
	if m.k.stakingKeeper == nil {
		return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "the validator address codec is unavailable")
	}
	codec := m.k.stakingKeeper.ValidatorAddressCodec()
	updated := uint32(0)
	for _, address := range req.ValidatorAddresses {
		raw, err := codec.StringToBytes(address)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "validator address is invalid")
		}
		canonical, err := codec.BytesToString(raw)
		if err != nil || canonical != address {
			return nil, status.Error(codes.InvalidArgument, "validator address is not canonical")
		}
		has, err := m.k.V1C3.ExemptValidator.Has(ctx, canonical)
		if err != nil {
			return nil, err
		}
		switch {
		case req.Exempt && !has:
			if err := m.k.V1C3.ExemptValidator.Set(ctx, canonical, types.ExemptValidatorState{ValidatorAddress: canonical}); err != nil {
				return nil, err
			}
			updated++
		case !req.Exempt && has:
			if err := m.k.V1C3.ExemptValidator.Remove(ctx, canonical); err != nil {
				return nil, err
			}
			updated++
		}
	}
	return &types.MsgSetOperatorExemptValidatorsResponse{Updated: updated}, nil
}

// DeclareOperatorEnvClass records a node's environment class. The class must
// be allowed by the model named in the request (S1). A node locked to the
// Verifier role joins the class's panel pool (at most
// V1MaxVerifiersPerEnvClass operators); a node that changes class leaves the
// old pool. A node with open Worker obligations (an active task, an
// unsettled batch, a V1 audit, a late submission) keeps its class: the class
// of each task is frozen at dispatch, and this keeps the record the same as
// what the tasks in flight were dispatched under. A pool change reaches a
// panel only through the next pool snapshot of the (model, class), taken
// before the seed of any task it serves is known (H2).
func (m msgServer) DeclareOperatorEnvClass(ctx context.Context, req *types.MsgDeclareOperatorEnvClass) (*types.MsgDeclareOperatorEnvClassResponse, error) {
	if req == nil || !hubtypes.ValidEnvClassIDV1(req.EnvClassId) {
		return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "env_class_id is not a valid environment class id")
	}
	if len(req.ModelId) != types.Hash32Len {
		return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "model_id must be Hash32")
	}
	if err := m.k.v1RequireOn(ctx); err != nil {
		return nil, err
	}
	raw, operator, err := m.k.canonicalAddress("operator_address", req.OperatorAddress)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	hub, err := m.k.v1C3Hub()
	if err != nil {
		return nil, err
	}
	bond, exists, err := hub.V1VerifierBond(ctx, operator)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "operator has no service bond")
	}
	audit, ok := m.k.v1Hub()
	if !ok {
		return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "the Hub keeper does not support the V1 audit")
	}
	config, found, err := audit.GetModelAuditConfig(ctx, req.ModelId)
	if err != nil {
		return nil, err
	}
	allowed := false
	for _, id := range config.AllowedEnvClassIds {
		allowed = allowed || (found && id == req.EnvClassId)
	}
	if !allowed {
		return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "the model does not allow the environment class")
	}
	height, err := currentBlockHeight(ctx)
	if err != nil {
		return nil, err
	}
	old, err := m.k.V1C3.EnvClass.Get(ctx, raw)
	if err != nil && !errIsNotFound(err) {
		return nil, err
	}
	if err == nil && old.EnvClassId != req.EnvClassId {
		open, err := m.k.workerHasOpenTaskObligations(ctx, raw)
		if err != nil {
			return nil, err
		}
		if open {
			return nil, errorsmod.Wrap(types.ErrInvalidV1PanelRegistry, "an operator with open Worker obligations keeps its environment class")
		}
	}
	if err == nil && (old.EnvClassId != req.EnvClassId || bond.RoleLock != hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER) {
		if err := m.k.V1C3.EnvPool.Remove(ctx, collections.Join(types.Hash32Key(types.V1EnvClassHash(old.EnvClassId)), types.AddrKey(raw))); err != nil {
			return nil, err
		}
	}
	inPool := bond.RoleLock == hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER
	if inPool {
		key := collections.Join(types.Hash32Key(types.V1EnvClassHash(req.EnvClassId)), types.AddrKey(raw))
		has, err := m.k.V1C3.EnvPool.Has(ctx, key)
		if err != nil {
			return nil, err
		}
		if !has {
			count, err := m.k.v1EnvPoolCount(ctx, req.EnvClassId)
			if err != nil {
				return nil, err
			}
			if count >= types.V1MaxVerifiersPerEnvClass {
				return nil, errorsmod.Wrapf(types.ErrInvalidV1PanelRegistry, "the environment class pool holds at most %d Verifiers", types.V1MaxVerifiersPerEnvClass)
			}
			if err := m.k.V1C3.EnvPool.Set(ctx, key); err != nil {
				return nil, err
			}
		}
	}
	if err := m.k.V1C3.EnvClass.Set(ctx, raw, types.OperatorEnvClassState{OperatorAddress: operator, EnvClassId: req.EnvClassId, DeclaredHeight: height, InPool: inPool}); err != nil {
		return nil, err
	}
	return &types.MsgDeclareOperatorEnvClassResponse{}, nil
}

func (k Keeper) v1EnvPoolCount(ctx context.Context, env string) (int, error) {
	iter, err := k.V1C3.EnvPool.Iterate(ctx, collections.NewPrefixedPairRange[types.Hash32Key, types.AddrKey](types.V1EnvClassHash(env)))
	if err != nil {
		return 0, err
	}
	defer iter.Close()
	count := 0
	for ; iter.Valid() && count <= types.V1MaxVerifiersPerEnvClass; iter.Next() {
		count++
	}
	return count, nil
}

// v1RequireWorkerValidatorSeparation refuses a Worker whose address set
// (operator, service address, stake owner, revenue recipient, bond funders)
// or service key belongs to a bonded validator that the operator did not
// register as its own (§2, R3-03).
func (k Keeper) v1RequireWorkerValidatorSeparation(ctx context.Context, hub V1PanelHubKeeper, worker string) error {
	if k.stakingKeeper == nil {
		return fmt.Errorf("the consensus validator set is unavailable")
	}
	codec := k.stakingKeeper.ValidatorAddressCodec()
	check := func(validator string) error {
		exempt, err := k.V1C3.ExemptValidator.Has(ctx, validator)
		if err != nil {
			return err
		}
		if !exempt {
			return fmt.Errorf("the Worker is linked to the third-party validator %s", validator)
		}
		return nil
	}
	for _, address := range k.v1WorkerAddresses(ctx, hub, worker) {
		raw, err := k.addressCodec.StringToBytes(address)
		if err != nil {
			continue
		}
		validator, err := k.stakingKeeper.GetValidator(ctx, sdk.ValAddress(raw))
		if err != nil || !validator.IsBonded() {
			continue
		}
		name, err := codec.BytesToString(raw)
		if err != nil {
			return err
		}
		if err := check(name); err != nil {
			return err
		}
	}
	if key, err := k.hubKeeper.GetCurrentServiceKey(ctx, shared.ParticipantTypeCortexNode, worker); err == nil {
		if pubkey, err := hex.DecodeString(key.ServicePubkey); err == nil && len(pubkey) == secp256k1.PubKeySize {
			consAddr := sdk.ConsAddress((&secp256k1.PubKey{Key: pubkey}).Address())
			if validator, err := k.stakingKeeper.GetValidatorByConsAddr(ctx, consAddr); err == nil && validator.IsBonded() {
				if err := check(validator.OperatorAddress); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
