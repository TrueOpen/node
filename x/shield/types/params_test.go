package types

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	shared "github.com/TrueOpen/node/x/shared/types"
)

func TestShieldParamsValidationAndHash(t *testing.T) {
	p := DefaultParams()
	require.Equal(t, p, DefaultShieldParams())
	require.NoError(t, ValidateShieldParams(p))
	for _, denom := range []uint64{100_000, 500_000, 1_000_000, 5_000_000, 10_000_000, 50_000_000, 100_000_000} {
		require.True(t, p.HasDenomination(denom), "expected default denomination %d", denom)
	}
	require.False(t, p.HasDenomination(250_000))
	require.False(t, p.HasDenomination(3_000_000))

	minDenom, err := p.MinDenomination()
	require.NoError(t, err)
	require.Equal(t, uint64(100_000), minDenom)

	// Custom denomination set preserves MinDenomination and validation.
	custom := p
	custom.ShieldDenominations = []shared.Amount{shared.NewAmount(250_000), shared.NewAmount(2_500_000)}
	require.NoError(t, ValidateShieldParams(custom))
	customMin, err := custom.MinDenomination()
	require.NoError(t, err)
	require.Equal(t, uint64(250_000), customMin)

	// Must match testdata/params_v1.json shield_params_v1 vector verbatim.
	vectorParams := p
	vectorParams.ShieldDenominations = []shared.Amount{
		shared.NewAmount(1_000_000),
		shared.NewAmount(10_000_000),
		shared.NewAmount(100_000_000),
	}
	digest, err := ShieldParamsHashV1("trueopen-shield-params-v1-vector-1", 1, vectorParams)
	require.NoError(t, err)
	require.Equal(t, "83e827433e3c088a3a9830e0c8fab62af45fc8a7942af8322cb8c89503bfbf39", hex.EncodeToString(digest))

	// Replay domain separation checks from testdata/params_v1.json.
	d2, err := ShieldParamsHashV1("trueopen-shield-params-v1-vector-2", 1, vectorParams)
	require.NoError(t, err)
	require.Equal(t, "8e14d96b3814713d2ed43dd6997019a7269b44c4ca26cebbfcddf815703d9a40", hex.EncodeToString(d2))

	d3, err := ShieldParamsHashV1("trueopen-shield-params-v1-vector-1", 2, vectorParams)
	require.NoError(t, err)
	require.Equal(t, "ff7b430dc26f937c279896d98917b74fc72df6dafc161c097d75c45799ee91ff", hex.EncodeToString(d3))

	// Invalid cases.
	bad := p
	bad.SchemaVersion = 2
	require.ErrorIs(t, ValidateShieldParams(bad), ErrInvalidParams)

	bad = p
	bad.ShieldDenominations = nil
	require.ErrorIs(t, ValidateShieldParams(bad), ErrInvalidParams)
	_, err = bad.MinDenomination()
	require.ErrorIs(t, err, ErrInvalidParams)

	bad = p
	bad.ShieldDenominations = []shared.Amount{shared.NewAmount(0)}
	_, err = bad.MinDenomination()
	require.ErrorIs(t, err, ErrInvalidParams)

	bad = p
	bad.ShieldDenominations = []shared.Amount{shared.NewAmount(10), shared.NewAmount(10)}
	require.ErrorIs(t, ValidateShieldParams(bad), ErrInvalidParams)

	bad = p
	bad.ShieldRootHistoryBlocks = 10
	bad.ShieldMinNoteAgeBlocks = 10
	require.ErrorIs(t, ValidateShieldParams(bad), ErrInvalidParams)

	bad = p
	bad.MaxShieldRefundInsertsPerBlock = 0
	require.ErrorIs(t, ValidateShieldParams(bad), ErrInvalidParams)
}
