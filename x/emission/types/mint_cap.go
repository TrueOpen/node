package types

import (
	"fmt"

	shared "github.com/TrueOpen/node/x/shared/types"
)

// Hard limits in uto1 (1 TO1 = 10^6 uto1). They are constants on purpose: no
// parameter and no governance proposal may move them.
const (
	UTO1PerTO1 = uint64(1_000_000)

	// MaxSupply is the hard cap of 21 billion TO1.
	MaxSupply = 21_000_000_000 * UTO1PerTO1
	// MaxSupplySideMint is what the GPU nodes, gateways and validators (and the
	// supply-side part of the bucket overflow) may ever be minted.
	MaxSupplySideMint = 13_440_000_000 * UTO1PerTO1
	// MaxBuilderSideMint is the same limit for the team, the investors and the
	// foundation, on top of what they receive at genesis.
	MaxBuilderSideMint = 3_780_000_000 * UTO1PerTO1
)

// MintTotals are the cumulative minted amounts. They never go down: burning
// coins does not make room for new ones.
type MintTotals struct {
	Genesis     uint64
	SupplySide  uint64
	BuilderSide uint64
}

// Validate checks the three limits.
func (t MintTotals) Validate() error {
	if t.SupplySide > MaxSupplySideMint {
		return fmt.Errorf("supply-side mint %d exceeds its limit %d", t.SupplySide, MaxSupplySideMint)
	}
	if t.BuilderSide > MaxBuilderSideMint {
		return fmt.Errorf("builder-side mint %d exceeds its limit %d", t.BuilderSide, MaxBuilderSideMint)
	}
	total, overflow := shared.CheckedSumUint64(t.Genesis, t.SupplySide, t.BuilderSide)
	if overflow || total > MaxSupply {
		return fmt.Errorf("total mint exceeds the hard cap %d", MaxSupply)
	}
	return nil
}

// Add returns the totals after minting supplySide and builderSide more, or an
// error when that would break a limit. The receiver is not changed.
func (t MintTotals) Add(supplySide, builderSide uint64) (MintTotals, error) {
	next := t
	var overflow bool
	if next.SupplySide, overflow = shared.CheckedAddUint64(t.SupplySide, supplySide); overflow {
		return MintTotals{}, fmt.Errorf("supply-side mint overflows")
	}
	if next.BuilderSide, overflow = shared.CheckedAddUint64(t.BuilderSide, builderSide); overflow {
		return MintTotals{}, fmt.Errorf("builder-side mint overflows")
	}
	if err := next.Validate(); err != nil {
		return MintTotals{}, err
	}
	return next, nil
}
