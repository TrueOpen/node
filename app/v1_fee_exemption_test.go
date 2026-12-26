package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"cosmossdk.io/log"
	sdkmath "cosmossdk.io/math"
	storetypes "cosmossdk.io/store/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"
	protov2 "google.golang.org/protobuf/proto"

	hubtypes "github.com/TrueOpen/node/x/hub/types"
	tasktypes "github.com/TrueOpen/node/x/task/types"
)

// ---- fakes ----

type feeExemptTestTx struct {
	msgs    []sdk.Msg
	gas     uint64
	fee     sdk.Coins
	signers [][]byte
	granter []byte
}

func (t feeExemptTestTx) GetMsgs() []sdk.Msg                              { return t.msgs }
func (t feeExemptTestTx) GetMsgsV2() ([]protov2.Message, error)           { return nil, nil }
func (t feeExemptTestTx) GetGas() uint64                                  { return t.gas }
func (t feeExemptTestTx) GetFee() sdk.Coins                               { return t.fee }
func (t feeExemptTestTx) FeeGranter() []byte                              { return t.granter }
func (t feeExemptTestTx) GetSigners() ([][]byte, error)                   { return t.signers, nil }
func (t feeExemptTestTx) GetPubKeys() ([]cryptotypes.PubKey, error)       { return nil, nil }
func (t feeExemptTestTx) GetSignaturesV2() ([]signing.SignatureV2, error) { return nil, nil }
func (t feeExemptTestTx) FeePayer() []byte {
	if len(t.signers) == 0 {
		return nil
	}
	return t.signers[0]
}

// readGas is what one fake store read costs, so the tests can see that the
// decorator's reads are metered identically in every mode.
const feeExemptTestReadGas = 1_000

type feeExemptTestHub struct {
	listed []string
	maxGas uint64
	roles  map[string]hubtypes.ServiceRoleLockV1
}

func (h *feeExemptTestHub) V1FeeBypassParams(ctx context.Context) ([]string, uint64, error) {
	sdk.UnwrapSDKContext(ctx).GasMeter().ConsumeGas(feeExemptTestReadGas, "params")
	return h.listed, h.maxGas, nil
}

func (h *feeExemptTestHub) V1FeeExemptCortexRole(ctx context.Context, serviceAddress string) (hubtypes.ServiceRoleLockV1, bool) {
	sdk.UnwrapSDKContext(ctx).GasMeter().ConsumeGas(feeExemptTestReadGas, "cortex role")
	role, ok := h.roles[serviceAddress]
	return role, ok
}

type feeExemptTestBuilders map[string]bool

func (b feeExemptTestBuilders) IsActiveTaskBuilderService(ctx context.Context, submitter string) bool {
	sdk.UnwrapSDKContext(ctx).GasMeter().ConsumeGas(feeExemptTestReadGas, "builder")
	return b[submitter]
}

const feeExemptTestDenom = "uusdc"

var feeExemptTestCodec = addresscodec.NewBech32Codec("trueopen")

func feeExemptTestAddr(t *testing.T, b byte) ([]byte, string) {
	t.Helper()
	raw := make([]byte, 20)
	for i := range raw {
		raw[i] = b
	}
	s, err := feeExemptTestCodec.BytesToString(raw)
	require.NoError(t, err)
	return raw, s
}

type feeExemptFixture struct {
	t        *testing.T
	hub      *feeExemptTestHub
	builders feeExemptTestBuilders
	dec      *v1FeeExemptionDecorator
	verifier []byte
	worker   []byte
	builder  []byte
	stranger []byte
}

func newFeeExemptFixture(t *testing.T) *feeExemptFixture {
	verifierRaw, verifier := feeExemptTestAddr(t, 0x11)
	workerRaw, worker := feeExemptTestAddr(t, 0x22)
	builderRaw, builder := feeExemptTestAddr(t, 0x33)
	strangerRaw, _ := feeExemptTestAddr(t, 0x44)
	hub := &feeExemptTestHub{
		listed: hubtypes.DefaultHubParams().WithV1FeeBypassRecommended().Phase0.FeeBypassTypeUrls,
		maxGas: hubtypes.RecommendedV1MaxBypassGasPerBlock,
		roles: map[string]hubtypes.ServiceRoleLockV1{
			verifier: hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER,
			worker:   hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_UNSPECIFIED,
		},
	}
	builders := feeExemptTestBuilders{builder: true}
	return &feeExemptFixture{
		t: t, hub: hub, builders: builders,
		dec:      newV1FeeExemptionDecorator(hub, builders, feeExemptTestCodec, recommendedV1FeeExemptionLimits()),
		verifier: verifierRaw, worker: workerRaw, builder: builderRaw, stranger: strangerRaw,
	}
}

// ctx is a CheckTx context at height with this node's minimum gas price.
func (f *feeExemptFixture) ctx(height int64, price string) sdk.Context {
	ctx := sdk.NewContext(nil, cmtproto.Header{Height: height}, true, log.NewNopLogger()).
		WithGasMeter(storetypes.NewGasMeter(100_000_000))
	if price != "" {
		ctx = ctx.WithMinGasPrices(sdk.NewDecCoins(sdk.NewDecCoinFromDec(feeExemptTestDenom, sdkmath.LegacyMustNewDecFromStr(price))))
	}
	return ctx
}

// sdkFeeCheck is the SDK's validator min-gas-price rule (checkTxFeeWithValidatorMinGasPrices).
func sdkFeeCheck(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
	feeTx := tx.(sdk.FeeTx)
	if !ctx.IsCheckTx() || simulate {
		return ctx, nil
	}
	min := ctx.MinGasPrices()
	if min.IsZero() {
		return ctx, nil
	}
	gas := sdkmath.LegacyNewDec(int64(feeTx.GetGas()))
	required := make(sdk.Coins, 0, len(min))
	for _, p := range min {
		required = append(required, sdk.NewCoin(p.Denom, p.Amount.Mul(gas).Ceil().RoundInt()))
	}
	if !feeTx.GetFee().IsAnyGTE(required) {
		return ctx, sdkerrors.ErrInsufficientFee.Wrapf("got: %s required: %s", feeTx.GetFee(), required)
	}
	return ctx, nil
}

func (f *feeExemptFixture) run(ctx sdk.Context, tx sdk.Tx, simulate bool) error {
	_, err := f.dec.AnteHandle(ctx, tx, simulate, sdkFeeCheck)
	return err
}

func commitMsg(t *testing.T, signer []byte) sdk.Msg {
	s, err := feeExemptTestCodec.BytesToString(signer)
	require.NoError(t, err)
	return &tasktypes.MsgSubmitVerifyCommit{SubmitterAddress: s}
}

func materialMsg(t *testing.T, signer []byte) sdk.Msg {
	s, err := feeExemptTestCodec.BytesToString(signer)
	require.NoError(t, err)
	return &tasktypes.MsgSubmitSignedMaterialReceipt{SubmitterAddress: s}
}

func recordMsg(t *testing.T, signer []byte) sdk.Msg {
	s, err := feeExemptTestCodec.BytesToString(signer)
	require.NoError(t, err)
	return &tasktypes.MsgRecordDispatch{SubmitterAddress: s}
}

func sendMsg(t *testing.T, signer []byte) sdk.Msg {
	s, err := feeExemptTestCodec.BytesToString(signer)
	require.NoError(t, err)
	return &banktypes.MsgSend{FromAddress: s, ToAddress: s, Amount: sdk.NewCoins(sdk.NewInt64Coin(feeExemptTestDenom, 1))}
}

func zeroFeeTx(signer []byte, gas uint64, msgs ...sdk.Msg) feeExemptTestTx {
	return feeExemptTestTx{msgs: msgs, gas: gas, signers: [][]byte{signer}}
}

func paidTx(signer []byte, gas uint64, price float64, msgs ...sdk.Msg) feeExemptTestTx {
	tx := zeroFeeTx(signer, gas, msgs...)
	tx.fee = sdk.NewCoins(sdk.NewInt64Coin(feeExemptTestDenom, int64(float64(gas)*price+0.999999)))
	return tx
}

// ---- tests ----

// The Recommended list is exactly the role table: every listed type has a role
// and every type with a role is listed, strictly sorted, and the defaults are
// untouched.
func TestV1FeeBypassRecommendedListMatchesRoleTable(t *testing.T) {
	require.Len(t, hubtypes.RecommendedV1FeeBypassTypeURLs, len(v1FeeExemptRoles))
	for i, url := range hubtypes.RecommendedV1FeeBypassTypeURLs {
		_, ok := v1FeeExemptRoles[url]
		require.Truef(t, ok, "%s has no role", url)
		if i > 0 {
			require.Less(t, hubtypes.RecommendedV1FeeBypassTypeURLs[i-1], url)
		}
	}
	def := hubtypes.DefaultHubParams()
	require.Empty(t, def.Phase0.FeeBypassTypeUrls, "Default fee_bypass_type_urls must stay empty")
	require.Equal(t, uint64(10_000_000), def.Phase0.MaxBypassGasPerBlock, "Default max_bypass_gas_per_block must not change")

	rec := def.WithV1FeeBypassRecommended()
	require.NoError(t, rec.Validate())
	require.Equal(t, hubtypes.RecommendedV1FeeBypassTypeURLs, rec.Phase0.FeeBypassTypeUrls)
	require.Equal(t, hubtypes.RecommendedV1MaxBypassGasPerBlock, rec.Phase0.MaxBypassGasPerBlock)

	// An existing entry (the bridge bootstrap message) is kept and the list stays sorted.
	def.Phase0.FeeBypassTypeUrls = []string{"/hyperlane.core.v1.MsgProcessMessage"}
	rec = def.WithV1FeeBypassRecommended()
	require.NoError(t, rec.Validate())
	require.Contains(t, rec.Phase0.FeeBypassTypeUrls, "/hyperlane.core.v1.MsgProcessMessage")
	require.Len(t, rec.Phase0.FeeBypassTypeUrls, len(hubtypes.RecommendedV1FeeBypassTypeURLs)+1)
}

func TestV1FeeExemptionProtocolTransactionsPayNothing(t *testing.T) {
	f := newFeeExemptFixture(t)
	ctx := f.ctx(10, "0.005")
	require.NoError(t, f.run(ctx, zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier)), false), "Verifier commit")
	require.NoError(t, f.run(ctx, zeroFeeTx(f.worker, 300_000, materialMsg(t, f.worker)), false), "Worker material receipt")
	require.NoError(t, f.run(ctx, zeroFeeTx(f.builder, 2_000_000, recordMsg(t, f.builder)), false), "Builder record")
	// The Worker/Builder message admits either role.
	infer := func(signer []byte) sdk.Msg {
		s, _ := feeExemptTestCodec.BytesToString(signer)
		return &tasktypes.MsgSubmitInferReceipt{SubmitterAddress: s}
	}
	require.NoError(t, f.run(ctx, zeroFeeTx(f.worker, 300_000, infer(f.worker)), false))
	require.NoError(t, f.run(ctx, zeroFeeTx(f.builder, 300_000, infer(f.builder)), false))
	require.ErrorIs(t, f.run(ctx, zeroFeeTx(f.verifier, 300_000, infer(f.verifier)), false), sdkerrors.ErrInsufficientFee)
}

func TestV1FeeExemptionRefusesWhatItDoesNotCover(t *testing.T) {
	f := newFeeExemptFixture(t)
	ctx := f.ctx(10, "0.005")
	cases := map[string]feeExemptTestTx{
		"unbonded signer":                  zeroFeeTx(f.stranger, 300_000, commitMsg(t, f.stranger)),
		"Worker sends a Verifier message":  zeroFeeTx(f.worker, 300_000, commitMsg(t, f.worker)),
		"Verifier sends a Worker message":  zeroFeeTx(f.verifier, 300_000, materialMsg(t, f.verifier)),
		"Verifier sends a Builder message": zeroFeeTx(f.verifier, 300_000, recordMsg(t, f.verifier)),
		"ordinary transfer":                zeroFeeTx(f.verifier, 100_000, sendMsg(t, f.verifier)),
		"mixed protocol + transfer":        zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier), sendMsg(t, f.verifier)),
		"Cortex gas over the cap":          zeroFeeTx(f.verifier, hubtypes.RecommendedV1FeeBypassMaxGasPerCortexTx+1, commitMsg(t, f.verifier)),
		"Builder gas over the cap":         zeroFeeTx(f.builder, hubtypes.RecommendedV1FeeBypassMaxGasPerBuilderTx+1, recordMsg(t, f.builder)),
		"zero gas":                         zeroFeeTx(f.verifier, 0, commitMsg(t, f.verifier)),
		"too many messages": zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier), commitMsg(t, f.verifier), commitMsg(t, f.verifier),
			commitMsg(t, f.verifier), commitMsg(t, f.verifier), commitMsg(t, f.verifier), commitMsg(t, f.verifier), commitMsg(t, f.verifier), commitMsg(t, f.verifier)),
	}
	granted := zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier))
	granted.granter = f.worker
	cases["fee granter"] = granted
	two := zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier), materialMsg(t, f.worker))
	two.signers = [][]byte{f.verifier, f.worker}
	cases["two signers"] = two
	for name, tx := range cases {
		require.ErrorIsf(t, f.run(ctx, tx, false), sdkerrors.ErrInsufficientFee, "%s", name)
	}
	// Paying, every one of them is accepted (the exemption never refuses).
	for name, tx := range cases {
		if name == "zero gas" {
			continue
		}
		paying := tx
		paying.fee = sdk.NewCoins(sdk.NewInt64Coin(feeExemptTestDenom, int64(tx.gas)))
		require.NoErrorf(t, f.run(ctx, paying, false), "%s paying", name)
	}

	// Not listed in the parameters: no exemption, whatever the role table says.
	f.hub.listed = nil
	require.ErrorIs(t, f.run(ctx, zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier)), false), sdkerrors.ErrInsufficientFee)
	f.hub.listed = []string{"/task.v1.MsgRecordDispatch"}
	require.ErrorIs(t, f.run(ctx, zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier)), false), sdkerrors.ErrInsufficientFee)
	require.NoError(t, f.run(ctx, zeroFeeTx(f.builder, 300_000, recordMsg(t, f.builder)), false))
	// A listed type the role table does not know (the bridge bootstrap) is never exempt here.
	f.hub.listed = []string{"/cosmos.bank.v1beta1.MsgSend"}
	require.ErrorIs(t, f.run(ctx, zeroFeeTx(f.verifier, 100_000, sendMsg(t, f.verifier)), false), sdkerrors.ErrInsufficientFee)
}

// A partial fee is not an exemption: an exempt transaction carries no fee.
func TestV1FeeExemptionNeedsZeroFee(t *testing.T) {
	f := newFeeExemptFixture(t)
	ctx := f.ctx(10, "0.005")
	tx := zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier))
	tx.fee = sdk.NewCoins(sdk.NewInt64Coin(feeExemptTestDenom, 1))
	require.ErrorIs(t, f.run(ctx, tx, false), sdkerrors.ErrInsufficientFee)
	require.NoError(t, f.run(ctx, paidTx(f.verifier, 300_000, 0.005, commitMsg(t, f.verifier)), false))
	require.Zero(t, f.dec.perSigner[feeExemptTestSigner(t, f.verifier)], "a paying transaction takes no exempt slot")
}

func feeExemptTestSigner(t *testing.T, raw []byte) string {
	s, err := feeExemptTestCodec.BytesToString(raw)
	require.NoError(t, err)
	return s
}

func TestV1FeeExemptionPerSignerCapPerBlock(t *testing.T) {
	f := newFeeExemptFixture(t)
	ctx := f.ctx(10, "0.005")
	limit := int(hubtypes.RecommendedV1FeeBypassMaxTxsPerCortexSignerPerBlock)
	for i := 0; i < limit; i++ {
		require.NoErrorf(t, f.run(ctx, zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier)), false), "exempt %d", i)
	}
	require.ErrorIs(t, f.run(ctx, zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier)), false), sdkerrors.ErrInsufficientFee, "over the per-signer cap")
	// The same signer can still pay; another signer is unaffected.
	require.NoError(t, f.run(ctx, paidTx(f.verifier, 300_000, 0.005, commitMsg(t, f.verifier)), false))
	require.NoError(t, f.run(ctx, zeroFeeTx(f.worker, 300_000, materialMsg(t, f.worker)), false))
	// ReCheckTx after the next commit counts afresh.
	recheck := f.ctx(11, "0.005").WithIsReCheckTx(true)
	require.NoError(t, f.run(recheck, zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier)), false))

	// A Builder has its own, larger cap.
	builderLimit := int(hubtypes.RecommendedV1FeeBypassMaxTxsPerBuilderSignerPerBlock)
	ctx = f.ctx(12, "0.005")
	for i := 0; i < builderLimit; i++ {
		require.NoErrorf(t, f.run(ctx, zeroFeeTx(f.builder, 1_000_000, recordMsg(t, f.builder)), false), "builder exempt %d", i)
	}
	require.ErrorIs(t, f.run(ctx, zeroFeeTx(f.builder, 1_000_000, recordMsg(t, f.builder)), false), sdkerrors.ErrInsufficientFee)
}

func TestV1FeeExemptionBlockGasBudget(t *testing.T) {
	f := newFeeExemptFixture(t)
	f.hub.maxGas = 1_000_000
	ctx := f.ctx(10, "0.005")
	require.NoError(t, f.run(ctx, zeroFeeTx(f.verifier, 600_000, commitMsg(t, f.verifier)), false))
	require.NoError(t, f.run(ctx, zeroFeeTx(f.worker, 400_000, materialMsg(t, f.worker)), false))
	require.ErrorIs(t, f.run(ctx, zeroFeeTx(f.worker, 1, materialMsg(t, f.worker)), false), sdkerrors.ErrInsufficientFee, "budget spent")
	require.NoError(t, f.run(f.ctx(11, "0.005"), zeroFeeTx(f.worker, 1_000_000, materialMsg(t, f.worker)), false), "next block")
	require.ErrorIs(t, f.run(f.ctx(12, "0.005"), zeroFeeTx(f.builder, 1_000_001, recordMsg(t, f.builder)), false), sdkerrors.ErrInsufficientFee)
}

// A transaction refused after the exemption decorator gives its slot back.
func TestV1FeeExemptionReleasesARefusedTransaction(t *testing.T) {
	f := newFeeExemptFixture(t)
	ctx := f.ctx(10, "0.005")
	fail := func(sdk.Context, sdk.Tx, bool) (sdk.Context, error) {
		return ctx, errors.New("signature verification failed")
	}
	signer := feeExemptTestSigner(t, f.verifier)
	for i := 0; i < 40; i++ {
		_, err := f.dec.AnteHandle(ctx, zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier)), false, fail)
		require.Error(t, err)
	}
	require.Zero(t, f.dec.perSigner[signer])
	require.Zero(t, f.dec.gas)
	require.NoError(t, f.run(ctx, zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier)), false))
}

// Simulate, FinalizeBlock and ProcessProposal never read a minimum gas price:
// a zero-fee transaction passes there whoever sends it, and with any local
// price, so a validator with another price accepts the same block. The
// exemption takes no slot outside CheckTx.
func TestV1FeeExemptionLeavesBlockExecutionAlone(t *testing.T) {
	f := newFeeExemptFixture(t)
	for _, price := range []string{"", "0.005", "1"} {
		deliver := f.ctx(10, price).WithIsCheckTx(false)
		for _, tx := range []feeExemptTestTx{
			zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier)),
			zeroFeeTx(f.stranger, 300_000, commitMsg(t, f.stranger)),
			zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier), sendMsg(t, f.verifier)),
		} {
			require.NoError(t, f.run(deliver, tx, false), "price %q", price)
			require.NoError(t, f.run(f.ctx(10, price), tx, true), "simulate, price %q", price)
		}
	}
	require.Empty(t, f.dec.perSigner)
	// At price 0 nothing is counted either and nothing changes.
	zero := f.ctx(10, "")
	for i := 0; i < 40; i++ {
		require.NoError(t, f.run(zero, zeroFeeTx(f.stranger, 300_000, commitMsg(t, f.stranger)), false))
		require.NoError(t, f.run(zero, zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier)), false))
	}
	require.Empty(t, f.dec.perSigner)
}

// The decorator consumes the same gas in every mode and whatever the fee, so a
// simulation sizes the transaction it signs; with the Default (empty) list, and
// for any transaction with an unlisted message, it consumes none.
func TestV1FeeExemptionGasIsModeIndependent(t *testing.T) {
	f := newFeeExemptFixture(t)
	gasOf := func(ctx sdk.Context, tx sdk.Tx, simulate bool) uint64 {
		before := ctx.GasMeter().GasConsumed()
		_, _ = f.dec.AnteHandle(ctx, tx, simulate, func(c sdk.Context, _ sdk.Tx, _ bool) (sdk.Context, error) { return c, nil })
		return ctx.GasMeter().GasConsumed() - before
	}
	for _, tc := range []struct {
		name string
		tx   func(fee bool) feeExemptTestTx
	}{
		{"verifier", func(fee bool) feeExemptTestTx {
			if fee {
				return paidTx(f.verifier, 300_000, 0.005, commitMsg(t, f.verifier))
			}
			return zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier))
		}},
		{"builder", func(fee bool) feeExemptTestTx {
			if fee {
				return paidTx(f.builder, 300_000, 0.005, recordMsg(t, f.builder))
			}
			return zeroFeeTx(f.builder, 300_000, recordMsg(t, f.builder))
		}},
		{"stranger", func(fee bool) feeExemptTestTx {
			if fee {
				return paidTx(f.stranger, 300_000, 0.005, recordMsg(t, f.stranger))
			}
			return zeroFeeTx(f.stranger, 300_000, recordMsg(t, f.stranger))
		}},
	} {
		want := gasOf(f.ctx(20, "0.005"), tc.tx(false), false)
		require.NotZero(t, want, tc.name)
		require.Equal(t, want, gasOf(f.ctx(21, "0.005"), tc.tx(true), false), "%s paying", tc.name)
		require.Equal(t, want, gasOf(f.ctx(22, "0.005"), tc.tx(false), true), "%s simulate", tc.name)
		require.Equal(t, want, gasOf(f.ctx(23, "0.005").WithIsCheckTx(false), tc.tx(false), false), "%s deliver", tc.name)
		require.Equal(t, want, gasOf(f.ctx(24, "").WithIsCheckTx(false), tc.tx(false), false), "%s deliver at price 0", tc.name)
	}
	require.Zero(t, gasOf(f.ctx(30, "0.005"), zeroFeeTx(f.verifier, 100_000, sendMsg(t, f.verifier)), false))
	require.Zero(t, gasOf(f.ctx(30, "0.005"), zeroFeeTx(f.verifier, 100_000, commitMsg(t, f.verifier), sendMsg(t, f.verifier)), false))
	f.hub.listed = nil
	require.Zero(t, gasOf(f.ctx(31, "0.005"), zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier)), false))
}

func TestV1FeeExemptionConcurrentCheckTx(t *testing.T) {
	f := newFeeExemptFixture(t)
	limit := int(hubtypes.RecommendedV1FeeBypassMaxTxsPerCortexSignerPerBlock)
	results := make(chan error, 4*limit)
	for i := 0; i < 4*limit; i++ {
		go func() {
			results <- f.run(f.ctx(10, "0.005"), zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier)), false)
		}()
	}
	accepted := 0
	for i := 0; i < 4*limit; i++ {
		if err := <-results; err == nil {
			accepted++
		} else {
			require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)
		}
	}
	require.Equal(t, limit, accepted, fmt.Sprintf("exactly the cap of %d is admitted", limit))
}

func TestV1FeeExemptionFailureCooldownThresholdRecoveryAndLRUCap(t *testing.T) {
	f := newFeeExemptFixture(t)
	verifierTx := zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier))

	// A single failure below threshold (2) does not activate cooldown; a subsequent success resets the counter.
	f.dec.observeFinalizedTx(f.ctx(10, ""), verifierTx, 1)
	require.NoError(t, f.run(f.ctx(11, "0.005"), verifierTx, false))
	f.dec.observeFinalizedTx(f.ctx(11, ""), verifierTx, 0)
	f.dec.observeFinalizedTx(f.ctx(12, ""), verifierTx, 1)
	require.NoError(t, f.run(f.ctx(13, "0.005"), verifierTx, false))

	// Reaching two consecutive failures activates the 20-block CheckTx cooldown (heights 14..33).
	f.dec.observeFinalizedTx(f.ctx(13, ""), verifierTx, 1)
	require.ErrorIs(t, f.run(f.ctx(14, "0.005"), verifierTx, false), sdkerrors.ErrInsufficientFee)
	require.ErrorIs(t, f.run(f.ctx(14, "0.005").WithIsReCheckTx(true), verifierTx, false), sdkerrors.ErrInsufficientFee)
	require.NoError(t, f.run(f.ctx(14, "0.005"), paidTx(f.verifier, 300_000, 0.005, commitMsg(t, f.verifier)), false))
	require.NoError(t, f.run(f.ctx(14, "0.005"), zeroFeeTx(f.worker, 300_000, materialMsg(t, f.worker)), false))

	// A finalized execution during active cooldown keeps the cooldown in force until height 33;
	// zero-fee admission recovers once the cooldown window expires at height 34.
	f.dec.observeFinalizedTx(f.ctx(15, ""), paidTx(f.verifier, 300_000, 0.005, commitMsg(t, f.verifier)), 0)
	require.ErrorIs(t, f.run(f.ctx(16, "0.005"), verifierTx, false), sdkerrors.ErrInsufficientFee)
	require.ErrorIs(t, f.run(f.ctx(33, "0.005"), verifierTx, false), sdkerrors.ErrInsufficientFee)
	require.NoError(t, f.run(f.ctx(34, "0.005"), verifierTx, false))

	// Hard LRU bound (4096 entries) evicts the oldest tracked exempt signer so memory never grows unbounded.
	for i := 0; i < defaultV1FeeBypassMaxTrackedFailures+64; i++ {
		raw := make([]byte, 20)
		raw[0] = byte(i >> 8)
		raw[1] = byte(i)
		raw[19] = 0x99
		addr, err := feeExemptTestCodec.BytesToString(raw)
		require.NoError(t, err)
		f.hub.roles[addr] = hubtypes.ServiceRoleLockV1_SERVICE_ROLE_LOCK_V1_VERIFIER
		tx := zeroFeeTx(raw, 300_000, &tasktypes.MsgSubmitVerifyCommit{SubmitterAddress: addr})
		f.dec.observeFinalizedTx(f.ctx(120, ""), tx, 1)
		f.dec.observeFinalizedTx(f.ctx(120, ""), tx, 1)
	}
	f.dec.mu.Lock()
	trackedLen := len(f.dec.failures.bySigner)
	orderLen := f.dec.failures.order.Len()
	oldestRaw := make([]byte, 20)
	oldestRaw[19] = 0x99
	oldestAddr, err := feeExemptTestCodec.BytesToString(oldestRaw)
	require.NoError(t, err)
	_, oldestStillPresent := f.dec.failures.bySigner[oldestAddr]
	f.dec.mu.Unlock()

	require.Equal(t, defaultV1FeeBypassMaxTrackedFailures, trackedLen)
	require.Equal(t, defaultV1FeeBypassMaxTrackedFailures, orderLen)
	require.False(t, oldestStillPresent, "oldest entry must be evicted once capacity cap is reached")
}

func TestV1FeeExemptionSameBlockTrailingZeroFeeSuccessPreservesCooldown(t *testing.T) {
	f := newFeeExemptFixture(t)
	const blockHeight = int64(50)
	verifierTx := zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier))
	obsCtx := f.ctx(blockHeight, "")

	// Fifteen failing zero-fee protocol transactions followed by a sixteenth
	// zero-fee Code == 0 transaction in the same block must leave cooldown active.
	for i := 0; i < 15; i++ {
		f.dec.observeFinalizedTx(obsCtx, verifierTx, 1)
	}
	f.dec.observeFinalizedTx(obsCtx, verifierTx, 0)

	for h := blockHeight + 1; h <= blockHeight+defaultV1FeeBypassFailureCooldownBlocks; h++ {
		require.ErrorIsf(t, f.run(f.ctx(h, "0.005"), verifierTx, false), sdkerrors.ErrInsufficientFee, "CheckTx height %d", h)
		require.ErrorIsf(t, f.run(f.ctx(h, "0.005").WithIsReCheckTx(true), verifierTx, false), sdkerrors.ErrInsufficientFee, "ReCheckTx height %d", h)
	}
	require.NoError(t, f.run(f.ctx(blockHeight+defaultV1FeeBypassFailureCooldownBlocks+1, "0.005"), verifierTx, false))
}

func TestV1FeeExemptionPaidSuccessDuringCooldownDoesNotClearCooldown(t *testing.T) {
	f := newFeeExemptFixture(t)
	const blockHeight = int64(50)
	verifierZeroTx := zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier))
	verifierPaidTx := paidTx(f.verifier, 200_000, 0.0025, commitMsg(t, f.verifier))

	f.dec.observeFinalizedTx(f.ctx(blockHeight, ""), verifierZeroTx, 1)
	f.dec.observeFinalizedTx(f.ctx(blockHeight, ""), verifierZeroTx, 1)

	// Paid Code == 0 protocol transactions finalized while cooldown is active
	// must not clear the remaining cooldown window.
	for _, h := range []int64{blockHeight + 1, blockHeight + 10, blockHeight + defaultV1FeeBypassFailureCooldownBlocks} {
		f.dec.observeFinalizedTx(f.ctx(h, ""), verifierPaidTx, 0)
		require.ErrorIsf(t, f.run(f.ctx(h, "0.005"), verifierZeroTx, false), sdkerrors.ErrInsufficientFee, "height %d", h)
		require.ErrorIsf(t, f.run(f.ctx(h, "0.005").WithIsReCheckTx(true), verifierZeroTx, false), sdkerrors.ErrInsufficientFee, "recheck height %d", h)
	}
	require.NoError(t, f.run(f.ctx(blockHeight+defaultV1FeeBypassFailureCooldownBlocks+1, "0.005"), verifierZeroTx, false))
}

func TestV1FeeExemptionNonExemptFailuresIgnoredByCooldownLRU(t *testing.T) {
	f := newFeeExemptFixture(t)
	const blockHeight = int64(50)
	verifierTx := zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier))
	builderTx := zeroFeeTx(f.builder, 300_000, recordMsg(t, f.builder))

	// Activate cooldown on both exempt signers at blockHeight.
	f.dec.observeFinalizedTx(f.ctx(blockHeight, ""), verifierTx, 1)
	f.dec.observeFinalizedTx(f.ctx(blockHeight, ""), verifierTx, 1)
	f.dec.observeFinalizedTx(f.ctx(blockHeight, ""), builderTx, 1)
	f.dec.observeFinalizedTx(f.ctx(blockHeight, ""), builderTx, 1)

	// A bonded Worker sending Verifier or Builder messages lacks exemption for
	// those messages and must not be recorded in the cooldown tracker.
	f.dec.observeFinalizedTx(f.ctx(blockHeight+1, ""), zeroFeeTx(f.worker, 300_000, commitMsg(t, f.worker)), 1)
	f.dec.observeFinalizedTx(f.ctx(blockHeight+1, ""), zeroFeeTx(f.worker, 300_000, recordMsg(t, f.worker)), 1)

	// Over 4,096 failing zero-fee transactions from non-exempt addresses must
	// neither enter the 4096-entry LRU table nor evict active cooldown entries.
	obsCtx := f.ctx(blockHeight+1, "")
	for i := 0; i < defaultV1FeeBypassMaxTrackedFailures+128; i++ {
		raw := make([]byte, 20)
		raw[0] = byte(i >> 8)
		raw[1] = byte(i)
		raw[19] = 0xab
		addr, err := feeExemptTestCodec.BytesToString(raw)
		require.NoError(t, err)
		heartbeatTx := zeroFeeTx(raw, 300_000, &tasktypes.MsgBuilderHeartbeat{BuilderAddress: addr, ClientHeight: uint64(blockHeight + 1)})
		commitFailTx := zeroFeeTx(raw, 300_000, &tasktypes.MsgSubmitVerifyCommit{SubmitterAddress: addr})
		f.dec.observeFinalizedTx(obsCtx, heartbeatTx, 1)
		f.dec.observeFinalizedTx(obsCtx, commitFailTx, 1)
	}

	f.dec.mu.Lock()
	trackedLen := len(f.dec.failures.bySigner)
	orderLen := f.dec.failures.order.Len()
	f.dec.mu.Unlock()
	require.Equal(t, 2, trackedLen, "only the two exempt signers must be tracked")
	require.Equal(t, 2, orderLen)

	require.ErrorIs(t, f.run(f.ctx(blockHeight+2, "0.005"), verifierTx, false), sdkerrors.ErrInsufficientFee)
	require.ErrorIs(t, f.run(f.ctx(blockHeight+2, "0.005"), builderTx, false), sdkerrors.ErrInsufficientFee)
	require.NoError(t, f.run(f.ctx(blockHeight+2, "0.005"), zeroFeeTx(f.worker, 300_000, materialMsg(t, f.worker)), false))
}

func TestV1FeeExemptionConcurrentCheckTxReCheckTxAndFinalizeObserve(t *testing.T) {
	f := newFeeExemptFixture(t)
	verifierZeroTx := zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier))
	verifierPaidTx := paidTx(f.verifier, 300_000, 0.005, commitMsg(t, f.verifier))
	workerZeroTx := zeroFeeTx(f.worker, 300_000, materialMsg(t, f.worker))
	strangerZeroTx := zeroFeeTx(f.stranger, 300_000, commitMsg(t, f.stranger))

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for step := 0; step < 64; step++ {
				h := int64(20 + step/4)
				switch (workerID + step) % 4 {
				case 0:
					_ = f.run(f.ctx(h, "0.005"), verifierZeroTx, false)
				case 1:
					_ = f.run(f.ctx(h, "0.005").WithIsReCheckTx(true), workerZeroTx, false)
				case 2:
					f.dec.observeFinalizedTx(f.ctx(h, ""), verifierZeroTx, uint32(step%2))
				default:
					f.dec.observeFinalizedTx(f.ctx(h, ""), strangerZeroTx, 1)
					f.dec.observeFinalizedTx(f.ctx(h, ""), verifierPaidTx, 0)
				}
			}
		}(g)
	}
	wg.Wait()
}

// Failures far apart are not a pattern: an honest signer refused once in a while
// is never cooled down.
func TestV1FeeExemptionFailureCountExpires(t *testing.T) {
	f := newFeeExemptFixture(t)
	verifierTx := zeroFeeTx(f.verifier, 300_000, commitMsg(t, f.verifier))
	const apart = defaultV1FeeBypassFailureWindowBlocks + 1

	height := int64(10)
	for i := 0; i < 5; i++ {
		f.dec.observeFinalizedTx(f.ctx(height, ""), verifierTx, 1)
		require.NoErrorf(t, f.run(f.ctx(height+1, "0.005"), verifierTx, false), "after failure %d", i+1)
		height += apart
	}
	// The last failure was at height-apart; one within the window completes the pair.
	last := height - apart + defaultV1FeeBypassFailureWindowBlocks
	f.dec.observeFinalizedTx(f.ctx(last, ""), verifierTx, 1)
	require.ErrorIs(t, f.run(f.ctx(last+1, "0.005"), verifierTx, false), sdkerrors.ErrInsufficientFee)
}

// Even a signer that was cooled down for a persistent refusal can still meet the
// shortest deadline of its other tasks.
func TestV1FeeExemptionCooldownIsShorterThanProtocolWindows(t *testing.T) {
	require.Less(t, 2*uint64(defaultV1FeeBypassFailureCooldownBlocks), tasktypes.RecommendedReuploadWindowBlocks)
	require.Less(t, 2*uint64(defaultV1FeeBypassFailureCooldownBlocks), tasktypes.RecommendedUploadWindowBlocks)
}
