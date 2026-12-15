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
6. **`P-03` / `R3-node-02` / `R3-node-03` / `R4-node-01` / `R5-node-01` (`x/hub` `EndBlock` Row Isolation, Observable Failure Counter/Events & 100-Execution Per-Step Circuit Breaker)**:
   - Isolates individual rows in `ProcessParameterBucketActivations`, `ProcessServiceBondEffectiveActivations`, and `ProcessDueRewardEpochs` so a single failing row does not roll back healthy sibling rows.
   - For per-block `EndBlock` sweep steps, tracks consecutive step failures in `EndBlockStepFailures` (raw KVStore prefix `hub/endblock_step_failures/v1`; `Keeper.GetEndBlockStepConsecutiveFailures` is an internal Go `Keeper` helper, not a gRPC/CLI query), emits `hub_endblock_step_error` (`step`, `consecutive_failures`, `height`, `error`), clears the counter on recovery, and halts `EndBlock` loudly once `consecutive_failures >= MaxConsecutiveHubEndBlockStepFailures` (`100` consecutive step executions, i.e., `100` blocks for per-block sweeps), while raw KVStore read/decode/delete failures halt `EndBlocker` immediately.
   - For epoch-end `processServiceKeyRotationsEndBlock` and `activateDueVrfKeysEndBlock`, failed due rows are atomically cancelled (emitting `service_key_rotation_cancelled` / `vrf_key_activation_cancelled`); if cancellation itself also fails due to inconsistent state, only the corrupt activation index entry is dropped (emitting `service_key_rotation_index_dropped` / `vrf_key_activation_index_dropped`) and the loop continues so sibling operators' rotations are never blocked, while raw KVStore read/iterator/key-decode/delete failures propagate immediately from `EndBlocker`.
   - **Operational Action Required on `*_index_dropped` (`R5-node-01`)**: Emitting `service_key_rotation_index_dropped` or `vrf_key_activation_index_dropped` means that specific operator's pending rotation/activation state was already corrupt on disk:
     1. That operator remains permanently stuck in pending state (it cannot `RotateServiceKey` or `RevokeServiceKey` on chain, and if it is a Cortex operator, `removeCortexIdentityOnTerminalBond` on terminal bond exit/tombstone will also fail until repaired).
     2. Chain state now violates `EnsureServiceKeyRotationInvariant` (`InvariantServiceKeyRotations`, enforced at node startup and during `noded export`). **Any node restart or genesis export while this condition persists will fail with `"refusing to load inconsistent TrueOpen state"`**.
     3. Therefore, upon observing `service_key_rotation_index_dropped` or `vrf_key_activation_index_dropped` in block events, operators **MUST immediately schedule a coordinated state-repair upgrade** to repair that operator's `PendingServiceKeyRotation` / address-reservation (or pending VRF) state, and **validators MUST NOT restart their `noded` processes prior to that coordinated repair upgrade**.

> **Note on `github.com/TrueOpen/wire` (`R2-NW-02`, `R3-CX-07`, `R3-node-05`)**: All `wire/dispatch` changes (`ComputeScaledVerifyDeadlineBlocks` where `baseBlocks == 0` floors to `1`, `DomainDLEQProofV2` header-only adjudication in `AdjudicateDLEQDecryptionFaultHeaderOnly`, and `DomainKCAEADKeyV2`) sit strictly behind disabled ADR-0047 entrypoints (`adr0047LiveHooksEnabled == false`) and do **not** alter active consensus execution.

> **WARNING**: Do **NOT** perform a rolling validator restart prior to the scheduled upgrade height, and do **NOT** replay pre-upgrade historical blocks from genesis using this binary without the historical binaries up to the upgrade height.

## Pre-Upgrade Store Inspection Note (`R3-node-04` / `R4-node-02`)

The 13 disabled ADR-0047 `x/task` collections store node-private `internaltypes` records and are **excluded from `noded export` genesis JSON** (`noded export` will never display them). In the raw `task` module KVStore (`x/task/types/adr0047_keys.go`), the three revenue/attribution collections use these exact prefixes:

- `task/adr0047_sublease_alloc/v1` (`SubLeaseAllocationKey`)
- `task/adr0047_voucher_cursor/v1` (`VoucherChannelCursorKey`)
- `task/adr0047_worker_epoch_audit/v1` (`WorkerEpochAuditKey`)

To inspect whether a live devnet holds any legacy `f5da1e7` records prior to scheduling `v0.6.12-multimodal-asr`, query the raw `task` KVStore directly via CometBFT `abci_query` (or offline PebbleDB prefix scan) rather than `noded export`, and inspect block events at the upgrade height for any `adr0047_upgrade_refund_skipped` events:

```bash
# Prefix-scan the three Map collections in the raw task KVStore via CometBFT RPC abci_query (/store/task/subspace):
#   task/adr0047_sublease_alloc/v1    -> 0x7461736b2f616472303034375f7375626c656173655f616c6c6f632f7631
#   task/adr0047_voucher_cursor/v1    -> 0x7461736b2f616472303034375f766f75636865725f637572736f722f7631
#   task/adr0047_worker_epoch_audit/v1 -> 0x7461736b2f616472303034375f776f726b65725f65706f63685f61756469742f7631
for prefix_hex in \
  0x7461736b2f616472303034375f7375626c656173655f616c6c6f632f7631 \
  0x7461736b2f616472303034375f766f75636865725f637572736f722f7631 \
  0x7461736b2f616472303034375f776f726b65725f65706f63685f61756469742f7631; do
  curl -s "http://127.0.0.1:26657/abci_query?path=%22/store/task/subspace%22&data=${prefix_hex}"
done
```

- On standard devnets where ADR-0047 RPCs were never exercised against live chain state, all 13 `task/adr0047_*/v1` prefixes are empty and `CleanupDisabledADR0047State` is a deterministic no-op.
- If any legacy unfinalized `WorkerEpochAudit.PendingRevenueMicro` rows exist, `CleanupDisabledADR0047State` caps cumulative refunds strictly by `min(totalPendingAuditMicro, balance(task_challenge_effect))`, refunds active sessions into `task_escrow`, refunds closed `ACCOUNT`-isolated sessions to `RefundTarget.AccountAddress` (never to a restricted `IsIsolatedOwnerAccount` address), and logs + emits `adr0047_upgrade_refund_skipped` (`worker`, `epoch`, `session_id`, `amount`, `reason`) for any unattributed, pruned, capped, or already-closed shielded session row without halting the upgrade.

## What `v0.6.12-multimodal-asr` Executes at Upgrade Height

- **`R2-node-03` / `R3-node-04`**: Runs `TaskKeeper.CleanupDisabledADR0047State` and `HubKeeper.ResetDisabledADR0047InFlightWorkUnits`.
- **`R2-node-06`**: Explicitly calls `RebuildEscrowBalanceTotal`, `RebuildRewardsEarningsBalance`, and `RebuildServiceBondCustodyBalance` in `PreBlock` so `EndBlock` runtime invariants run purely read-only in `O(1)` from the very first upgraded block.
- **`F-11`**: When `x/shield` params are initialized (e.g., chains upgrading directly from `v0.6.7`), aligns `ShieldDenominations` to the canonical 7-tier V2 denomination set.

## Chain ID Classification Note (`S-06` / `R2-node-05`)

- `IsMainnetChainID` uses a strict explicit non-mainnet allowlist (`trueopen-devnet-*`, `trueopen-localnet-*`, `trueopen-e2e-*`, `trueopen-test-*`, `testing`, `localnet`, `devnet`, `node-simapp`).
- `scripts/testnet_multi_node.sh` defaults to `CHAIN_ID=trueopen-test-1` for local multi-node testing (`TRUEOPEN_SCHEDULE_UPGRADE` + embedded dev VK permitted).
- Chains named `trueopen-testnet-1` are intentionally classified as production-grade (`IsMainnetChainID == true`): they forbid `TRUEOPEN_SCHEDULE_UPGRADE` and embedded dev VKs and require standard governance upgrade proposals plus pinned V2 verifying keys (`shield_v2_vk_sha256` in `Plan.Info`).
