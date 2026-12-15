package types

import (
	"bytes"
	"fmt"
)

// ValidateV1C5Genesis checks the C5 rows of a genesis on their own.
func ValidateV1C5Genesis(gs V1ProbeGenesisState) error {
	seenWorker := map[string]bool{}
	for _, ledger := range gs.MinerProbeRefusals {
		if ledger.Worker == "" || seenWorker[ledger.Worker] {
			return fmt.Errorf("probe refusal ledger worker is empty or repeated")
		}
		seenWorker[ledger.Worker] = true
		if len(ledger.Entries) == 0 || len(ledger.Entries) > V1ProbeRefusalEntriesMax {
			return fmt.Errorf("probe refusal ledger of %s has %d entries", ledger.Worker, len(ledger.Entries))
		}
		for i, entry := range ledger.Entries {
			if len(entry.TaskId) != Hash32Len || entry.IssueHeight == 0 || entry.RecordedHeight < entry.IssueHeight {
				return fmt.Errorf("probe refusal entry of %s is invalid", ledger.Worker)
			}
			for _, other := range ledger.Entries[:i] {
				if bytes.Equal(other.TaskId, entry.TaskId) {
					return fmt.Errorf("probe refusal entry of %s repeats a task", ledger.Worker)
				}
			}
		}
	}
	seenBucket := map[uint64]bool{}
	for _, hold := range gs.ProbeRootHolds {
		if hold.BucketWidth != V1ProbeRootHoldBucketBlocks || hold.HoldUntilHeight == 0 || seenBucket[hold.Bucket] {
			return fmt.Errorf("probe root hold %d is invalid or repeated", hold.Bucket)
		}
		seenBucket[hold.Bucket] = true
	}
	return nil
}
