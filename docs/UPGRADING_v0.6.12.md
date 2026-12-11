# Upgrading `node` to `v0.6.12-multimodal-asr`

## Mandatory Coordinated Height Cutover (Never Rolling Restart)

`v0.6.12-multimodal-asr` introduces consensus-visible state-machine updates that are **not** height-gated outside the upgrade boundary and therefore **MUST** be deployed via a coordinated validator binary switch at the scheduled `v0.6.12-multimodal-asr` upgrade height:

1. **`P-01` / `R2-node-06` (`O(1)` Tracked Custody Totals)**:
   - Writes incremental running custody totals (`EscrowBalanceTotal`, `RewardsEarningsBalance`, `ServiceBondCustodyBalance`) on every `Stream`, `Earnings`, `ServiceBond`, and `Unbonding` state mutation and rebuilds all three totals deterministically inside `runMultimodalASRV0612Upgrade`.
2. **`F-12` (Unbacked Re-Audit `REJECT` Settlement View Parity)**:
   - `anchorSettlementView` now applies `anchorPanelEffectiveRevealedResult`, collapsing unbacked re-audit `REJECT` votes to `NO_VERDICT` so honest Workers receive `PASS` settlement payouts.
3. **`F-13` (Bounded Jail Episode Lookback & Recovery Clear)**:
   - `JailEscalationHeight` is removed when `JailCount` recovers to `0`, and `jailEpisodeCovers` bounds retrospective coverage to `RecordRetentionBlocks`.
4. **`P-02`, `P-03`, `R2-node-01`, `R2-node-04` (EndBlock Panel Schedule Rebasing, Dedicated Panel Budget & Recoverable Row Deferral)**:
   - `AnchorPanelDueIndex` runs under its own dedicated per-block budget before shared task expiry queues, rebases delayed window materialization deadlines from the visit height, and isolates/recovers deferred `VerifyRoundIndexKey` and Hub maturity/expiry rows.
5. **`S-4` / `R2-node-02` (Zero-Change Dust-Sweep `relay_fee` Quantization)**:
   - Zero-change relayed dust-sweep withdrawals (`allowDustSweep == true`) on `ACTIVE` shield circuits require `relay_fee` quantized to `minDenomination / 200` (`500` atomic units for `100,000` min denomination), while normal change-bearing spends continue accepting standard relayer fees (`<= ShieldRelayFeeMax`).
6. **`R2-NW-02` (`github.com/TrueOpen/wire` Upgrade to `e47f86c9c783`)**:
   - Upgrades `ComputeScaledVerifyDeadlineBlocks` (`baseBlocks == 0 -> 0`, `MaxScaledVerifyDeadlineBlocks = 17,280`).

> **WARNING**: Do **NOT** perform a rolling validator restart prior to the scheduled upgrade height, and do **NOT** replay pre-upgrade historical blocks from genesis using this binary without the historical binaries up to the upgrade height.

## What `v0.6.12-multimodal-asr` Executes at Upgrade Height

- **`R2-node-03`**: Refunds any stranded ADR-0047 `WorkerEpochAudit.PendingRevenueMicro` from `task_challenge_effect` back to its source session (or session owner if closed), clears all 13 disabled ADR-0047 `x/task` collections, and resets any non-zero `InFlightVerifyWorkUnits` on `OperatorADR0047Capability`.
- **`R2-node-06`**: Explicitly calls `RebuildEscrowBalanceTotal`, `RebuildRewardsEarningsBalance`, and `RebuildServiceBondCustodyBalance` in `PreBlock` so `EndBlock` runtime invariants run purely read-only in `O(1)` from the very first upgraded block.
- **`F-11`**: When `x/shield` params are initialized (e.g., chains upgrading directly from `v0.6.7`), aligns `ShieldDenominations` to the canonical 7-tier V2 denomination set.

## Chain ID Classification Note (`S-06` / `R2-node-05`)

- `IsMainnetChainID` uses a strict explicit non-mainnet allowlist (`trueopen-devnet-*`, `trueopen-localnet-*`, `trueopen-e2e-*`, `trueopen-test-*`, `testing`, `localnet`, `devnet`, `node-simapp`).
- `scripts/testnet_multi_node.sh` defaults to `CHAIN_ID=trueopen-test-1` for local multi-node testing (`TRUEOPEN_SCHEDULE_UPGRADE` + embedded dev VK permitted).
- Chains named `trueopen-testnet-1` are intentionally classified as production-grade (`IsMainnetChainID == true`): they forbid `TRUEOPEN_SCHEDULE_UPGRADE` and embedded dev VKs and require standard governance upgrade proposals plus pinned V2 verifying keys (`shield_v2_vk_sha256` in `Plan.Info`).
