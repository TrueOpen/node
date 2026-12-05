package types_test

import (
	"bytes"
	"encoding/hex"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/task/types"
)

func proofVerdictVector() (string, []byte, uint32, string, types.ProofVerdictResultV1) {
	return "trueopen-test-1", bytes.Repeat([]byte{0x11}, 32), 2, sdk.AccAddress(bytes.Repeat([]byte{0x22}, 20)).String(),
		types.ProofVerdictResultV1{
			OpeningHash: bytes.Repeat([]byte{0x33}, 32), ProofHash: bytes.Repeat([]byte{0x44}, 32),
			Verdict: types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT,
			Verdicts: []types.AnchorPositionVerdictV1{
				{Position: 5, Verdict: types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS, Reason: "ok"},
				{Position: 9, Verdict: types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT, Reason: "band"},
			},
		}
}

// The digest a panel member commits to: a fixed vector, and every bound field
// changes it while the informational reason strings do not.
func TestProofVerdictResultDigest(t *testing.T) {
	chain, task, round, verifier, result := proofVerdictVector()
	digest, err := types.ProofVerdictResultDigest(chain, task, round, verifier, result)
	require.NoError(t, err)
	require.Equal(t, "0a3d9ef67e6be4b621cc3d40980f0e4d4b3ad44e91a4c1243f5d5771d4db2817", hex.EncodeToString(digest[:]))

	same := result
	same.Verdicts = []types.AnchorPositionVerdictV1{{Position: 5, Verdict: result.Verdicts[0].Verdict}, {Position: 9, Verdict: result.Verdicts[1].Verdict}}
	again, err := types.ProofVerdictResultDigest(chain, task, round, verifier, same)
	require.NoError(t, err)
	require.Equal(t, digest, again, "reason strings are not part of the preimage")

	other := sdk.AccAddress(bytes.Repeat([]byte{0x23}, 20)).String()
	for name, compute := range map[string]func() ([32]byte, error){
		"chain": func() ([32]byte, error) { return types.ProofVerdictResultDigest("x", task, round, verifier, result) },
		"task": func() ([32]byte, error) {
			return types.ProofVerdictResultDigest(chain, bytes.Repeat([]byte{0x12}, 32), round, verifier, result)
		},
		"round":    func() ([32]byte, error) { return types.ProofVerdictResultDigest(chain, task, 3, verifier, result) },
		"verifier": func() ([32]byte, error) { return types.ProofVerdictResultDigest(chain, task, round, other, result) },
		"opening": func() ([32]byte, error) {
			r := result
			r.OpeningHash = bytes.Repeat([]byte{0x34}, 32)
			return types.ProofVerdictResultDigest(chain, task, round, verifier, r)
		},
		"proof": func() ([32]byte, error) {
			r := result
			r.ProofHash = bytes.Repeat([]byte{0x45}, 32)
			return types.ProofVerdictResultDigest(chain, task, round, verifier, r)
		},
		"verdict": func() ([32]byte, error) {
			r := result
			r.Verdict = types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS
			return types.ProofVerdictResultDigest(chain, task, round, verifier, r)
		},
		"position": func() ([32]byte, error) {
			r := result
			r.Verdicts = []types.AnchorPositionVerdictV1{{Position: 6, Verdict: result.Verdicts[0].Verdict}, result.Verdicts[1]}
			return types.ProofVerdictResultDigest(chain, task, round, verifier, r)
		},
		"position verdict": func() ([32]byte, error) {
			r := result
			r.Verdicts = []types.AnchorPositionVerdictV1{result.Verdicts[0], {Position: 9, Verdict: types.AnchorVerdictV1_ANCHOR_VERDICT_V1_PASS}}
			return types.ProofVerdictResultDigest(chain, task, round, verifier, r)
		},
		"position count": func() ([32]byte, error) {
			r := result
			r.Verdicts = result.Verdicts[:1]
			return types.ProofVerdictResultDigest(chain, task, round, verifier, r)
		},
	} {
		changed, err := compute()
		require.NoError(t, err, name)
		require.NotEqual(t, digest, changed, name)
	}
	_, err = types.ProofVerdictResultDigest(chain, task[:31], round, verifier, result)
	require.Error(t, err)
	short := result
	short.ProofHash = []byte{1}
	_, err = types.ProofVerdictResultDigest(chain, task, round, verifier, short)
	require.Error(t, err)
}

// Wire's version-3 vectors (testdata/v1/task/anchor_panel_round_v1.json): a
// REJECT with an unjudged position frames the eight fields as before, an
// abstention appends its reason, and only an abstention's reason is bound.
func TestProofVerdictResultDigestVersion3(t *testing.T) {
	chain, task, round, verifier, base := proofVerdictVector()
	opening := bytes.Repeat([]byte{0x33}, 32)

	reject := types.ProofVerdictResultV1{
		OpeningHash: opening, ProofHash: opening, Verdict: types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT,
		Verdicts: []types.AnchorPositionVerdictV1{
			{Position: 0x174577600d9bf64d, Verdict: types.AnchorVerdictV1_ANCHOR_VERDICT_V1_REJECT},
			{Position: 0xfa0920fc525f5502, Verdict: types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT},
		},
	}
	digest, err := types.ProofVerdictResultDigest(chain, task, round, verifier, reject)
	require.NoError(t, err)
	require.Equal(t, "ea67b82ae83e416692c10f399f916c7c659e9f355d8cf67944bc83bd83d3d7d2", hex.EncodeToString(digest[:]))

	abstain := types.ProofVerdictResultV1{
		OpeningHash: opening, ProofHash: opening, Verdict: types.AnchorVerdictV1_ANCHOR_VERDICT_V1_NO_VERDICT,
		AbstainReason: types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_GATEWAY_FILE,
	}
	digest, err = types.ProofVerdictResultDigest(chain, task, round, verifier, abstain)
	require.NoError(t, err)
	require.Equal(t, "95ffddc52493ad672c2d49f1e11090a9fd0a03133869a0c6524e5a7ac50bdf38", hex.EncodeToString(digest[:]))
	other := abstain
	other.AbstainReason = types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_ENCODING_ENV
	otherDigest, err := types.ProofVerdictResultDigest(chain, task, round, verifier, other)
	require.NoError(t, err)
	require.NotEqual(t, digest, otherDigest, "an abstention commits to its reason")

	// A reason on another verdict is outside the preimage (the vote rules
	// refuse such a vote before it is hashed): the published text digest holds.
	withReason := base
	withReason.AbstainReason = types.AnchorAbstainReasonV1_ANCHOR_ABSTAIN_REASON_V1_GATEWAY_FILE
	unchanged, err := types.ProofVerdictResultDigest(chain, task, round, verifier, withReason)
	require.NoError(t, err)
	require.Equal(t, "0a3d9ef67e6be4b621cc3d40980f0e4d4b3ad44e91a4c1243f5d5771d4db2817", hex.EncodeToString(unchanged[:]))
}
