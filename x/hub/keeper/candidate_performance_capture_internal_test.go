package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TrueOpen/node/x/hub/types"
)

func TestServesVerifierDutyFollowsBucketMode(t *testing.T) {
	cases := []struct {
		name         string
		verification bool
		audit        bool
		anchor       bool
		want         bool
	}{
		{"logprob bucket with verification capability", true, false, false, true},
		{"logprob bucket with audit capability only", false, true, false, false},
		{"anchor bucket with audit capability only", false, true, true, true},
		{"anchor bucket with verification capability only", true, false, true, false},
		{"anchor bucket with both", true, true, true, true},
		{"no capability", false, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capability := types.ModelCapabilityState{VerificationCapability: tc.verification, AuditCapability: tc.audit}
			require.Equal(t, tc.want, servesVerifierDuty(capability, tc.anchor))
		})
	}
}
