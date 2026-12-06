package types

import (
	"encoding/hex"
	"encoding/json"
	"fmt"

	"cosmossdk.io/collections"
	collcodec "cosmossdk.io/collections/codec"

	shared "github.com/TrueOpen/node/x/shared/types"
)

const (
	// ModuleName defines the shield module name.
	ModuleName = "shield"

	// StoreKey defines the primary module store key.
	StoreKey = ModuleName

	// PoolModuleName is the custodial module account holding all active shielded
	// notes and queued session close/withdrawal refunds.
	PoolModuleName = shared.ShieldPoolModuleName

	// GovModuleName duplicates the gov module name to avoid an import cycle.
	GovModuleName = "gov"

	// MerkleTreeDepth is the fixed depth of the Poseidon incremental Merkle tree.
	MerkleTreeDepth = uint32(32)

	// MaxTreeLeaves is 2^32, the maximum leaf capacity of the depth-32 tree.
	MaxTreeLeaves = uint64(1) << MerkleTreeDepth

	// Hash32Len is the fixed byte width of BN254 Fr encodings and session IDs.
	Hash32Len = 32

	// MaxQueryPageLimit bounds paginated shield queries.
	MaxQueryPageLimit = uint32(256)

	// DefaultQueryPageLimit is used when a paginated shield query omits limit.
	DefaultQueryPageLimit = uint32(100)

	// MaxQueryPageTokenBytes bounds opaque query pagination cursors.
	MaxQueryPageTokenBytes = uint32(512)
)

// Collection store prefixes for x/shield.
var (
	ParamsKey                       = collections.NewPrefix(0)
	ParamsMetaKey                   = collections.NewPrefix(1)
	ParamsHistoryPrefix             = collections.NewPrefix(2)
	TreeStateKey                    = collections.NewPrefix(3)
	NotesPrefix                     = collections.NewPrefix(4)
	RootHistoryPrefix               = collections.NewPrefix(5)
	NullifiersPrefix                = collections.NewPrefix(6)
	CircuitsPrefix                  = collections.NewPrefix(7)
	DepositorTotalsPrefix           = collections.NewPrefix(8)
	PendingRefundsPrefix            = collections.NewPrefix(9)
	NextPendingRefundIDKey          = collections.NewPrefix(10)
	PoolBalanceTotalKey             = collections.NewPrefix(11)
	SessionRefundStatesPrefix       = collections.NewPrefix(12)
	PendingRefundCountKey           = collections.NewPrefix(13)
	MerkleNodesPrefix               = collections.NewPrefix(14)
	ReservedPartialWithdrawSlotsKey = collections.NewPrefix(15)
)

// Hash32Key and Hash32KeyCodec reuse the shared fixed-width 32-byte key codec.
type Hash32Key = shared.Hash32Key

var Hash32KeyCodec = shared.Hash32KeyCodec

// AddrKey stores raw canonical account address bytes.
type AddrKey = []byte

// AddrKeyMaxLen bounds an address store key.
const AddrKeyMaxLen = 255

// AddrKeyCodec encodes canonical address bytes fail-closed with defensive copies.
var AddrKeyCodec collcodec.KeyCodec[AddrKey] = addrKeyCodec{}

type addrKeyCodec struct{}

func (addrKeyCodec) Encode(buffer []byte, key AddrKey) (int, error) {
	if len(key) == 0 || len(key) > AddrKeyMaxLen {
		return 0, fmt.Errorf("address key length %d out of range [1,%d]", len(key), AddrKeyMaxLen)
	}
	return copy(buffer, key), nil
}

func (addrKeyCodec) Decode(buffer []byte) (int, AddrKey, error) {
	if len(buffer) == 0 || len(buffer) > AddrKeyMaxLen {
		return 0, nil, fmt.Errorf("address key length %d out of range [1,%d]", len(buffer), AddrKeyMaxLen)
	}
	out := make([]byte, len(buffer))
	copy(out, buffer)
	return len(buffer), out, nil
}

func (addrKeyCodec) Size(key AddrKey) int { return len(key) }

func (addrKeyCodec) EncodeNonTerminal(buffer []byte, key AddrKey) (int, error) {
	if len(key) == 0 || len(key) > AddrKeyMaxLen {
		return 0, fmt.Errorf("address key length %d out of range [1,%d]", len(key), AddrKeyMaxLen)
	}
	buffer[0] = byte(len(key))
	copy(buffer[1:], key)
	return 1 + len(key), nil
}

func (addrKeyCodec) DecodeNonTerminal(buffer []byte) (int, AddrKey, error) {
	if len(buffer) < 2 {
		return 0, nil, fmt.Errorf("non-terminal address key truncated")
	}
	n := int(buffer[0])
	if n == 0 || len(buffer) < 1+n {
		return 0, nil, fmt.Errorf("non-terminal address key length %d invalid for %d bytes", n, len(buffer))
	}
	out := make([]byte, n)
	copy(out, buffer[1:1+n])
	return 1 + n, out, nil
}

func (addrKeyCodec) SizeNonTerminal(key AddrKey) int { return 1 + len(key) }

func (addrKeyCodec) Stringify(key AddrKey) string { return hex.EncodeToString(key) }

func (addrKeyCodec) KeyType() string { return "addr_key" }

func (addrKeyCodec) EncodeJSON(value AddrKey) ([]byte, error) {
	return json.Marshal(hex.EncodeToString(value))
}

func (addrKeyCodec) DecodeJSON(b []byte) (AddrKey, error) {
	var encoded string
	if err := json.Unmarshal(b, &encoded); err != nil {
		return nil, err
	}
	raw, err := hex.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw) > AddrKeyMaxLen {
		return nil, fmt.Errorf("address key length %d out of range [1,%d]", len(raw), AddrKeyMaxLen)
	}
	return raw, nil
}
