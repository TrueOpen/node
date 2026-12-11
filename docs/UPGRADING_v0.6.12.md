# Upgrading `node` to `v0.6.12-multimodal-asr`

## Mandatory Coordinated Height Cutover (Never Rolling Restart)

`v0.6.12-multimodal-asr` introduces consensus-visible state-machine updates that are **not** height-gated outside the upgrade boundary and therefore **MUST** be deployed via a coordinated validator binary switch at the scheduled `v0.6.12-multimodal-asr` upgrade height:

1. **`P-01` / `R2-node-06` (`O(1)` Tracked Custody Totals)**:
   - Writes incremental running custody totals (`EscrowBalanceTotal`, `RewardsEarningsBalance`, `ServiceBondCustodyBalance`) on every `Stream`, `Earnings`, `ServiceBond`, and `Unbonding` state mutation and rebuilds all three totals deterministically inside `runMultimodalASRV0612Upgrade`.
2. **`F-12` (Unbacked Re-Audit `REJECT` Settlement View Parity)**:
   - `anchorSettlementView` now applies `anchorPanelEffectiveRevealedResult`, collapsing unbacked re-audit `REJECT` votes to `NO_VERDICT` so honest Workers receive `PASS` settlement payouts.
3. **`F-13` (Bounded Jail Episode Lookback & Recovery Clear)**:
   - `JailEscalationHeight` is removed when `JailCount` recovers to `0`, and `jailEpisodeCovers` bounds retrospective coverage to `RecordRetentionBlocks`.
4. **`P-02`, `P-03`, `R2-node-01`, `R2-node-04` (`x/task` & `x/hub` EndBlock Schedule Rebasing, Dedicated Panel Budget & Recoverable Row Deferral)**:
   - `AnchorPanelDueIndex` runs under its own dedicated per-block budget before shared task expiry queues, rebases delayed window materialization deadlines from the visit height, and isolates/recovers deferred `VerifyRoundIndexKey` and Hub maturity/expiry rows.
5. **`S-4` / `R2-node-02` (Zero-Change Dust-Sweep `relay_fee` Quantization)**:
   - Zero-change relayed dust-sweep withdrawals (`allowDustSweep == true`) on `ACTIVE` shield circuits require `relay_fee` quantized to `minDenomination / 200` (`500` atomic units for `100,000` min denomination), while normal change-bearing spends continue accepting standard relayer fees (`<= ShieldRelayFeeMax`).
6. **`P-03` / `R3-node-02` / `R3-node-03` (`x/hub` `EndBlock` Row Isolation, Observable Failure Counter/Events & 100-Block Circuit Breaker)**:
   - Isolates individual rows in `ProcessParameterBucketActivations`, `ProcessServiceBondEffectiveActivations`, `ProcessDueRewardEpochs`, `processServiceKeyRotationsEndBlock` (emitting `service_key_rotation_cancelled`), and `activateDueVrfKeysEndBlock` (emitting `vrf_key_activation_cancelled`) so a single failing row does not roll back healthy sibling rows.
   - Tracks consecutive step errors in `EndBlockStepFailures` (`hub/endblock_step_failures/v1`), emits `hub_endblock_step_error` (`step`, `consecutive_failures`, `height`, `error`), clears the counter on recovery, and halts `EndBlock` loudly once `consecutive_failures >= MaxConsecutiveHubEndBlockStepFailures` (`100`).

> **Note on `github.com/TrueOpen/wire` (`R2-NW-02`, `R3-CX-07`, `R3-node-05`)**: All `wire/dispatch` changes (`ComputeScaledVerifyDeadlineBlocks` where `baseBlocks == 0` floors to `1`, `DomainDLEQProofV2` header-only adjudication in `AdjudicateDLEQDecryptionFaultHeaderOnly`, and `DomainKCAEADKeyV2`) sit strictly behind disabled ADR-0047 entrypoints (`adr0047LiveHooksEnabled == false`) and do **not** alter active consensus execution.

> **WARNING**: Do **NOT** perform a rolling validator restart prior to the scheduled upgrade height, and do **NOT** replay pre-upgrade historical blocks from genesis using this binary without the historical binaries up to the upgrade height.

## Pre-Upgrade Verification Checklist (`R3-node-04`)

Before scheduling `v0.6.12-multimodal-asr` on an existing devnet, operators should confirm whether any legacy `f5da1e7` ADR-0047 store prefixes hold unfinalized records in the exported genesis / raw KVStore (`task/sublease_alloc/v1`, `task/voucher_chan_cur/v1`, `task/worker_epoch_audit/v1`):

```bash
# Inspect exported state or raw task KVStore before upgrade height for any legacy ADR-0047 entries:
noded export --height <pre_upgrade_height> | jq '.app_state.task'
```

- On standard devnets where ADR-0047 RPCs were never exercised against live chain state, these collections are empty and `CleanupDisabledADR0047State` is a deterministic no-op.
- If any legacy unfinalized `WorkerEpochAudit.PendingRevenueMicro` rows exist, `CleanupDisabledADR0047State` caps cumulative refunds strictly by `min(totalPendingAuditMicro, balance(task_challenge_effect))`, refunds active sessions into `task_escrow`, refunds closed `ACCOUNT`-isolated sessions to `RefundTarget.AccountAddress` (never to a restricted `IsIsolatedOwnerAccount` address), and logs + emits `adr0047_upgrade_refund_skipped` (`worker`, `epoch`, `session_id`, `amount`, `reason`) for any unattributed, pruned, capped, or already-closed shielded session row without halting the upgrade.

## What `v0.6.12-multimodal-asr` Executes at Upgrade Height

- **`R2-node-03` / `R3-node-04`**: Runs `TaskKeeper.CleanupDisabledADR0047State` and `HubKeeper.ResetDisabledADR0047InFlightWorkUnits`.
- **`R2-node-06`**: Explicitly calls `RebuildEscrowBalanceTotal`, `RebuildRewardsEarningsBalance`, and `RebuildServiceBondCustodyBalance` in `PreBlock` so `EndBlock` runtime invariants run purely read-only in `O(1)` from the very first upgraded block.
- **`F-11`**: When `x/shield` params are initialized (e.g., chains upgrading directly from `v0.6.7`), aligns `ShieldDenominations` to the canonical 7-tier V2 denomination set.

## Chain ID Classification Note (`S-06` / `R2-node-05`)

- `IsMainnetChainID` uses a strict explicit non-mainnet allowlist (`trueopen-devnet-*`, `trueopen-localnet-*`, `trueopen-e2e-*`, `trueopen-test-*`, `testing`, `localnet`, `devnet`, `node-simapp`).
- `scripts/testnet_multi_node.sh` defaults to `CHAIN_ID=trueopen-test-1` for local multi-node testing (`TRUEOPEN_SCHEDULE_UPGRADE` + embedded dev VK permitted).
- Chains named `trueopen-testnet-1` are intentionally classified as production-grade (`IsMainnetChainID == true`): they forbid `TRUEOPEN_SCHEDULE_UPGRADE` and embedded dev VKs and require standard governance upgrade proposals plus pinned V2 verifying keys (`shield_v2_vk_sha256` in `Plan.Info`).
