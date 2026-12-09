# Amendment to ADR-0040 (decisions 5 and 6) and ADR-0046 (decisions 1 and 9): Verifier-panel outcomes, missed duties and redraws

- Status: accepted for the devnet (plans `v0.6.9-worker-bond-multiple` and `v0.6.10-audit3`); to be carried into the ADRs in TrueOpen/monorepo (`docs/05-决策记录/ADR-0040-anchor-commit-sampled-proof.md`, `ADR-0046-image-video-generation-audit.md`).
- Date: 2026-12-08
- Applies to: node `devnet/v0.6.10-candidate` and the main-line branch of node#77.
- Supersedes: the parts of ADR-0040 decisions 5 and 6 and ADR-0046 decisions 1 and 9 quoted below. Everything else in those decisions stands.

The ADRs live in the monorepo. This file records, next to the code, what the chain now does where it departs from them, and why. It covers two rounds of change: the devnet regression of 2026-12-07 (plan v0.6.9) and the third audit of 2026-12-08 (plan v0.6.10-audit3), which withdrew part of the first.

## 1. Which panel outcomes pay the Worker (ADR-0040 decision 6, ADR-0046 decisions 1 and 9)

### What the ADRs said

ADR-0040 decision 6 (2026-11-29): an audit without a conclusion (fewer than two equal results, or no panel drawn) settles unverified: full refund to the user, nobody paid, nobody penalised. ADR-0046 decision 1 repeats it for image and video orders; decision 9 lets a version-3 member abstain with a reason and counts an abstention on no side.

### What plan v0.6.9 changed, and why it was withdrawn

On 2026-12-07 an honest Wan 480p order (b5f834da) was refunded to nothing because three overloaded members never committed. Plan v0.6.9 therefore settled every drawn panel without a decision and without a REJECT or UNAVAILABLE vote as a final PASS: the Worker was paid and the user charged at once.

The third audit (finding 2) showed this was gameable:

- Silence and abstention are free. Three colluding members could pass a cheating Worker just by not voting or by abstaining, with no publication window and no re-audit. A PASS vote at least goes through the publication window, can be overturned by a paid re-audit, and the overturned voter takes `round_divergence`. So "it gives colluders nothing they did not already have" was wrong.
- GATEWAY_FILE ("no Builder can serve the delivered file") and REQUEST_INVALID ("this order should not have been dispatched") mean the user got no usable result. Charging for them is wrong.
- An honest member could be made silent by the Worker itself (a slow or failing LoRA served only by the Worker), so a cheating Worker could both collect payment and get honest members jailed.

### The rule now (plan v0.6.10-audit3)

A Worker is paid only when at least one panel member positively checked the output and revealed PASS, and nobody revealed REJECT or UNAVAILABLE.

| A round closes without two equal results and... | Outcome |
|---|---|
| at least one member revealed PASS, no member revealed REJECT or UNAVAILABLE, no REJECT was left unbacked, and no member abstained with GATEWAY_FILE or REQUEST_INVALID ("endorsed") | **Provisional PASS.** Published for the publication window like a decided PASS, open to the same paid re-audit. A re-audit that rejects overturns it, and the member that passed it is a wrong voter (`round_divergence`). Unchallenged, it becomes final and the task settles as a PASS. The round's own result stays NO_VERDICT. |
| nobody revealed anything (all silent) | Unverified: refund, nobody paid, nobody penalised (ADR-0040 decision 6 as before). |
| every revealed vote is an abstention | Unverified, as above. |
| a member abstained with GATEWAY_FILE or REQUEST_INVALID | Unverified, as above: the user is never charged for an order whose file could not be served or that should not have been dispatched. |
| a member revealed REJECT or UNAVAILABLE (and there was no threshold) | Unverified, as above. |
| no panel was ever drawn | Unverified, as above. |

An ENCODING_ENV abstention (the member's own encoding environment differs) says nothing about the Worker and does not block an endorsement. Decided rounds (two equal results) are unchanged.

**One commit opens the reveal phase.** ADR-0040 decision 5 closed a round at its commit deadline when fewer than the threshold had committed, so a single member that checked could never be heard. A round now closes at its commit deadline only when nobody committed. With at least one commit it runs its reveal phase; a committed member that then does not reveal owes `commit_no_result` as in any round with a reveal phase.

**Members silenced by the Worker.** This part is off-chain (cortex) and changes no chain rule: a member whose fetch of Worker-served material (inputs, opening, a LoRA served only by the Worker) fails or runs out of its fetch budget, after retries, reveals UNAVAILABLE in time instead of staying silent. Two UNAVAILABLE votes are the existing "material unavailable" outcome for the Worker (evidence on chain); a single one blocks payment without faulting anyone. A member does not raise its hand for a task it cannot check (registry not installed, or the order's W does not fit the vote window), so it is never drawn for it.

### Residual risk, accepted

- One member that reveals a false PASS while the other two are silent publishes a PASS. It is caught only if someone pays for a re-audit in the publication window, exactly like two members voting a false PASS today; the lone voter carries the full `round_divergence` if overturned. The two silent members still take `verifier_miss`.
- An honest Worker whose panel is entirely silent is unpaid for that order (the 2026-11-29 decision). Plan v0.6.9's first-round retries (section 3) and the cortex capacity limit make this rarer.

## 2. One jail per overload, measured from the miss (ADR-0040 decision 6, Verifier table)

ADR-0040 decision 6 applies the Hub's existing consequences (jail count, weight, tombstone at the threshold) to each `verifier_miss` and `commit_no_result`. On 2026-12-07 an honest overloaded Verifier was tombstoned within minutes because every duty it already held when the first jail struck became one more jail.

Plan v0.6.9 recorded such a miss without raising the jail or the penalty tier again when the duty was assigned at or before the operator's last jail escalation. The third audit (finding 3) showed the boundary was taken at the wrong height: the escalation height was the task's settlement, which can come long after the miss; every seat the Verifier took in between was covered, so a Verifier could keep taking seats after its first real miss and escape their faults (panel misses carry no slash). The boundary was also per operator while penalties are per duty.

The rule now:

- A miss episode starts at the deadline the jailing miss happened at: the commit deadline for `verifier_miss`, the reveal deadline for `commit_no_result` (Task passes it as `DutyMissHeight`). When the deadline is unknown, the height the fault is applied at is used. The start never moves back.
- A later duty-miss on a duty assigned at or before the start is recorded (liability closed without credit, seat lost, slash if any) without raising the jail or the penalty tier. A duty assigned after it escalates, even if the first miss has not settled yet.
- Only duty-miss faults open an episode. A jail for what an operator did (divergence, commit/reveal mismatch, forgery, a Worker-duty fault) covers no later missed Verifier duty.
- Faults about what an operator did always escalate.
- Episode starts are not exported in genesis; InitGenesis derives them from the imported bonds and role faults (the last jailing Verifier timeout fault). Hub 6 -> 7 fills in a start for every operator with jails that has none (an UNBONDING operator was skipped before), from its fault rows or, when none survives, the upgrade height; existing starts are kept.

## 3. The first round waits for its panel; redraws (ADR-0040 decision 5, "no redraw")

ADR-0040 decision 5 says the automatic round has one attempt. Since plan v0.6.9 the first panel round of an audit that cannot form a panel (too few eligible operators, too few hand-raises, no draw beacon, a drawn member that cannot take its liability) freezes a new candidate window every `handraise_window_blocks` until its formation deadline (proof deadline + `anchor_verdict_window_blocks`, capped so the rest of the audit still fits before its verdict deadline). Nobody is penalised while it waits. Late and re-audit rounds keep one attempt.

Plan v0.6.10-audit3 adds two limits (audit findings 11 and 12):

- A round's hand-raise performance is counted once: for the window that formed the panel, or the one at which the round gave up. Retried windows are not counted, so a Verifier at capacity is not marked as "did not raise" once per retry of the same task.
- A drawn member whose own liability reservation fails is excluded from every later window of that task. A draw may run after its beacon is public (a backlog in the panel queue); without the exclusion a member that saw the draw could fail its own reservation on purpose (a bond change) to buy a redraw. The other members keep the retry.

## 4. Worker bond against the order (ADR-0044 interplay)

Plan v0.6.9 added `worker_bond_order_value_multiple` (k, 400 on the devnet): a winner whose bond in force is below k x the order's value cannot serve it. It was enforced as a self-ineligibility (a receipt and a `worker_dispatch_ineligible` fault, which jails), once per ticket. An honest Worker cannot always know the figure the record height sees: a top-up raises the active bond at once but the effective bond only from the next epoch, a slash on another order lowers it between ticket and record, and the rule starts at an upgrade height. Since plan v0.6.10-audit3 the record is refused (`WINNER_NOT_ELIGIBLE`) with no receipt and no fault, like the tier floor: the order goes to another Worker or fails without a charge. Cortex and nexus check the effective bond, the figure the chain uses, and refuse when it is unknown.
