# Changelog

## Unreleased

- **Configurable write buffer for application.db.** The new `app.toml` setting
  `write-buffer-mb` in `[application-db]` sets the goleveldb write buffer of
  the state database in MiB (at most 256). The default 0 keeps the database's
  own 4 MiB, and an `app.toml` without the section behaves as before. The
  setting is local to a node: no state, hash or file format changes, and it can
  be changed in either direction with a restart.
- **iavl v1.2.2 -> v1.2.8.** Upstream patch releases of the state tree
  library: the fast node cache is updated only after a version is written
  (cosmos/iavl#1142), pruning continues past a missing version and logs it,
  and an import waits for its last batch. The node encoding, the hashes and
  the key format are unchanged, so nodes can switch one at a time, with no
  upgrade height and no migration.
- **Devnet upgrade plan `v0.6.11-first-task-settlement`.** Carries the fix
  below ("a Worker's first task on a model settles after its epoch has
  closed"). No module version, parameter or store change and no migration;
  the plan only fixes the height at which every validator switches binaries:
  halt the running v0.6.10 binary at H-1 and start this one with
  `TRUEOPEN_SCHEDULE_UPGRADE=v0.6.11-first-task-settlement@H`. Tasks the
  old binary refused to settle settle on the Builder's next attempt.
- **Consensus-breaking: third audit fixes (devnet).** Upgrade plan
  `v0.6.10-audit3`; hub consensus version 6 -> 7, task unchanged at 6; no
  parameter change, no store key change (one new Task prefix,
  `task/anchor_panel_excluded/v1`, inside the existing store). Devnet enters
  it without governance: every validator halts the running v0.6.9 binary at
  H-1 and starts this one with `TRUEOPEN_SCHEDULE_UPGRADE=v0.6.10-audit3@H`.
  - Hub 6 -> 7: every operator with a jail count that is not tombstoned and
    has no miss episode start gets one (the last jailing duty miss among its
    surviving fault rows, else H); existing starts are kept. InitGenesis
    derives the starts the same way, so an imported chain keeps them.
  - An under-bonded winner (effective bond below
    `worker_bond_order_value_multiple` x `order_value`) is refused
    WINNER_NOT_ELIGIBLE with no winner-ineligible receipt and no fault
    (audit finding 1). Tombstoned and unbonding winners are still
    self-ineligible.
  - A panel audit pays the Worker only when a member revealed PASS (finding
    2): a round without a decision with at least one revealed PASS, no
    REJECT or UNAVAILABLE, no unbacked REJECT and no GATEWAY_FILE or
    REQUEST_INVALID abstention closes as a provisional PASS (publication
    window, open to a re-audit; an overturned PASS is a wrong vote). Every
    other audit without a decision (all silent, all abstaining, a vote
    against the Worker, never drawn) settles unverified: refund, nobody paid,
    nobody penalised. This withdraws v0.6.9's "unjudged delivery pays". A
    round with one commit runs its reveal phase; a committer that does not
    reveal then owes `commit_no_result`.
  - A miss episode starts at the missed deadline, not at the fault's
    settlement (finding 3): `TaskRoleFaultFact.DutyMissHeight`; a duty
    assigned after the first miss escalates even before that miss settles;
    only duty-miss faults open an episode.
  - A first panel round counts its window performance once (finding 11); a
    drawn member whose own reservation fails is excluded from the task's
    later windows (finding 12).

- **Consensus-breaking: Worker bond against the order (devnet).** Upgrade
  plan `v0.6.9-worker-bond-multiple`; hub consensus version 5 -> 6, no store
  key change. Wire is pinned at `fd6ce44` (branch
  `backport/v0.6.3-speech-generation`, the TrueOpen/wire#73 change `2e3d222`
  on v0.6.3). Same rule and migration as the main-line change (node#77):
  - New Hub parameter `service.worker_bond_order_value_multiple` (k). With
    k > 0 the dispatch record of a winner whose bond in force is below k x the
    order's `order_value` (`worker_max + verify_max`) is refused as winner
    ineligible, BOND_INSUFFICIENT, in both admission modes (a Worker with no
    bond serves no order while k > 0). Verifier duties are unchanged.
  - A `LIABILITY_EXHAUSTED` reject holds when the bond in force (zero without
    a bond row) is below k x `order_value`; a TIMEOUT attempt of such a member
    is not counted as a reject; an omission challenge for such a member fails.
  - `DefaultParams` keeps k = 0. Migration hub 5 -> 6 writes
    `RecommendedWorkerBondOrderValueMultiple` (400) unless a value is already
    set and commits the parameter body as a new params version.
  - Devnet enters it without governance: every validator halts the running
    binary at H-1 and starts this one with
    `TRUEOPEN_SCHEDULE_UPGRADE=v0.6.9-worker-bond-multiple@H`.
  - The same plan carries the fixes for the devnet regression run of
    2026-12-07 (base: the live binary ab40004 + the invariant fix 8838516),
    below. No further module version or store key change; one new Hub prefix
    (`hub/jail_escalation_height/v1`) inside the existing store.

- **Consensus-breaking: one jail per overload (devnet plan
  `v0.6.9-worker-bond-multiple`).** A `verifier_miss` or `commit_no_result`
  on a duty assigned at or before the operator's last jail escalation is
  recorded (liability closed without credit, seat lost, slash if any) but
  raises neither `jail_count` nor the penalty tier again: the duty was already
  held when the jail struck. Task passes the duty's assignment height (panel
  round `assignment_height`; a verification round's selection randomness
  height); the Hub keeps the height of each operator's last escalation. A
  duty assigned after the jail, an unknown assignment height, and every fault
  about what an operator did (divergence, mismatch, forgery, anchor reject)
  escalate as before. The hub 5 -> 6 migration starts the episode of every
  operator jailed at the upgrade at the upgrade height. Before this, three
  duties in flight tombstoned an honest overloaded Verifier within minutes.

- **Consensus-breaking: a first panel round waits for its panel (devnet plan
  `v0.6.9-worker-bond-multiple`).** When the first panel round of an anchor
  audit cannot form a panel (too few eligible operators, too few hand-raises,
  no draw beacon, a drawn member without liability), it no longer closes
  NO_VERDICT in the same block: it drops the window and freezes a new one
  every `challenge.handraise_window_blocks`, until its formation deadline
  (proof deadline + `anchor_verdict_window_blocks`, never later than what the
  rest of the audit needs before its verdict deadline). Late and re-audit
  rounds keep their single attempt. A round imported without its working row
  re-forms instead of closing.

- **Consensus-breaking: an unjudged delivery pays the Worker (devnet plan
  `v0.6.9-worker-bond-multiple`).** A panel audit that ends without a decision
  although a panel was drawn and no member revealed REJECT or UNAVAILABLE
  (members silent, abstaining, or PASS short of the threshold) settles as a
  PASS: the Worker is paid its price, members that revealed are paid their
  seat, the seats of silent members go to the treasury, and silent members
  keep their `verifier_miss` / `commit_no_result`. An audit with a vote against
  the Worker, or whose panel was never drawn, still settles unverified
  (refund, nobody paid, nobody penalised).

- **Consensus-breaking: speech generation.** Upgrade plan
  `v0.6.8-speech-generation`; no module version, store key, parameter or
  migration changes. This is the backport onto the shared devnet's build
  (`9b6318a`, hub 5 / task 6): Wire is pinned at `3ff46b4`, the same contract
  cherry-picked onto wire v0.6.3 (branch `backport/v0.6.3-speech-generation`).
  - A profile of runtime class `DIFFUSION_STEP_SAMPLE_V1` may declare
    `SPEECH_GENERATION` (8) next to `IMAGE_GENERATION` and `VIDEO_GENERATION`;
    every other registration rule of a diffusion profile is unchanged. A new
    text profile cannot declare it.
  - An order may name `SPEECH_GENERATION`. Admission serves it from diffusion
    profiles that declare it, and the generation params canonical JSON writes
    it as `"SPEECH_GENERATION"`. The receipt, the anchor-only audit, the
    recorded sample values, the opening and the panel rules are those of every
    version-3 audit: the chain does not tell a speech task from an image task.
  - `AUDIO_GENERATION` (9) is reserved: no profile may declare it and no
    order may name it.

- **Consensus-breaking: image and video generation, audited by diffusion step
  sampling.** In the same upgrade plan `v0.6.5-revenue-split`; no store
  migration, and text profiles and their audits keep their rules.
  - The Hub registers a diffusion profile: runtime class
    `DIFFUSION_STEP_SAMPLE_V1`, judgment `IVC_STEP_SAMPLE_V1`, encoding
    `RAW_FILE_SHA256_V1`, no aggregate proof; task types `IMAGE_GENERATION`
    and/or `VIDEO_GENERATION`; SAMPLED, single sample; one evidence
    requirement, the Worker anchor commitment of schema version 3 with a
    non-zero `registration_hash`; and zero values for every text-only field.
    A new text profile can no longer declare an image or video task type,
    and a new profile version must keep the runtime class of the model's
    previous version; stored profiles are not re-judged.
  - An order may name `IMAGE_GENERATION` or `VIDEO_GENERATION`. Admission
    serves text and chat from text profiles only, image and video from
    diffusion profiles only, and admits a diffusion order only when the
    task parameters read in panel mode validate (panel size, threshold, vote
    window, and a task terminal summary retention longer than a panel audit's
    life); otherwise `VERIFICATION_PROFILE_UNSUPPORTED`.
  - The receipt of such a task carries the anchor commitment alone, with a
    non-zero root, `output_leaf_count` 1 and `generated_token_count` equal to
    the order's `max_output_tokens`, and is accepted only from a selected Task
    Builder.
    The task is anchor-only.
  - Its audit is always a Verifier panel audit (mode 2), whatever
    `anchor_audit_mode`, with one-step sampling: the two positions are the
    raw values of `SHA-256("IVC-SAMPLE-1" || sample_beacon || hex(task_id))`
    and may repeat. The opening may come until the end of the opening and
    proof windows; the accepted opening is recorded as the proof and opens the
    panel round, and `MsgSubmitAnchorProof` is refused. Waiting for a late
    submission, the same opening sent again is the late submission.
  - A panel member may abstain on such an audit: NO_VERDICT with an
    `abstain_reason` and no position verdicts. It counts as a revealed vote
    toward no side, earns no seat and no re-audit fee slot, and is never
    reliable. Its Verifier liability is released without credit
    (`ReleaseTaskLiabilityWithoutCredit`): the release advances neither the
    jail-clear count nor penalty recovery. A REJECT may mark positions NO_VERDICT. The
    `ProofVerdictResultV1` digest of an abstention frames the reason as a
    ninth field; every other digest is unchanged.
- **Consensus-breaking: fee rule 3 (routing fee and model revenue).** Task
  consensus version 6; the upgrade plan is `v0.6.5-revenue-split`. A chain
  still at task 4 and hub 3 can take this plan directly: its handler runs
  task 4 -> 5 -> 6 and hub 3 -> 4 -> 5, and the startup check reads the loaded
  commitment in the previous format at the plan boundary, by module version
  rather than by plan name.
  - The 5 -> 6 migration moves the parameter body from fee rule 2 to fee rule
    3 with `routing_fee_bps` and `model_revenue_bps` at zero, as a new params
    version; the fee rule 2 body is archived with the commitment it was
    published with. A fee rule 2 genesis is moved the same way at InitGenesis.
    Tasks admitted before the upgrade keep fee rule 2: they pay neither fee and
    keep their plan hash. Governance raises the rates afterwards.
  - The fee section of the params commitment is framed by the body's own fee
    rule, so a fee rule 2 body hashes as before.
  - Admission refuses an order unless `order_value + routing_fee_max +
    model_revenue_max + tx_fee_reserve <= max_fee` (`ORDER_AMOUNT_INVALID`),
    and snapshots the two rates, the two maxima, the recording Builder as the
    routing fee payee and the model's `proposer_address`
    (`HubKeeper.GetModelProposerAddress`) as the model revenue payee.
  - Settlement under fee rule 3 rounds the maintenance of the verify share of
    an anchor-only task on its own, charges both fees on the inference the
    Worker is paid, without maintenance, and credits them to the payees'
    `claimable_task_fee` with the task, never held for a Worker batch. Unpaid
    panel seats are reported as `unpaid_seat_total` inside `maintenance_fee`,
    and a late panel round is weighed against the budget after the two fees.
  - Fee rule 3 plans commit under `TRUEOPEN_SETTLEMENT_PLAN_V2`; a fee rule 2
    plan that sets any field it does not have is refused.
  - `EventTaskSettled` carries `fee_rule_version` and the settlement items;
    `QuerySettlement` returns the same items. `TaskSettlementState` records
    whether the task's Worker net was held for its batch.
  - The genesis seeds start on fee rule 3.
  - Genesis checks a fee rule 3 settlement row against its budget snapshot
    (payees, rates, each fee within its maximum) and its maintenance against
    the Worker's, the Verifiers' and the unpaid seats', and accepts budget
    payees only as this chain's canonical addresses.
- **Consensus-breaking: dispatch weight, performance scores and stakeless
  admission.** Hub consensus version 5, in the same upgrade plan
  `v0.6.5-revenue-split`. A new `dispatch_weight` parameter group carries two
  one-way switches, `weight_rule_version` (1 -> 2) and `stakeless_admission`
  (false -> true); both start off, so no weight or admission changes at the
  upgrade.
  - The 4 -> 5 migration sets the group's defaults and recommits the Hub
    params under the next version (the commitment now frames the group), turns
    a jail count of 1 or 2 into a penalty tier for both duties, builds the slot
    indexes, starts every node's activity clock and freezes rule 1 into
    activated snapshot headers.
  - Hub counts dispatches, rejects (with a one-for-one offset of NO_CAPACITY
    rejects against recent accepts), Verifier windows and hand-raises,
    selections, reliable results, settlements and speed per node, bucket and
    duty in 7-day rings and a 30-day reliability ring, and freezes four-item
    performance scores and per-duty penalty factors into every snapshot. A
    Verifier score is captured for the capability the bucket draws:
    verification in a logprob bucket, audit in an anchor-audit bucket.
    An exempt reject (a collision or a confirmed liability exhaustion) counts
    as neither a dispatch nor a reject, and revoking a reject removes its
    dispatch too. A change of the day length on a day's first block keeps that
    day's number. Penalty tiers and the cheat mark recover through fault-free
    released duties. Task-side counts run in their own cache: a failed count is logged
    and never refuses a record or stalls a task.
  - Rule 2 scores stake against three times the profile minimum with the
    frozen score floor, uses the frozen performance scores and replaces the
    jail factor with the penalty factor, through Wire's shared
    `dispatch.CandidateWeightV2`; legacy jail counters are cleared in
    bounded EndBlock steps once it is on.
  - Stakeless admission lets nodes register and serve without a bond, within
    an unbonded slot share, an in-flight cap and an inactivity exit. Slots go
    to bonded newcomers first; a waitlist, displacement by bond and idle
    replacement keep the pool full without cycling. A dispatch record marks
    each round's pass (bonded with quota left, bonded with quota used up,
    unbonded), ranks rise within a pass and never repeat, and draw and
    omission challenges recompute each pass on the bonded-first order.
    Verifier windows and selections take bonded candidates first. A panel
    REJECT stands only with two members that met the minimum stake. An
    unbonded Worker is audited at the floor rate. A holder slashed to a zero
    bond while the unbonded share is full gives up its slot
    (`CANDIDATE_SLOT_EVICT_REASON_BOND_LOST`); idle holders are checked in
    turn from a cursor; a node disproved with a zero reservation is
    disqualified with a zero slash. Under rule 2 a support row below the
    support minimum is BOND_BELOW_MIN, never a new JAIL, keeps its freshness
    and activation, and with stakeless admission any declared row is a
    candidate.
  - `speed_smoothing_orders` is at most 1,000,000 and the speed item
    saturates; the three new per-block limits fit the global EndBlock budget.
    The bucket totals invariant compares the 7-day window only.
  - New queries for performance counters, a paged score list, a score
    preview, bucket totals and IDs, penalty states and the slot waitlist;
    events 146-150; reject code 39 for a dispatch attempt whose reject reason
    does not match its outcome. The dispatch record store keeps each round's
    pass and each attempt's reject reason.
  - Dispatch records frame each attempt's reject reason and each round's pass
    from the upgrade height, so Builders switch at that height; a record
    signed earlier no longer verifies and cannot back a rebuttal or a double
    dispatch challenge afterwards.
- Pin the immutable Wire v0.6.3 module, descriptor and registries: fee rule 3,
  the dispatch weight contract with the BOND_LOST eviction reason, the node
  inventory report and the diffusion step sampling contract. Node registers the
  inventory report domains and does not use them.

- **Consensus-breaking: a hand-raise whose stage ends without an assignment
  gives back its pending stage duty.** Each accepted Verifier hand-raise adds
  one to the operator's `pending_stage_duty_count`, and only the round's
  assignment took it off again. A round that failed or closed unassigned kept
  the count for good, and the operator could never withdraw its service
  unbonding. Task cleanup now releases the duty of each candidate fact whose
  stage did not reach FINALIZED when it deletes the fact.
  - Every upgrade into this binary recounts each Cortex operator's
    `pending_stage_duty_count` from the hand-raises Task holds, which clears
    the counts earlier binaries leaked. InitChain recounts it as well: an
    export does not carry the working row of an open panel round, so the
    imported round closes and its hand-raises end.
  - A node refuses to start when a count differs from the hand-raises Task
    holds, except at the height before an upgrade, which recounts first.

- Close an overdue panel challenge and settle its lock before finalizing the
  task when the regular sweep did not close the round.
- Keep the last block of the late submission window open to valid Worker
  submissions. The block-end sweep can expire it after transactions run.

- **Consensus-breaking: a panel Verifier holds and risks what the Verifier of
  a verification round holds and risks.**
  - Every drawn panel member reserves the task liability of the Verifier duty
    at assignment, from the facts frozen with its hand-raise. The Hub checks
    the audit capability for it (`FrozenFactLiabilityRequest.AuditPanel`); a
    request without the mark is judged as before. A panel candidate must have
    the liability available in its bond. If the reservation of a drawn member
    cannot be taken, none is taken and the round ends as a round that could
    not be formed (no decision; the task is settled unverified and refunded).
  - The reservations are released with the task's settlement. A round whose
    members revealed UNAVAILABLE and that the round of a late submission may
    follow releases the members that revealed at once
    (`ReleaseTaskLiability`), so a task never holds more than the 8 Verifier
    reservations the Hub admits.
  - At the task's settlement a member without a commit gets `verifier_miss`
    and a member with a commit and no result gets `commit_no_result` with the
    task's frozen `result_reveal_missing_slash_bps`, through
    `ApplyTaskRoleFault`, on the classification of the task's effective round:
    jail count, weight and tombstone as for a verification round. A member
    that revealed gets nothing. A member is faulted only if the round ran past
    its commit deadline (miss) or had a reveal phase that ran past its reveal
    deadline (no result); a member without a reservation is not faulted; a
    fault the Hub cannot apply is left out and does not hold up the settlement.
  - Removed: the Hub entry `ApplyPanelVerifierFault`, `PayTreasuryShare`, the
    fault types `anchor_verifier_missed` / `anchor_verifier_wrong_vote` (fault
    kinds 10 and 11 are no longer valid in a role fault row) and the invariant
    and prune exceptions made for them; the miss counters, the suspension, the
    deactivation and its effect on `QueryModelCapability` and on declaring the
    audit capability; the slash and the opener's reward for an overturned vote.
  - Kept: the bond allowance (`anchor_verifier_bond_multiple`,
    `anchor_verifier_allowance_window_blocks`), off at zero.
    `VerifierAuditStandingState` holds `audited_value` and `updated_height`
    only; `QueryVerifierAuditStanding` reports those and the allowance limit.
  - No longer read: `anchor_verifier_miss_trigger_count`,
    `anchor_verifier_miss_window_blocks`, `anchor_verifier_miss_slash_bps`,
    `anchor_verifier_miss_slash_from_trigger`,
    `anchor_verifier_wrong_vote_slash_bps`, `anchor_reaudit_reward_bps`. The
    fields stay and are still validated.

- **Consensus-breaking: one automatic panel round per audit.** The automatic
  re-assignment of a panel round is removed. Three Verifiers are drawn once;
  like a verification round of the logprob flow, the round is not repeated
  when its members do not respond.
  - A panel round that closes without a decision (fewer than
    `anchor_panel_threshold` equal votes at the vote deadline or once every
    member has voted, or no panel could be formed) ends the audit at once
    without a verdict. The task is then settled like a verification round
    without consensus: it fails with class `INSUFFICIENT_VERIFIER`, the Worker
    and the panel members are paid nothing, the user is refunded, and the
    Worker is not penalised, not paused and not counted. The same holds for
    every other end of a mode-2 audit without a verdict (no panel for a late
    submission, a schedule that ran out, a two-step draw the chain could not
    make). `timeout_reason` records `PANEL_INCONCLUSIVE` for information;
    no late window is opened for it. A drawn member that cast no vote by the
    vote deadline has its miss and no seat fee, as before; a member that had
    not voted when two equal votes decided the round early has no miss.
  - The threshold of UNAVAILABLE votes still records the Worker's timeout and
    opens the late-submission path with its one late round. The paid re-audit
    is unchanged.
  - Panel round numbers: 2 is the panel round; then at most one round on a
    late submission and at most one re-audit (numbers 3 and 4 in the order
    they are opened). The unused round kind 2 is reserved.
  - The verdict deadline of a mode-2 audit is one round span shorter:
    `proof deadline + anchor_verdict_window_blocks + 2 x round span +
    anchor_publication_window_blocks`, plus `anchor_late_window_blocks + 1
    round span` with late submission.
  - Fees: a task pays at most two panel rounds from the user's budget (the
    panel round and a late round). What is not spent returns to the user in
    the task's refund.
  - EndBlock no longer scans the candidate pool for a re-assignment; the
    store prefix `anchor_panel_last_scan_height` is removed.
  - After an import, a round that was still choosing its members ends the
    audit without a verdict at the first block (the task is refunded).
- **Fix: a deactivated panel Verifier is shown and treated as such; an
  overturned vote earns no seat fee.**
  - `hub model-capability` reports `audit_capability = false` for an operator
    that was deactivated after an overturned vote (the stored declaration is
    not rewritten), and `MsgDeclareModelSupport` with audit capability is
    refused for it. Nothing re-activates a deactivated operator. It was
    already left out of candidate windows, hand-raises and draws; tests now
    show it.
  - A member whose vote a re-audit overturned is not paid its seat of that
    round; the seat is not spent and stays in the user's refund. A member
    that cast no vote is not paid, as before; its seat goes to the treasury.
- **Fix (consensus-breaking): a Worker's first task on a model settles after
  its epoch has closed.** The first fault-free Worker task of an operator on a
  model is measured against the P30 order_value cutoff to activate the model
  support. Settlement read the cutoff from the pointer to the newest closed
  reward competition and failed with "latest closed P30 pointer is outside
  the settlement history" when that competition was the one of the task's own
  epoch or a later one, that is, whenever such a task was settled after its
  epoch had ended and been closed. The pointer never moves back, so `MsgSettle`
  failed on every retry and the task stayed unsettled. The cutoff is now the
  one in force when the task finished: the pointer while it is older than the
  task's epoch, otherwise the newest retained closed competition of the bucket
  below the task's epoch, otherwise the bootstrap floor. The reward sample
  still goes to the executing epoch. No store or parameter change; a task
  that was refused settles on the next attempt.
- **Fix (consensus-breaking): rows of a task with a Verifier-panel audit are
  kept while a panel may still have to read them.** A Worker proves the
  audited tasks of one epoch with one proof, and a Verifier that checks it
  for one task reads the audit row and the receipt of every task it covers.
  Evidence cleanup removed a settled task's rows at
  `task finality + evidence retention`, also while a task proven with it was
  still waiting for a later panel round, a late round or a re-audit; the
  members of that panel then could not check the proof and cast no vote.
  Cleanup of a task with a panel audit now waits (a) until its own
  `verdict_deadline_height` has passed, and (b) until every other panel
  audit that recorded the same `worker_proof_hash` is final
  (`result_height != 0`; a published verdict and a running re-audit are not
  final). New task store prefix `anchor_proof_group_index`, rebuilt on
  import. Audits decided by the validator vote and tasks without an audit
  are cleaned up as before.
- **Consensus-breaking: logprob-mode variant of the penalty rules
  (`logprob_reject_slash_bps`, `logprob_verifier_wrong_vote_slash_bps`).**
  Both parameters default to 0, which keeps today's behaviour. They apply to
  tasks verified by Verifier rounds, without an anchor audit.
  - When a challenge round diverges from round one, the disproved Worker is
    slashed `logprob_reject_slash_bps` of its task reservation, and each
    disproved round-one Verifier `logprob_verifier_wrong_vote_slash_bps`, in
    place of the challenge fault share frozen with the challenge funding.
  - With `logprob_reject_slash_bps` set, a task whose passed round one was
    overturned by its challenge round forfeits the Worker's batch of the
    period, as a rejected audit does. A round one that failed on its own, a
    round without consensus and a challenge that confirmed round one forfeit
    nothing.
  - Unchanged: the challenge round is the one paid re-check of such a task and
    can be opened once; settlement waits for the challenge window; a round
    without consensus refunds the user and does not penalise the Worker.
- **Consensus-breaking: slashes of panel Verifiers and the re-audit opener's
  reward.**
  - Wrong vote. The only case is a re-audit that overturned the published
    verdict: the members of the earlier rounds that voted the overturned value
    are slashed `anchor_verifier_wrong_vote_slash_bps` of their bond when the
    task settles (fault `anchor_verifier_wrong_vote`, no jail) and are
    deactivated. A vote on the minority side of a round that stood is no
    longer treated as wrong: it is neither slashed nor a reason for
    deactivation. The account that paid for the re-audit receives
    `anchor_reaudit_reward_bps` of what each slash took; the rest stays in the
    treasury.
  - Missed votes. From the `anchor_verifier_miss_slash_from_trigger`-th
    suspension inside the miss window, a suspension also slashes
    `anchor_verifier_miss_slash_bps` (fault `anchor_verifier_missed`, no
    jail), once per suspension. Earlier suspensions carry no slash.
  - Both faults take a share of the Verifier's bond as it stands and need no
    task-liability reservation. A slash the Hub cannot apply is dropped; it
    never keeps a round from closing or a task from settling.
  - Fault kinds 10 and 11 are accepted in role-fault rows; they are compared
    with no round classification and are pruned on their own retention.
- **Verifier-panel audit of two-step tasks; one upgrade for the series.**
  - A task of a two-step Profile (anchor commitment schema version 2) may be
    audited by a Verifier panel. The verdict deadline written at selection
    covers the list window, the beacon heights, the draw grace, the Worker's
    windows and the panel schedule (rounds, publication, late window). With
    late submission the Worker's opening and proof deadlines are watched from
    the position draw.
  - A missing commitment list has no late form: one block after the list
    deadline the audit ends as the existing timeout (the task fails, the
    `anchor_timeout` fault, no pause, no late window, no batch forfeiture).
  - The task retention bound (`cleanup.task_terminal_summary_retention_blocks`
    above the life of an audit) counts the panel schedule when
    `anchor_audit_mode = 2`; under the validator vote it is unchanged.
  - Panel assignments carry the Profile's registration hash. A dispatch
    record that names a Worker paused for a late submission is refused like
    any paused Worker. While the per-model brake withholds a rejection's
    slash, the forfeiture of the Worker's batch waits with it: the batch is
    marked and not paid; a release that applies forfeits it, a release that
    discards lets it be paid. A Worker's open obligations include an audit
    waiting for a late submission and a batch that is not paid or forfeited.
  - One upgrade plan, `v0.6.4-two-step-sampling`, carries the whole series:
    task 4 -> 5 and hub 3 -> 4, both committing the parameter bodies again.
    The separate plan name `v0.6.3-verifier-panel` is gone.
- **Upgrade `v0.6.3-verifier-panel`.** The governance plan of this name
  activates the binary that carries the Verifier-panel audit. The task module
  goes to consensus version 5 and the hub module to 4. The task and service
  parameter commitments frame the fields added for the panel audit, so the
  commitments the previous binary recorded no longer match the same bodies:
  both migrations commit the unchanged body again as a new params version
  (the replaced task version is archived, so tasks in flight read the same
  body). No parameter value changes; every new parameter stays zero until
  governance sets it. New store prefixes live inside the existing stores.
- **Consensus-breaking: audit standing of panel Verifiers.** The chain keeps a
  standing per operator that sits on Verifier panels and applies three rules
  to panel eligibility. Each is off while its task parameters are zero (the
  default).
  - Allowance (`anchor_verifier_bond_multiple`,
    `anchor_verifier_allowance_window_blocks`): the value of the tasks an
    operator was drawn for inside the current allowance window plus the task
    at hand, times the multiple, must not exceed its effective bond. Windows
    are consecutive spans of the window length.
  - Missed votes (`anchor_verifier_miss_trigger_count`,
    `anchor_verifier_miss_window_blocks`, counted per
    `batch_settlement_period_blocks`): a member that cast no vote in a round
    that ran to its vote deadline, or cast UNAVAILABLE while every other
    member judged the material, missed. A period with a miss counts once. Each
    time the periods with a miss inside the window reach another multiple of
    the trigger count the operator is ineligible for the whole next
    settlement period. A member that had not voted when the other members
    decided the round early is not counted.
  - Wrong votes (`anchor_verifier_wrong_vote_slash_bps` set): a member whose
    PASS or REJECT is the opposite of a final verdict decided by a panel or a
    re-audit is deactivated and drawn for no further panel. UNAVAILABLE is
    never a wrong vote, and a verdict that comes from a missed deadline, an
    expired late window, unavailable material or no conclusion makes nobody
    wrong.
  - No slash is applied by this change for a missed or a wrong vote, and the
    re-audit opener receives no reward yet.
  - Query `VerifierAuditStanding` (`audited_value` of the current window,
    missed periods, `suspended_until_period`, `deactivated`,
    `allowance_limit`). New task store prefix `verifier_audit_standing`,
    exported as `verifier_audit_standings`.
- **Consensus-breaking: per-Worker, per-period batch settlement
  (`batch_settlement_period_blocks`) and panel fees.**
  - With the task parameter set (default 0 = off), a task joins the batch of
    (its Worker, `dispatch record height / batch_settlement_period_blocks`)
    when its dispatch is recorded. The task still settles on its own and every
    other payee and the user's refund are paid with it, but the Worker's net is
    held (in the `task_challenge_effect` module account) and added to the
    batch's `worker_due`.
  - When the period is over and every member task is final the batch is
    queued; EndBlock pays queued batches in one credit each, oldest first, ties
    by operator address, at most `batch_settlement_max_workers_per_block` per
    block (one when unset). A batch whose payment fails is taken off the queue
    with its held amount untouched and does not stop the others.
  - A member task that settles on a rejected audit forfeits the batch
    (`FORFEITED_CHEAT`); one that settles on an expired late window forfeits
    it as `FORFEITED_TIMEOUT`. The held amount and the Worker net of members
    that become final later go to the treasury. A batch that was already paid
    is not taken back. A missed deadline without a late window, panel silence
    and audits that end without a verdict forfeit nothing.
  - A member task's rows, the audit among them, are kept until its batch is
    paid or forfeited (evidence cleanup waits for it).
  - Panel fees. A task judged by a Verifier panel pays the panel from its
    verify share, in its own settlement plan, and its Worker no longer carries
    that share (a task the audit did not select, or whose audit drew no panel,
    is unchanged). Each drawn round other than the re-audit is worth one
    verify share, one seat per member: a member that voted is paid its seat
    less maintenance, the seat of a member that did not vote goes to the
    treasury. A second or third round is paid only while the budget reserved
    for the task covers a whole round fee. On a rejected task the panel is
    paid out of what would have been refunded to the user. The re-audit panel
    is paid from the opener's fee when the task settles; the unvoted part of
    the fee goes to the treasury.
  - `AnchorAuditState.settlement_period` is set at sampling for a member task.
  - Queries `WorkerBatch`, `WorkerBatches`, `WorkerBatchTasks`; events
    `EventWorkerBatchQueued`, `EventWorkerBatchSettled`,
    `EventWorkerBatchForfeited`. A batch that waits for a member task's late
    submission is reported as `SUSPENDED` with `awaiting_late_count`; both are
    computed when the batch is read.
  - New task store prefixes `worker_batch`, `worker_batch_task` (both exported:
    `worker_batches`, `worker_batch_tasks`), `worker_batch_task_index`,
    `worker_batch_close_index`, `worker_batch_queue` (rebuilt on import).
- **Consensus-breaking: Worker timeout and late submission in panel audits
  (`anchor_late_window_blocks`).** With the task parameter set (default 0 =
  off; it applies to audits with `anchor_audit_mode = 2` only), a timeout no
  longer ends an audit.
  - A timeout is recorded when the opening or the proof deadline passes, when
    the threshold of a panel casts UNAVAILABLE, or when the re-assigned panel
    round also reaches no conclusion. The audit then waits for a late
    submission until `late_deadline_height` (the recording height plus the late
    window), fixed at the task's first timeout.
  - While it waits, `MsgSubmitAnchorOpening` and `MsgSubmitAnchorProof` are
    accepted past their deadlines. Recording the proof (again, for a panel
    timeout; the same proof or another over the same opening, new locations
    allowed) is the late submission. It opens one more panel round, which is
    not re-assigned. A task has one late attempt.
  - Opening deadline, proof deadline and cast-UNAVAILABLE timeouts are the
    Worker's own: its service bond is marked `dispatch_paused` (reason bit 1)
    until its late submission or the end of the audit, the timeout is counted
    in its rolling ledger, and without a late submission by the late deadline
    the audit ends as `LATE_EXPIRED`: the task fails and its settlement
    applies the `anchor_timeout` fault (no jail).
  - Panel rounds that reach no conclusion are never the Worker's: no pause, no
    ledger entry, no fault. The Worker may record its proof again to have one
    more panel drawn; if it does not, or that panel reaches no conclusion or
    cannot be formed, the audit ends without a verdict and the Worker is paid.
  - Rolling ledger: one entry per settlement period
    (`batch_settlement_period_blocks`) with a timeout of the Worker's own,
    kept for `anchor_timeout_rolling_window_blocks`. The timeout that makes the
    count exceed `anchor_timeout_free_count`, once per period, is not open to
    late submission: it ends at once as a missed deadline with the
    `anchor_timeout` fault. With either parameter at 0 nothing is counted.
  - With `anchor_late_window_blocks = 0` the outcomes of the previous entry
    stand unchanged; an audit keeps the rule of the parameters its task was
    accepted under.
  - The verdict deadline of an audit with late submission also covers the late
    window and one more panel round. A panel audit may now have four rounds
    (numbers 2 to 5).
  - Query `WorkerLateSubmissions`; events `EventAnchorWorkerTimeout`,
    `EventAnchorLateSubmitted`, `EventAnchorLateExpired`,
    `EventWorkerDispatchPaused`, `EventWorkerDispatchResumed`.
  - New task store prefixes `worker_timeout_ledger` (exported as
    `worker_timeout_ledgers`) and `worker_late_index` (rebuilt on import).
  - The pause flag is set, cleared and reported (`Query/WorkerQuota`) by this
    change; it does not yet refuse a dispatch record that names a paused
    Worker.
- **Consensus-breaking: Verifier-panel anchor audit (`anchor_audit_mode = 2`).**
  With the task parameter `anchor_audit_mode` set to 2, the audit of a sampled
  anchor task is decided by a panel of Verifiers instead of the validator
  vote. The parameter defaults to 0; modes 0 and 1 behave exactly as before,
  and a task keeps the mode of the parameters it was accepted under.
  - Selection reuses the Verifier machinery: when the Worker's proof is
    recorded the chain freezes the operators eligible for the task (audit
    capability past its waiting epoch, fresh support, bond at the task's
    minimum stake, not the Worker, not a member of an earlier panel of the
    task, and not a block-producer identity where `min_validator_separation`
    is set), ranks them into a candidate window, accepts hand-raises relayed by
    a selected Task Builder (`MsgSubmitVerifierHandraises` with `verify_round`
    set to the panel round) and draws `anchor_panel_size` members by weight.
    Panel rounds are numbered from 2; round 1 remains the task's own round.
  - Members submit a signed verification commit and reveal. The revealed
    verdict is PASS or REJECT over the sampled positions, or UNAVAILABLE. At
    closure a decision requires two thirds of the drawn members, rounded up.
  - A PASS or REJECT round publishes a provisional verdict for
    `anchor_publication_window_blocks`. Nothing is paid or slashed before the
    verdict is final. `MsgOpenChallengeRound` opens one paid challenge with a
    fresh panel during publication. An opposite decision replaces the original
    verdict. The opener's spent seat fees are recovered from actual slashes.
  - An inconclusive automatic round ends the audit as unverified. The user is
    refunded in full. A quorum of UNAVAILABLE verdicts follows the Worker
    material timeout and late submission rules.
  - Panel members are not paid by this change: the fee of each round is
    recorded on the round. The re-audit fee is held in the
    `task_challenge_effect` module account.
  - Queries: `AnchorPanelAssignments` (open rounds an operator must vote on),
    `AnchorAuditsUnderReview` (published verdicts that are not final), and
    `VerifierCandidateWindow` now also answers for an open panel round.
  - New task store prefixes `anchor_panel_selection`, `anchor_panel_due_index`,
    `anchor_panel_due_height`, `anchor_panel_member_index`,
    `anchor_under_review_index`, `anchor_panel_last_scan_height`. The working
    selection row of a round is not exported: after an import a round that was
    still choosing its members ends without a conclusion at the first block.
  - Parameter validation: with `anchor_audit_mode = 2`, `anchor_panel_size`
    must be 1..15 and `anchor_panel_threshold` a strict majority of it.
- **Consensus-breaking: registration hash in the Profile, input-token rule,
  per-model brake.** Three rules of the Verifier-panel contract. Each is off
  unless a Profile or a parameter turns it on.
  - **Registration hash.** The Worker anchor entry of a Profile's
    `required_infer_evidence` may carry `registration_hash`: the sha256 of the
    canonical `registration.json` its anchor audit is verified against. It is
    accepted only on that entry, as a non-zero 32-byte value, in
    `register-model-profile` JSON (`"registration_hash": "0x…"`) as well. An
    entry that sets it is framed with it as a fourth field, so the Profile's
    `evidence_schema_hash`, execution snapshot hash and registration body
    commit to it; an entry without it is framed and hashed exactly as before.
    `Query/Profile` returns it inside the evidence schema, and the Task keeper
    exposes `AnchorRegistrationHash(model_id, profile_version)`.
  - **Input-token rule** (`input_token_tolerance`, default 0 = off).
    `MsgRecordDispatch.input_tokens_attestations` may carry the user's signed
    statement of an order's input token count. With a non-zero tolerance in
    the parameters the task is recorded under, a statement that names the
    order, uses the order's signature scheme and signature chain id, and
    verifies as EIP-712 typed data (domain `TrueOpen Order Input Tokens`
    version `1`, type `OrderInputTokens(string chainId,bytes32 orderDigest,uint64 inputTokenCount,bytes32 attestationDigest)`)
    under the key that signed the order is kept with the task. A record
    without a statement, with two statements for one order, or with one that
    does not verify is accepted unchanged and the rule does not apply to that
    task; no dispatch record is refused and nobody is faulted for it. A
    takeover entry never carries one.
    A receipt of a task with a statement is refused when the prompt token
    count read from its Worker token commitment (`(size - 8) / 4 - generated`)
    is below `statement - tolerance`: `MsgSubmitInferReceipt` answers with
    status `REJECTED` and accepts nothing. The Worker may send another receipt
    before the inference deadline. If the deadline passes after such a
    refusal, the task ends as a refunded failure without the inference-timeout
    fault. New store prefixes `task_input_token_statement` and
    `task_input_token_refusal`; neither is part of the exported genesis.
  - **Per-model brake** (`anchor_brake_min_cases`, default 0 = off; needs
    `batch_settlement_period_blocks`). Per model and settlement period the
    chain counts the selected anchor audits settled (`audited`) and those that
    ended in a REJECT of the Worker's proof (`cases`; a missed deadline or
    unavailable material is an audit, not a case). The period trips when
    `cases >= anchor_brake_min_cases` and its rate is at least
    `anchor_brake_multiple_x1000 / 1000` times the mean rate of the preceding
    `anchor_brake_baseline_periods` periods that had audits and did not trip
    (the case count alone when there is none). From the tripping case on, the
    Worker slash of such a REJECT is withheld; the task still fails and the
    user is still refunded. `MsgReleaseAnchorBrake`, signed by the module
    authority, applies or discards the withheld slashes (at most 256 per
    message; repeat to continue). Later REJECT slashes of that period follow
    the release. `Query/AnchorBrake` returns the row (`period = 0` is the
    current period). Events `EventAnchorBrakeTripped` and
    `EventAnchorBrakeReleased`. Rows are exported in `anchor_brakes`; the
    withheld slashes are not part of the exported genesis.
    `anchor_brake_baseline_periods` is bounded at 64. Suggested values are
    published as `RecommendedAnchorBrakeMinCases` (3),
    `RecommendedAnchorBrakeMultipleX1000` (3000) and
    `RecommendedAnchorBrakeBaselinePeriods` (7).
- **Consensus-breaking: Worker bond floor, order quota and unbonding
  conditions.** Four Hub service parameters that were carried but not read are
  now applied. Each is off at its zero default, and a chain that sets none of
  them stores and answers exactly what it did before.
  - `worker_bond_floor_by_tier`: a dispatch record whose winner has an
    effective bond below the floor of the Profile's resource tier is refused.
    Tiers are listed once, in increasing order, within 1 to 5, with a non-zero
    amount.
  - `worker_quota_period_value_bps_of_bond` together with the Task parameter
    `batch_settlement_period_blocks`: the order value a Worker has reserved and
    settled in one settlement period may not exceed
    `effective_bond * bps / 10000`. The period of a task is
    `record_height / batch_settlement_period_blocks` under the task's own
    frozen parameters. A dispatch record reserves the task's order value; the
    record that does not fit is refused. At finality the reservation is
    replaced by the order value of the tokens the settlement billed (zero for
    a task that fails before verification). The coefficient is bounded at
    100000. Without a settlement period there is no quota.
  - A dispatch record is also refused while the winner's bond has
    `dispatch_paused` set.
  - These three refusals reject the new record with `WINNER_NOT_ELIGIBLE` and
    do nothing else: no ineligibility receipt, no fault, no change to any task
    already recorded. The existing ineligibility outcomes (tombstoned, fully
    unbonding, bond below the Profile minimum, liability not covered) are
    evaluated first and are unchanged.
  - `stop_dispatch_on_unbond_request`: a service unbonding request sets the
    pause reason `UNBONDING` (bit 2) on the bond; it is cleared when the
    operator's pending unbonding total returns to zero.
  - `unbond_requires_no_open_tasks`: a matured unbonding is not withdrawn
    while the operator is the Worker of a task that is not final.
  - `hub.v1.Query/WorkerQuota` answers the period (0 in the request is the
    current one), the quota at the current effective bond, the reserved and
    settled value, what is left, and `enforced` (true when both the
    coefficient and a settlement period are set).
  - Quota rows are exported and imported in Hub genesis field `worker_quotas`
    and deleted once they hold no reservation and lie 16 periods behind the
    operator's newest record. New store prefix `worker_quota`.
  - Suggested values are published as `RecommendedWorkerQuotaPeriodValueBpsOfBond`
    (1428), `RecommendedWorkerBondFloorRevenuePeriods` (7) and
    `RecommendedServiceUnbondingPeriodBlocks` (1209600). No default changed.
  - A task's terminal transition (settlement, or failure before verification)
    now reads the task's frozen parameters to find its settlement period. On a
    chain without a settlement period this is the only difference: one more
    read in those transactions, no state change.
- **Consensus-breaking: audit capability for Verifier panels.** A Cortex
  operator may declare `audit_capability` for a model in
  `MsgDeclareModelSupport`, alone or together with inference or verification
  capability. Nothing draws on it yet; the panel audit that does follows.
  - An operator that declares only audit capability needs a service bond at or
    above the model's `support_min_stake`, as for any support. Its support row
    is declared and fresh but never active: it carries no support vote weight
    and does not count towards a model's active support.
  - The capability is usable from the epoch after the one that switched it on
    (a new declaration, a lapsed one made again, or the flag added to a live
    row). No served task is needed first.
  - An audit-only row is kept fresh by the daily support confirmation
    (`MsgBatchConfirmModelSupport`, signed by the service key and relayed like
    any other): while the declaration stands, the bond covers the minimum and
    the capability is audit, a confirmation moves freshness to
    `support_window_epochs` from its epoch. It never activates the row and the
    waiting epoch is not served again. Repeating the declaration renews it as
    well. The refresh rule for inference and verification support is
    unchanged: a row that never served a task is still skipped, with or
    without the audit flag next to it.
  - With the service parameter `min_validator_separation` set, a declaration
    with audit capability is refused when the operator account or its service
    address is the operator account of a bonded consensus validator or an
    address registered to cast a validator's audit vote, or when the service
    key is a bonded validator's consensus key. The parameter is unset by
    default; a network that turns panel audit on should set it.
  - New store prefix `audit_capability_declared_epoch`. It is not part of the
    exported genesis: after an export and import a capability declared in the
    export epoch is usable at once instead of one epoch later.
  - Declarations without audit capability behave exactly as before.
- **Two-step sampling of the anchor audit (off by default).** A Profile
  version whose anchor evidence requirement carries
  `commitment_schema_version = 2` is audited in two steps: the first beacon
  only selects the task; the selected Worker records the hash of its per-row
  commitment list with `MsgSubmitAnchorCommitmentList`; the positions are then
  drawn in EndBlock from the aggregated proposer-VRF beacons of the
  `anchor_position_beacon_blocks` heights after the block that included the
  list. Opening and proof deadlines count from the draw.
  - The first accepted list is final: the same hash and size again is a NOOP,
    any other content is refused for the rest of the audit, and the message is
    refused after `list_deadline_height`.
  - No list by the deadline ends the audit REJECT with source `TIMEOUT`, settled
    as the existing timeout fault (the fault of a missing opening: the smaller
    slash, no jail, Task not paid). Everything the chain owes the audit can only
    delay it or end it NO_VERDICT: a contributing beacon that is missing or is
    not a proposer-VRF value restarts the window with fresh heights, and a draw
    that could no longer leave the full opening, proof and verdict windows is
    not made.
  - New parameters `verification.anchor_list_window_blocks` and
    `verification.anchor_position_beacon_blocks`, both zero by default
    (recommended 1,800 and 8). No `Default*` value changes. Registering a
    version-2 Profile is refused unless both are set and
    `beacon.vrf_required_from_height` is set and reached.
  - Profiles of schema version 1, unselected tasks and audits in flight are
    unchanged: a one-step audit row is byte for byte the previous one. The Task
    parameter commitment changes because it frames every field. Two new store
    prefixes inside the Task store (the sampling queue); no store key change.
- **Two-step sampling: fixes after the release-candidate audit.**
  - The chain gives its own position draw a grace of 256 blocks
    (`AnchorPositionDrawGraceBlocks`, a protocol constant). The verdict deadline
    written at selection is now `list deadline + beacon blocks + 256 + opening +
    proof + verdict windows`, and the draw is made as long as the three full
    windows still end by it. A list recorded in the last block of the list
    window no longer ends NO_VERDICT after one block of EndBlock delay or one
    restarted beacon window. No window of the Worker is shortened; the list
    deadline is unchanged; audits selected before the change keep the deadline
    they carry.
  - Parameter validation now compares the task retention
    (`cleanup.task_terminal_summary_retention_blocks`) with the real longest
    life of an audit: list window + beacon blocks + 256 + opening + proof +
    verdict windows, where the list window and beacon blocks are the configured
    ones or, when the body carries none, the recommended 1,800 + 8 that a task
    of a two-step Profile then runs on. Before, the fallback windows were not
    counted. A body recorded under the earlier rule stays valid as history and
    keeps its commitment; a parameter update or a genesis whose retention is
    not above the new bound is refused.
  - `MsgSubmitAnchorCommitmentList` with the recorded hash and size and
    another `list_uri` now corrects the recorded location (status APPLIED,
    `EventAnchorCommitmentListRecorded` emitted again with unchanged fields)
    while the audit has no final verdict: before and after the draw and after
    the list deadline. The new location must lie under the frozen
    `da_uri_prefix`. It changes nothing but `commitment_list_uri`. The hash and
    the size stay final: any other content is refused as before. With the
    recorded location, or after the verdict is final, the message is a NOOP.
    Before, a wrong first location could never be corrected.
  - A missing commitment list on a round that did not pass is applied at the
    same moment as a missing opening: only by a settlement at or after the
    verdict deadline. Before, it took the timeout fault from the block after
    the list deadline, where the one-step counterpart imposes nothing. The
    audit row still records REJECT / TIMEOUT one block after the list deadline,
    and a PASS round is decided by it from that block as before.
  - A chain that stops requiring the VRF beacon after a two-step Profile was
    registered can make no position draw. Such an audit now ends at its first
    draw visit as NO_VERDICT (source `TIMEOUT`) with a reason of its own that
    names `beacon.vrf_required_from_height`, instead of restarting windows
    until none fits: the Worker is paid, nothing is slashed. A draw whose
    beacons are verified proposer-VRF values is made as before.
    `MsgUpdateHubParams` now refuses to set `beacon.vrf_required_from_height`
    to zero, or above the current height once it has been reached, while a
    Profile version that is not delisted uses two-step sampling.
  - `docs/runbooks/anchor_two_step_sampling.md`: the heights of one audit, the
    longest audit life a Worker's retention must cover, the list message rules,
    the upgrade, and the stated residual of the position beacon (the last
    contributing proposers can re-roll the draw by withholding a block, and the
    Worker chooses which proposers those are) with guidance for
    `anchor_position_beacon_blocks`. The protocol is not changed for it.
  - **Upgrade plan `v0.6.4-two-step-sampling`; Task module consensus version
    4 -> 5.** The Task parameter commitment frames every field, so the fields
    added since the anchor audit release (18..43) change the hash of an
    unchanged body: after an in-place upgrade the stored commitment no longer
    matched, the parameter invariant failed and genesis export was refused until
    the next governance update. The 4 -> 5 migration writes the live body as a
    new params version with its commitment and archives the replaced version
    unchanged (rows bound to it keep reading it). A task retention that is not
    above the new bound is raised by the migration, with a logged note to
    confirm by governance. A chain whose commitment already matches is left
    alone. A genesis exported by the previous binary still carries the old
    commitment and is not accepted as it is by a cold start of this binary.
- **Consensus-breaking: anchor audit, material the Worker does not keep
  retrievable.** A validator that cannot obtain the opening, proof or manifest
  a Worker recorded may vote `UNAVAILABLE`.
  - The vote is accepted only in the second half of the verdict window (from
    `proof_deadline_height + (verdict_deadline_height - proof_deadline_height) / 2`);
    an earlier one is refused. It never closes an audit early, and the same
    validator may replace it with PASS or REJECT while the window is open.
  - PASS or REJECT at two thirds of the bonded voting power decide as before.
    At the verdict deadline an undecided audit is read on the votes as they
    stand, at current power: PASS above one third ends it NO_VERDICT (the
    material was obtainable); otherwise REJECT and UNAVAILABLE together at two
    thirds end it REJECT with source `MATERIAL_UNAVAILABLE`; otherwise
    NO_VERDICT.
  - `MATERIAL_UNAVAILABLE` settles as the existing timeout fault: the Task is
    not paid, the smaller slash, no jail. Silent validators still end an audit
    NO_VERDICT, which pays the Task and slashes nobody. Before this change a
    Worker could record an opening and a proof, keep them out of reach, and be
    paid in full.
  - All validators must switch to the new binary at the same height. There is
    no store migration and no parameter change. Audits in flight at the upgrade
    accept the new vote value.
- **A Worker publishes where it serves audit material from.** A Cortex
  operator's service descriptor may carry an `ANCHOR_DA` endpoint (kind 4): an
  `http://` or `https://` URL ending in `/`. When a Task is selected for audit,
  the endpoint its Worker's descriptor carries at that height is frozen into
  the audit as `da_uri_prefix`, and `MsgSubmitAnchorOpening` and
  `MsgSubmitAnchorProof` are refused unless every location they record lies
  under it. A Worker that has published none is not restricted, so Workers
  already serving and audits in flight are unaffected until the operator
  publishes one.
- Recorded audit locations and the `ANCHOR_DA` endpoint must be `http://` or
  `https://` URLs of printable ASCII with a host, an optional port in
  1..65535, no userinfo and no fragment. `http://a:99999/x`, which one URL
  parser accepts and another raises on, is refused.
- A recorded proof may be at most 256 MiB. The opening size has only a sanity
  ceiling (1 TiB): the bound an honest opening has to respect is a property of
  the Profile's registration and is applied off chain.
- A selection row left behind by a Task that the verify-open deadline already
  failed and refunded is dropped as stale. It used to return an invariant error
  out of EndBlock one block after the assignment deadline whenever the selection
  beacon had stayed unavailable until then.
- Hub: `beacon.vrf_required_from_height` can no longer be moved to a height the
  chain has already reached.
- **Consensus-breaking: value-evidence window.** A round closes as soon as every
  selected Verifier has revealed, which can be before its reveal deadline. The
  value-evidence window now runs `verifier_value_evidence_window_blocks` from
  that close instead of from the reveal deadline, so such a Task settles up to
  one reveal window sooner (600 blocks with the stock seeds). The last reveal
  still has the full window to be contradicted. A round closed on a missing
  reveal keeps the window it froze, a challenge round cuts the window the same
  way, and a Task whose round closed before the upgrade keeps its longer window;
  the Task value-evidence invariant accepts both shapes.
  - All validators must switch to the new binary at the same height. There is no
    store migration and no parameter change.
- The stock Genesis seeds change three Task and Hub values. They only affect a
  chain started from them; a running chain keeps the parameters it has.
  - `objective_forgery_slash_bps` from 300 to 30. A Worker or Verifier duty
    reserves the largest of the minimum liability, the order value and
    `effective_bond * bps`. With the seed bonds the last term decides, so each
    duty reserves a tenth as much and one operator can hold about ten times as
    many duties at once. The slash for a confirmed objective forgery is
    `reserved * bps`, so for those bonds it falls by about a hundredfold.
  - `challenge_open_bond` from 0 to 100000. A challenge round that agrees with
    round 1 now forfeits the opener's bond; one that disagrees refunds it.
  - `max_order_sequences_per_active_session` from 4096 to 65536.
- **Consensus-breaking: anchor-only verification.** A Profile version that
  requires the Worker anchor commitment is now verified by the anchor audit
  alone. Its Tasks draw no Verifier: the chain samples each one from the beacon
  at the same height and rate as before, a sampled Task is opened and proved by
  the Worker and decided by the validators, and an unsampled Task settles on the
  Worker's receipt. The share of the price a Verifier round would have taken is
  paid to the Worker. Profile versions without that commitment are unchanged.
  - This changes every Profile version that already requires the commitment,
    not only versions registered later: from the upgrade height on, new Tasks
    on those versions stop drawing Verifiers.
  - All validators must switch to the new binary at the same height. There is
    no store migration and no parameter change.
  - A Task whose receipt was accepted before the upgrade keeps the Verifier
    path it froze, including its challenge window.
- An anchor-only Task has no challenge round: `MsgOpenChallengeRound` is refused
  for it, so an unsampled Task of that kind has no dispute path.
- The billed token count of an anchor-only Task is the count in the Worker's
  signed receipt. No Verifier recounts it. A sampled audit does not detect a
  receipt that counts trailing prompt tokens as generated ones; the excess is
  bounded per Task by the prompt length and by the order's `max_output_tokens`.

## v0.2.0

Phase 1 is a coordinated breaking release for a fresh genesis. Retained Phase 0
state, Sessions and parameter commitments are not supported. See
[Wire v0.6.0](https://github.com/TrueOpen/wire/releases/tag/v0.6.0) for the
released protocol contract.

- Start inference on signed off-chain dispatch while independent chain
  admission records the accepted attempt. Preserve attempt-bound output,
  Builder replication, takeover and failure recovery.
- Prefund Sessions and support delegated order authorization, delayed
  withdrawals, cancellation and key changes.
- Enforce compensation, objective dispatch challenges, bounded verification
  evidence, frozen Task/Session policy and epoch snapshot scoring.
- Preserve service-key proof authority across rotation and emergency
  revocation, with bounded Genesis recovery and terminal cleanup.
- Pin the immutable Wire v0.6.0 module, descriptor and registries; synchronize
  the published token-ID fixture without adding display statistics to chain
  storage, validation or accounting.
- Build release binaries with Go 1.25.10, matching the module and contract CI.
- Fix `multi-node` initialization to render the custom Task Event gRPC and
  beacon settings from the shared application defaults instead of panicking
  with the SDK base configuration, preserve the requested minimum gas price,
  and reuse the existing DIRECT-signature preprocessing hook for valid gentxs.
