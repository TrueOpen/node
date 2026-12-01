# Mainnet / Devnet / Localnet Configuration

How the three chain environments should each deviate from the defaults under
`~/.node/config/`, and which dev-only behaviour must be off on mainnet.

## The three environments

| Environment | chain-id shape | Audience | Dev-only features | Guarantee |
|---|---|---|---|---|
| mainnet | `trueopen-mainnet-1` | Real users and real funds | None | Determinism, no payload leakage, no developer backdoor |
| devnet | `trueopen-devnet-*` | Partners, SDK, cortex and nexus integration | Some, documented below | Stable operation, reproducible bugs, developer inspection allowed |
| localnet | `trueopen-localnet-*` | One machine, CI, demos | All | Start, stop and reset in one command |

The risk this table exists for: if a mainnet forgets to disable the dev-only
beacon source (`placeholder_blockhash_v1`), consensus randomness becomes a
function of the header hash, and any rational proposer can influence sampling by
choosing its payload. That is why the freeze checklist carries it.

## Phase 1 integration seed clocks

Both development seeds use the same clocks, measured in committed blocks, except
for the epoch length. [phase1_network_windows.md](phase1_network_windows.md)
lists each clock with its nominal duration.

Successful commits and results advance as soon as every selected verifier has
submitted; these deadlines do not introduce a timer before accepting them.
Verifier proposal, evidence and model challenge windows still impose their
protocol waits. The published model manifest fixes its 100-block challenge
window and bootstrap timeouts (inference 100, commit 20, verification 50);
changing those requires a matching model profile, not an isolated seed edit.
Dispatch records are retained for 28800 blocks and Session history for 60480,
each covering the record, claim and rebuttal interval. These are integration
settings, not production calibration. Wall-clock duration depends on actual
block time.

## Required overrides

`noded init <moniker> --chain-id <id>` writes
`~/.node/config/{app.toml,config.toml,client.toml,genesis.json}` with
development-oriented defaults. Override the following per environment.

### Mainnet — `app.toml`

```toml
# Fees. min-gas-prices is the anti-spam floor and must be non-empty. It uses the
# canonical business denomination frozen in genesis.
minimum-gas-prices = "0.005uusdc"

# Beacon role assertion. Validators keep this true and provision
# config/vrf_key.json. RPC, seed and plain full nodes running the same binary
# must set it to false explicitly.
[beacon]
vrf-key-required = true

# Exposed surfaces.
[api]
enable = true
address = "tcp://0.0.0.0:1317"
enabled-unsafe-cors = false   # never wildcard CORS on mainnet
swagger = false               # off on mainnet to reduce attack surface

[grpc]
enable = true
address = "0.0.0.0:9090"

[grpc-web]
enable = true

# Retention; see the pruning section below.
pruning = "custom"
pruning-keep-recent = "362880"   # roughly 21 days at a 10s block
pruning-interval = "100"

[telemetry]
enabled = true
enable-hostname = false          # do not report hostname from mainnet
enable-hostname-label = false
enable-service-label = false
prometheus-retention-time = 3600

[state-sync]
snapshot-interval = 1000
snapshot-keep-recent = 2
```

### Mainnet — `config.toml` (CometBFT)

```toml
[consensus]
# The exact values are announced by the lead maintainer before genesis freeze.
timeout_propose = "3s"
timeout_prevote = "1s"
timeout_precommit = "1s"
timeout_commit = "1s"            # about a 1.2s to 1.4s block time once consensus and network round trips are added

[p2p]
laddr = "tcp://0.0.0.0:26656"
seeds = "<seed_1@ip:port>,<seed_2@ip:port>"
persistent_peers = ""            # configured per validator
max_num_inbound_peers = 40
max_num_outbound_peers = 10
addr_book_strict = true          # on for mainnet, so a forged address book is rejected

[mempool]
size = 5000
max_txs_bytes = 1073741824
recheck = true
broadcast = true
```

### Devnet — differences from mainnet

```toml
# app.toml
minimum-gas-prices = "0uusdc"    # zero fee, so load tests are cheap

[api]
enabled-unsafe-cors = true       # browser SDK integrators call it directly
swagger = true                   # kept for exploration

[telemetry]
enable-hostname = true           # hostname is useful for devnet monitoring

# config.toml
[consensus]
timeout_commit = "2s"            # faster blocks while debugging

[p2p]
addr_book_strict = false         # allows gossip between development machines
```

### Localnet

```toml
# app.toml
minimum-gas-prices = "0uusdc"

[api]
enable = true
enabled-unsafe-cors = true
swagger = true

# config.toml
[consensus]
timeout_commit = "1s"

[instrumentation]
prometheus = false               # a single CI machine does not need metrics
```

`cmd/noded/cmd/testnet_multi_node.go` embeds its own minimum gas price so a
localnet starts in one command; a long-lived localnet should still override it
by hand.

## Dev-only features and how mainnet disables them

| Feature | State | Where | How mainnet disables it |
|---|---|---|---|
| `placeholder_blockhash_v1` beacon source | Permitted only by the committed `vrf_required_from_height`; a build tag does not change the consensus decision | `x/hub/keeper/beacon_runtime.go`, `app/beacon_wiring.go`, `app/beacon_wiring_mainnet.go` | Production genesis fixes `required = 1`. Validators keep `[beacon] vrf-key-required = true`; non-producing nodes set it false explicitly |
| Relaxed signature gate | Does not exist | Strict service signature verification | No configuration may be added that skips verification |
| `unsafe-reset-all` CLI | Available by default | Inherited from the SDK server commands | Deny it in the mainnet systemd unit's command allowlist |
| `enabled-unsafe-cors` | Off by default | `app.toml` | Keep `false` |
| API `swagger` | Off by default | `app.toml` | Keep `false` |
| P2P `addr_book_strict` | On by default | CometBFT | Keep `true` |
| Large dev pre-allocations in genesis | Per genesis | Operator-owned | Mainnet genesis audit |

A new dev-only feature must do all three of: gate it in source behind a build
tag or a configuration switch; add a row to the table above; and record how it
is disabled, plus the verification result, here and in the release checklist.

## Frozen identity

Taken from `app/config.go` and `x/shared/types/keys.go`. These are identical in
all three environments, and any change goes through the breaking-change
template.

```text
AccountAddressPrefix = "trueopen"
business_denom       = "uusdc"   // canonical business denomination, genesis-only
consensus_bond_denom = "ubond"   // never enters the business funds domain
```

- mainnet: the chain-id contains `mainnet`, for example `trueopen-mainnet-1`.
- devnet: the chain-id contains `devnet`, for example `trueopen-devnet-2026-07`.
- localnet: prefer `trueopen-localnet-<username>`, so a localnet cannot
  accidentally peer with a devnet.

## State retention

| Environment | Strategy | keep-recent | Why |
|---|---|---|---|
| mainnet | `custom` | ~21 days (362880 blocks) | Indexer backfill and governance audit |
| devnet | `custom` | ~7 days (120960 blocks) | Bounded disk cost |
| localnet | `nothing` | unbounded | Single machine; full history is cheap |

## Start commands

```bash
# mainnet
noded start --home ~/.node --x-crisis-skip-assert-invariants=false

# devnet
noded start --home ~/.node --api.enable --grpc.enable

# localnet, single node
noded start --home ~/.node --api.enable --grpc.enable --minimum-gas-prices=0uusdc

# localnet, multiple nodes
noded testnet init-files --v 3 --chain-id trueopen-localnet-1 --output-dir ./mytestnet
```

- Keep `--x-crisis-skip-assert-invariants=false` on mainnet: invariants are
  asserted every block. It is slower, and it is what keeps state sound.
- `--api.enable` and `--grpc.enable` belong in `app.toml`; the flags are for
  testing.
- Override `--minimum-gas-prices` on the command line only for localnet and
  devnet. On mainnet `app.toml` must be its single definition, so it cannot be
  forgotten during an operational change.

## Genesis differences

Beyond `chain_id`, these genesis fields may differ per environment:

| Field | mainnet | devnet | localnet |
|---|---|---|---|
| Duration parameters in `hub.params.*` / `task.params.*` | Frozen specification values | May be shortened | Same as devnet |
| Genesis validator count | At least 4 | 1-3 | 1 |
| Pre-allocated balances | Only announced team and treasury accounts | Test faucet allowed | Development keys allowed |
| `consensus_version` of each module | Matches the module's `ConsensusVersion()` | Same | Same |

A mainnet genesis is signed off by the lead maintainer, the node maintainer and
security. Devnet and localnet genesis files are self-signed by their operator.

## Bridge genesis

A shared testnet or mainnet opens the canonical USDC bridge at genesis, with
zero `uusdc`. `noded genesis apply-bridge` writes the whole bridge from one
input file: the Hyperlane Mailbox, the MessageId multisig ISM over the
validators' bridge signers (threshold `ceil(2n/3)`, so 3 of 4), the Merkle tree
hook (required) and a no-op hook (default), the SYNTHETIC warp token with its
one remote router, and the Hub rows (`validator_bridge_signers`, route,
signer-set hash, limits, `genesis_allocated = 0`, the ARMED bootstrap and the
deployment manifest hash). Every owner is the x/gov module account.

The local object IDs are fixed: each object is the first of its kind on an
empty chain. Print them before the EVM side is deployed, and enroll the EVM
router against `local_warp_token_id` (it is already a bytes32):

```bash
noded genesis apply-bridge --print-ids
```

Run it last, after `collect-gentxs` and any `apply-seed`. The seed must not
fund `uusdc`, so `config/testnet_genesis_seed.json` is not usable here as it
stands. The command refuses rather than guesses when:

- any balance or the bank supply holds `uusdc`;
- the genesis already has a bridge, Hyperlane objects or warp tokens;
- there are fewer than 4 signers, or the signers do not map one-to-one onto
  the genesis validators;
- a signer is duplicated, has `key_version` other than 1, equals its operator
  address, or has a PoP that does not verify against the genesis `chain_id`;
- the limits differ from `hub.params.bridge.initial_*`, the bootstrap amount
  exceeds the inbound limit, `max_gas` exceeds `bridge_bootstrap_max_gas`, or
  the fee payer has no auth account.

The input file. Every value is an operator decision; the ones below are
placeholders. Addresses and hashes are `0x` hex. Operators, relayers,
recipient and fee payer are canonical `trueopen1...` accounts; a signer's
operator is its validator's operator address in account form.

```json
{
  "version": 1,
  "hyperlane_local_domain": 0,
  "origin": {
    "eip155_chain_id": 0,
    "domain": 0,
    "token_address": "0x<20 bytes>",
    "warp_router_address": "0x<20 bytes>",
    "mailbox_address": "0x<20 bytes>",
    "ism_address": "0x<20 bytes>",
    "decimals": 6
  },
  "remote_router_gas": "<positive integer>",
  "limits": {"inbound_limit_per_epoch": "<atomic units>", "outbound_limit_per_epoch": "<atomic units>"},
  "signers": [
    {"operator_address": "trueopen1...", "bridge_signer_address": "0x<20 bytes>",
     "key_version": 1, "pop_signature": "0x<65 bytes R||S||V>",
     "storage_location": "<checkpoint URI>"}
  ],
  "bootstrap": {"message_id": "0x<32 bytes>", "recipient": "trueopen1...",
                "amount": "<atomic units>", "fee_payer": "trueopen1...", "max_gas": 0},
  "manifest": {
    "evm_owner_or_proxy_admin": "0x<20 bytes>",
    "finality_source": "BRIDGE_ORIGIN_FINALITY_SOURCE_V1_FINALIZED_RPC",
    "finality_parameter": 0,
    "relayers": ["trueopen1..."],
    "evm_mailbox_code_hash": "0x<32 bytes>",
    "evm_warp_router_code_hash": "0x<32 bytes>",
    "evm_ism_code_hash": "0x<32 bytes>",
    "evm_deployment_tx_hash": "0x<32 bytes>",
    "evm_deployment_block_number": 0,
    "evm_deployment_block_hash": "0x<32 bytes>",
    "evm_ingress_pause_controller": "0x<20 bytes>",
    "evm_ingress_pause_controller_code_hash": "0x<32 bytes>"
  }
}
```

`business_denom` comes from `hub.params.phase0`; the route ID, signer-set
hash, threshold and manifest hash are derived and never read from the input.
The signers' `storage_location` is both the manifest agent entry and the
upstream checkpoint-discovery row, because the public Msg set has no
`MsgAnnounceValidator`.

Each validator produces its own `signers` entry on the machine that runs its
signer agent, never on the machine holding its operator key (bridge spec §8).
The commands take the operator address as text and open no keyring. The key
file is `0x` hex with mode `0600`, the form the Hyperlane validator agent
loads; `signer-keygen` never overwrites an existing file.

```bash
noded bridge signer-keygen --key-file /secure/bridge_signer.key
noded bridge signer-pop trueopen1<operator> --chain-id "$CHAIN_ID" \
    --key-file /secure/bridge_signer.key --storage-location s3://<bucket>/<path>
```

`genesis_signer` in the output is the `signers` entry above, verbatim.
`proposal` carries the same address and PoP as the base64 bytes a
`MintBondV1` or `RotateBridgeSignerV1` proposal takes; a rotation signs with
`--key-version` set to the validator's current version plus one. The command
refuses a key file other users can read and a signer equal to the operator's
own address, and checks the PoP with the chain's verifier before printing it.

For a key held in a KMS or HSM, export the digest, sign it there as a low-S
recoverable secp256k1 signature `R||S||V` with `V` in `{27,28}`, and check the
result before submitting it. Reviewers can run the same check on a proposal:

```bash
noded bridge signer-pop trueopen1<operator> --chain-id "$CHAIN_ID" \
    --signer-address 0x<20 bytes> --digest-only
noded bridge verify-signer-pop trueopen1<operator> 0x<signer> 0x<pop> --chain-id "$CHAIN_ID"
```

```bash
noded genesis apply-bridge bridge.json --home "$HOME_DIR" --dry-run  # check, print, write nothing
noded genesis apply-bridge bridge.json --home "$HOME_DIR"
noded genesis validate --home "$HOME_DIR"
```

Compare the printed `usdc_route_id`, `signer_set_hash`,
`deployment_manifest_hash`, `ism_validators` and
`remote_router_receiver_contract` with the EVM read-back. After launch,
`noded query hub bridge-status` must answer with the same values, `ACTIVE`,
not frozen, bootstrap `ARMED` and zero bank supply.

### Local bridge network

`scripts/localnet_bridge.sh` builds the same genesis for four validators on
one machine and drills the bridge through the `noded` CLI, with no EVM. Each
validator's signer row comes from `noded bridge signer-keygen` and
`signer-pop` as above; `scripts/bridgedrill` then plays the signer agents,
building inbound messages with MessageId multisig metadata from those key
files, which the local ISM accepts exactly as it would a relayed Sepolia
message.

```bash
RESET=1 scripts/localnet_bridge.sh   # set up, start, drill; nodes keep running
scripts/localnet_bridge.sh stop
```

The drill delivers the genesis-bound first inbound with a zero fee
(`noded tx hyperlane mailbox process`, bootstrap `ARMED` to `CONSUMED`), an
ordinary fee-paying inbound, and an outbound `noded tx warp transfer`. Every
key it creates is a throwaway local key, and the drill reads the signer key
files directly; nothing it produces may be used on a shared network.

### Local bridge with an EVM chain and real agents

`scripts/localnet_bridge_evm.sh` runs the whole bridge on one machine: anvil
with the official Hyperlane contracts (deployed by the Hyperlane CLI), the
four-validator TrueOpen network, four signer agents per origin chain and one
relayer. It follows the launch order above — signer keys, EVM route with an
ISM over them, enrollment against `local_warp_token_id`, a real first
`transferRemote` whose message id is bound in genesis — then lets the relayer
deliver that bootstrap message at zero fee, restarts it with a normal gas
price, and checks an ordinary inbound and an outbound back to anvil.

The relayer must be built from the TrueOpen fork of hyperlane-monorepo (branch
`trueopen/cosmos-evm-signing` on the pinned commit `e3b9c16`). Upstream signs
cosmos transactions with a cosmos secp256k1 key over `sha256(SignDoc)`;
TrueOpen accepts only `/cosmos.evm.crypto.v1.ethsecp256k1.PubKey` signers over
`keccak256(SignDoc)`. The fork adds the chain setting
`ethSecp256k1PubKeyTypeUrl` that switches to that signing. Use the CLI release
of the same commit (`@hyperlane-xyz/cli@45.2.0`).

```bash
cd ../hyperlane-monorepo/rust/main && cargo build --release --bin validator --bin relayer
AGENT_BIN_DIR=$PWD/target/release RESET=1 scripts/localnet_bridge_evm.sh
scripts/localnet_bridge_evm.sh stop
```

What the run established, and what a real deployment must keep:

- TrueOpen-side signer agents never announce: they find their storage
  location in genesis and skip the refused `MsgAnnounceValidator`. The
  `storage_location` in each signer row must be byte-for-byte the agent's
  announcement location (for local storage, `file://<path>`).
- The relayer caches each validator's announced locations, including an empty
  answer. Start it only after the EVM-side agents have announced, or it keeps
  reporting them as unannounced.
- The first delivery needs `gasPrice` 0 on TrueOpen so the fee matches the
  zero-fee bootstrap; afterwards the relayer runs with the normal price.
- The agents' built-in domain table fixes the chain name for known domain ids
  (31337 is `test4`); a TrueOpen domain must not collide with it.

## Related

- `upgrade_reset_live_migration.md` — switching environments and handling
  breaking changes.
- `build_and_test.md` — building on each platform.
- `../templates/breaking_change_migration.md` — the template required for a PR
  that changes any frozen field above.
- `cmd/noded/cmd/config.go` — where to move an override if it should become a
  built-in default.
