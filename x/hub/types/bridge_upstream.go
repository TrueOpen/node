package types

import (
	"bytes"
	"context"
	"fmt"
)

// BridgeUpstream is the whole of what TrueOpen reads from the Hyperlane modules.
//
// Upstream proto, state and handlers must not be mirrored here, so this
// interface deliberately exposes only the few frozen facts the guard must
// compare against — never the objects
// themselves. The app supplies the adapter; x/hub never imports Hyperlane.
type BridgeUpstream interface {
	// MailboxFacts returns the local domain, the configured default ISM and the
	// owner of the Mailbox the route names.
	MailboxFacts(ctx context.Context, mailboxID []byte) (BridgeUpstreamMailbox, error)
	// TokenFacts returns the Synthetic token's shape. ism_id is returned as
	// present/absent because the ISM rule turns on exactly that distinction.
	TokenFacts(ctx context.Context, tokenID []byte) (BridgeUpstreamToken, error)
	// RemoteRouters returns every enrolled router of the token, so the guard can
	// require exactly one and reject a token that also speaks to another domain.
	RemoteRouters(ctx context.Context, tokenID []byte) ([]BridgeUpstreamRemoteRouter, error)
	// IsmFacts returns the ISM stored under ismID. The ID alone proves nothing
	// about who verifies messages, so the guard needs the actual members and
	// threshold to recompute the signer-set hash.
	IsmFacts(ctx context.Context, ismID []byte) (BridgeUpstreamIsm, error)
}

type BridgeUpstreamMailbox struct {
	LocalDomain uint32
	DefaultIsm  []byte
	Owner       string
}

type BridgeUpstreamToken struct {
	// SyntheticTokenType reports whether the token is HYP_TOKEN_TYPE_SYNTHETIC.
	// The raw upstream enum is not surfaced: only one value is admitted and
	// re-exporting the rest would invite a second interpretation of it.
	Synthetic     bool
	OriginMailbox []byte
	OriginDenom   string
	Owner         string
	HasIsmID      bool
}

// BridgeUpstreamIsm is the projection of one upstream ISM. As with the token,
// the upstream type enum is not surfaced: only MessageIdMultisigISM is admitted.
type BridgeUpstreamIsm struct {
	MessageIDMultisig bool
	Owner             string
	// Validators are the raw20 signer addresses in the order the ISM stores
	// them. Upstream verification walks that order, so it is kept as-is and the
	// guard rejects anything that is not strictly ascending by raw bytes.
	Validators [][]byte
	Threshold  uint32
}

// BridgeUpstreamSignerSet is what the live local ISM must hash to. Outside a
// cutover it is the committed BridgeSignerSet; during PENDING_EVM_CONFIRMATION
// the Mailbox already points at the next ISM, so it is the cutover's next set.
type BridgeUpstreamSignerSet struct {
	LocalIsmID    []byte
	SignerSetHash []byte
	Threshold     uint32
	SignerCount   uint32
}

type BridgeUpstreamRemoteRouter struct {
	DestinationDomain uint32
	ReceiverContract  []byte
}

// ValidateBridgeUpstream is the cross-check that the
// route actually describes the live upstream objects. Genesis runs it once both
// modules have imported, and the operator-facing query reports it.
//
// Every one of these conditions is a silent-failure mode if left unchecked: a
// token carrying its own ism_id would make an ISM cutover a no-op; a second
// enrolled router would give the same voucher a second origin; an owner that is
// not x/gov would put the route outside governance entirely; and a default ISM
// whose members differ from the committed set would let the cached hashes agree
// while someone else verifies the messages.
func ValidateBridgeUpstream(ctx context.Context, upstream BridgeUpstream, chainID string, route BridgeRouteState, signers BridgeUpstreamSignerSet, govAuthority string) error {
	if upstream == nil {
		return fmt.Errorf("bridge upstream adapter is not installed")
	}
	mailbox, err := upstream.MailboxFacts(ctx, route.LocalMailboxId)
	if err != nil {
		return fmt.Errorf("local mailbox: %w", err)
	}
	if mailbox.LocalDomain != route.HyperlaneLocalDomain {
		return fmt.Errorf("mailbox local domain %d does not match the frozen route domain %d",
			mailbox.LocalDomain, route.HyperlaneLocalDomain)
	}
	if !bytes.Equal(mailbox.DefaultIsm, signers.LocalIsmID) {
		return fmt.Errorf("mailbox default ISM does not match the committed local ISM")
	}
	if mailbox.Owner != govAuthority {
		return fmt.Errorf("mailbox owner %s is not the x/gov module account", mailbox.Owner)
	}
	if err := validateBridgeUpstreamIsm(ctx, upstream, chainID, signers, govAuthority); err != nil {
		return err
	}

	token, err := upstream.TokenFacts(ctx, route.LocalWarpTokenId)
	if err != nil {
		return fmt.Errorf("local warp token: %w", err)
	}
	if !token.Synthetic {
		return fmt.Errorf("the USDC warp token must be SYNTHETIC: a Collateral token here would collateralise the same asset on both sides")
	}
	if token.OriginDenom != route.LocalOriginDenom || token.OriginDenom != route.BusinessDenom {
		return fmt.Errorf("warp token origin_denom %q is not the frozen business_denom", token.OriginDenom)
	}
	if !bytes.Equal(token.OriginMailbox, route.LocalMailboxId) {
		return fmt.Errorf("warp token points at a different mailbox than the frozen route")
	}
	if token.Owner != govAuthority {
		return fmt.Errorf("warp token owner %s is not the x/gov module account", token.Owner)
	}
	// A per-token ISM would shadow the Mailbox default, so a cutover that
	// repoints the default would look applied while the old signers still verify.
	if token.HasIsmID {
		return fmt.Errorf("the USDC warp token must have no ism_id; it must use the mailbox default ISM")
	}

	routers, err := upstream.RemoteRouters(ctx, route.LocalWarpTokenId)
	if err != nil {
		return fmt.Errorf("remote routers: %w", err)
	}
	if len(routers) != 1 {
		return fmt.Errorf("the USDC warp token must have exactly one enrolled remote router, found %d", len(routers))
	}
	if routers[0].DestinationDomain != route.OriginDomain {
		return fmt.Errorf("the enrolled remote router points at domain %d, not the frozen origin domain %d",
			routers[0].DestinationDomain, route.OriginDomain)
	}
	if !bytes.Equal(routers[0].ReceiverContract, route.OriginWarpRouterAddress) {
		return fmt.Errorf("the enrolled remote router contract is not the frozen origin warp router")
	}
	return nil
}

// validateBridgeUpstreamIsm recomputes local_ism_signer_set_hash from the ISM
// the Mailbox actually verifies with, instead of trusting the cached hash. The
// members go through the same BridgeSignerSetHash as the Validator projection,
// so "same set" means the same strictly ascending raw20 addresses, the same
// count and the same derived threshold: a missing, extra or substituted member,
// or a different threshold, all change the hash.
func validateBridgeUpstreamIsm(ctx context.Context, upstream BridgeUpstream, chainID string, signers BridgeUpstreamSignerSet, govAuthority string) error {
	ism, err := upstream.IsmFacts(ctx, signers.LocalIsmID)
	if err != nil {
		return fmt.Errorf("local default ISM: %w", err)
	}
	// Only a MessageIdMultisig ISM has a fixed member list the signer set can be
	// compared against; a routing or noop ISM would delegate or skip verification.
	if !ism.MessageIDMultisig {
		return fmt.Errorf("the local default ISM must be a MessageIdMultisigISM")
	}
	if ism.Owner != govAuthority {
		return fmt.Errorf("local ISM owner %s is not the x/gov module account", ism.Owner)
	}
	if ism.Threshold != signers.Threshold {
		return fmt.Errorf("local ISM threshold %d is not the committed threshold %d", ism.Threshold, signers.Threshold)
	}
	if uint32(len(ism.Validators)) != signers.SignerCount {
		return fmt.Errorf("local ISM has %d validators, not the committed %d signers", len(ism.Validators), signers.SignerCount)
	}
	actual, err := BridgeSignerSetHash(chainID, ism.Threshold, uint32(len(ism.Validators)), ism.Validators)
	if err != nil {
		return fmt.Errorf("local ISM validator set: %w", err)
	}
	if !bytes.Equal(actual[:], signers.SignerSetHash) {
		return fmt.Errorf("local ISM validators do not hash to the committed signer set")
	}
	return nil
}
