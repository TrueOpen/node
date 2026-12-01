#!/usr/bin/env bash
#
# localnet_bridge_evm.sh — the whole USDC bridge on one machine: a local EVM
# chain (anvil) with the official Hyperlane contracts, a four-validator
# TrueOpen network, four bridge signer agents per origin chain and one relayer.
# Nothing is hand-built: every message is dispatched by a real Mailbox, signed
# by validator agents and delivered by the relayer.
#
# It follows the launch order of the bridge plan: signer keys exist first; the
# EVM route is deployed with an ISM over them and enrolled against TrueOpen's
# fixed warp token ID; the first inbound is dispatched on the EVM side and
# bound in TrueOpen genesis; only then does TrueOpen start, followed by the
# agents. The relayer delivers that first message with a zero fee (bootstrap
# ARMED -> CONSUMED), is restarted with a normal gas price, and then carries
# an ordinary inbound and an outbound back to the EVM side.
#
# Requirements (see docs/runbooks/mainnet_devnet_config.md):
#   anvil, cast             Foundry
#   hyperlane               Hyperlane CLI matching the agents' commit
#   validator, relayer      agents built from the TrueOpen relayer fork
#                           (ethSecp256k1PubKeyTypeUrl); AGENT_BIN_DIR
#   npx                     compiles the mock USDC with solc-js
#
# Usage:
#   AGENT_BIN_DIR=/path/to/rust/main/target/release RESET=1 scripts/localnet_bridge_evm.sh
#   scripts/localnet_bridge_evm.sh stop
#
# Every key is a throwaway local key (anvil's well-known dev accounts and fresh
# keys). Nothing here may be used on a shared network.

if [ -z "${BASH_VERSION:-}" ]; then
    exec bash "$0" "$@"
fi

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

CHAIN_ID="${CHAIN_ID:-trueopen-bridge-evm-local-1}"
WORK_DIR="${WORK_DIR:-$REPO_ROOT/build/bridge-evm-localnet}"
AGENT_BIN_DIR="${AGENT_BIN_DIR:-$REPO_ROOT/../hyperlane-monorepo/rust/main/target/release}"
HYPERLANE="${HYPERLANE:-$(command -v hyperlane || echo "$HOME/.local/hyperlane-cli/node_modules/.bin/hyperlane")}"
NODES=4
KEYRING=test
LOCAL_DOMAIN="${LOCAL_DOMAIN:-4242}"
ANVIL_PORT="${ANVIL_PORT:-8545}"
# The agents carry a built-in name for every known domain id and refuse a
# different one; 31337 is "test4".
ANVIL_CHAIN=test4
ANVIL_DOMAIN=31337
PORT_BASE="${PORT_BASE:-36600}"
METRICS_BASE="${METRICS_BASE:-39600}"
BOOTSTRAP_AMOUNT="${BOOTSTRAP_AMOUNT:-25000000}"
INBOUND_AMOUNT="${INBOUND_AMOUNT:-10000000}"
OUTBOUND_AMOUNT="${OUTBOUND_AMOUNT:-4000000}"
GAS_PRICE="${GAS_PRICE:-0.2}"
RESET="${RESET:-0}"

ANVIL_RPC="http://127.0.0.1:$ANVIL_PORT"
# anvil's deterministic dev accounts: deployer, EVM user, EVM relayer.
DEPLOYER_KEY=0xac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80
USER_KEY=0x59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d
EVM_RELAYER_KEY=0x5de4111afa1a4b94908f83103eb1f1706367c2e68ca870fc3fb9a804cdab365a

NODED="$WORK_DIR/bin/noded"

log() { printf '\033[1;34m[bridge-evm]\033[0m %s\n' "$*"; }
die() { printf '\033[1;31m[bridge-evm]\033[0m %s\n' "$*" >&2; exit 1; }

home_of() { echo "$WORK_DIR/node-$1"; }
port() { echo $((PORT_BASE + 10 * $1 + $2)); }   # 0 p2p, 1 rpc, 2 grpc
rpc_of() { echo "tcp://127.0.0.1:$(port "$1" 1)"; }
signer_key_file() { echo "$WORK_DIR/signers/signer-$1.key"; }
checkpoints() { echo "$WORK_DIR/checkpoints/$1/signer-$2"; }   # origin, index

noded() { "$NODED" "$@" 2> >(grep -v 'sonic' >&2); }
n0() { noded "$@" --home "$(home_of 0)" --keyring-backend "$KEYRING"; }
q0() { noded query "$@" --home "$(home_of 0)" --node "$(rpc_of 0)" -o json; }
evm() { cast "$1" --rpc-url "$ANVIL_RPC" "${@:2}"; }

stop_all() {
    for pidfile in "$WORK_DIR"/pids/*.pid; do
        [ -f "$pidfile" ] || continue
        kill "$(cat "$pidfile")" 2>/dev/null || true
        rm -f "$pidfile"
    done
}

# background <name> <command...>: start a process with its own log and pid file.
background() {
    local name="$1"; shift
    "$@" > "$WORK_DIR/logs/$name.log" 2>&1 &
    echo $! > "$WORK_DIR/pids/$name.pid"
    # Detached, so stopping one later is not reported as a job termination.
    disown $!
}

# wait_for <seconds> <description> <command...>: poll until the command succeeds.
wait_for() {
    local seconds="$1" what="$2"; shift 2
    for _ in $(seq "$seconds"); do
        if "$@" >/dev/null 2>&1; then return 0; fi
        sleep 1
    done
    die "timed out after ${seconds}s waiting for $what (logs in $WORK_DIR/logs)"
}

if [ "${1:-}" = "stop" ]; then
    stop_all
    log "stopped"
    exit 0
fi

for tool in jq cast anvil npx; do command -v "$tool" >/dev/null || die "$tool is required"; done
[ -x "$HYPERLANE" ] || die "hyperlane CLI not found; set HYPERLANE"
[ -x "$AGENT_BIN_DIR/validator" ] && [ -x "$AGENT_BIN_DIR/relayer" ] \
    || die "validator/relayer not found in AGENT_BIN_DIR=$AGENT_BIN_DIR"

if [ "$RESET" = "1" ]; then
    stop_all
    rm -rf "$WORK_DIR"
fi
[ -e "$WORK_DIR/node-0" ] && die "$WORK_DIR already exists; set RESET=1 to rebuild it"
mkdir -p "$WORK_DIR"/{bin,logs,pids,signers,db,registry/chains/$ANVIL_CHAIN,contracts}

log "build noded"
(cd "$REPO_ROOT" && go build -o "$NODED" ./cmd/noded) 2>&1 | grep -v sonic || true

# ---------------------------------------------------------------------------
log "1/9 bridge signer keys (one per validator, shared by both origins)"
SIGNER_ADDRS=()
for i in $(seq 0 $((NODES - 1))); do
    ADDR="$(noded bridge signer-keygen --key-file "$(signer_key_file "$i")" | awk '/bridge_signer_address/ {print $2}')"
    SIGNER_ADDRS+=("$ADDR")
done
SIGNERS_SORTED="$(printf '%s\n' "${SIGNER_ADDRS[@]}" | tr 'A-F' 'a-f' | sort)"

# ---------------------------------------------------------------------------
log "2/9 anvil + Hyperlane core"
background anvil anvil --port "$ANVIL_PORT" --chain-id "$ANVIL_DOMAIN" --block-time 1 --silent
wait_for 30 "anvil" evm block-number
cat > "$WORK_DIR/registry/chains/$ANVIL_CHAIN/metadata.yaml" <<EOF
chainId: $ANVIL_DOMAIN
domainId: $ANVIL_DOMAIN
name: $ANVIL_CHAIN
protocol: ethereum
rpcUrls:
  - http: $ANVIL_RPC
nativeToken: {name: Ether, symbol: ETH, decimals: 18}
blocks: {confirmations: 1, reorgPeriod: 0, estimateBlockTime: 1}
isTestnet: true
EOF
DEPLOYER="$(cast wallet address --private-key "$DEPLOYER_KEY")"
cat > "$WORK_DIR/core-config.yaml" <<EOF
owner: "$DEPLOYER"
defaultIsm: {type: testIsm}
defaultHook: {type: merkleTreeHook}
requiredHook:
  type: protocolFee
  owner: "$DEPLOYER"
  beneficiary: "$DEPLOYER"
  maxProtocolFee: "1000000000000000000"
  protocolFee: "0"
proxyAdmin: {owner: "$DEPLOYER"}
EOF
(cd "$WORK_DIR" && HYP_KEY="$DEPLOYER_KEY" "$HYPERLANE" core deploy -r ./registry --chain "$ANVIL_CHAIN" \
    -o core-config.yaml -y) > "$WORK_DIR/logs/core-deploy.log" 2>&1 || die "core deploy failed; see logs/core-deploy.log"
# No IGP is deployed: the agents run with gas payment enforcement off. Record
# that in the registry, or agent-config stops at an interactive prompt.
echo 'interchainGasPaymaster: "0x0000000000000000000000000000000000000000"' \
    >> "$WORK_DIR/registry/chains/$ANVIL_CHAIN/addresses.yaml"
addr_of() { grep "^$1:" "$WORK_DIR/registry/chains/$ANVIL_CHAIN/addresses.yaml" | awk '{print $2}' | tr -d '"'; }
EVM_MAILBOX="$(addr_of mailbox)"

log "3/9 mock USDC + collateral warp router (ISM: 3 of the 4 bridge signers)"
npx -y solc@0.8.24 --bin --optimize -o "$WORK_DIR/contracts" "$SCRIPT_DIR/bridge_evm/MockUSDC.sol" >/dev/null 2>&1
EVM_USDC="$(evm send --private-key "$DEPLOYER_KEY" --create "0x$(cat "$WORK_DIR"/contracts/*MockUSDC.bin)" --json | jq -r '(.data // .) | .contractAddress')"
mkdir -p "$WORK_DIR/registry/deployments/warp_routes/USDC"
{
    echo "$ANVIL_CHAIN:"
    echo "  type: collateral"
    echo "  token: \"$EVM_USDC\""
    echo "  owner: \"$DEPLOYER\""
    echo "  mailbox: \"$EVM_MAILBOX\""
    echo "  interchainSecurityModule:"
    echo "    type: messageIdMultisigIsm"
    echo "    validators:"
    sed 's/^/      - "/; s/$/"/' <<<"$SIGNERS_SORTED"
    echo "    threshold: 3"
} > "$WORK_DIR/registry/deployments/warp_routes/USDC/$ANVIL_CHAIN-deploy.yaml"
(cd "$WORK_DIR" && HYP_KEY="$DEPLOYER_KEY" "$HYPERLANE" warp deploy -r ./registry --id "USDC/$ANVIL_CHAIN" -y) \
    > "$WORK_DIR/logs/warp-deploy.log" 2>&1 || die "warp deploy failed; see logs/warp-deploy.log"
EVM_ROUTER="$(grep -E '^[ -]*addressOrDenom:' "$WORK_DIR/registry/deployments/warp_routes/USDC/$ANVIL_CHAIN-config.yaml" \
    | head -1 | grep -oE '0x[0-9a-fA-F]{40}')"
EVM_ISM="$(evm call "$EVM_ROUTER" 'interchainSecurityModule()(address)')"

log "4/9 enroll TrueOpen's warp token on the EVM router"
IDS="$(noded genesis apply-bridge --print-ids)"
MAILBOX="$(jq -r .local_mailbox_id <<<"$IDS")"
WARP_TOKEN="$(jq -r .local_warp_token_id <<<"$IDS")"
evm send --private-key "$DEPLOYER_KEY" "$EVM_ROUTER" 'enrollRemoteRouter(uint32,bytes32)' "$LOCAL_DOMAIN" "$WARP_TOKEN" >/dev/null
# Signer agents announce on anvil, which costs gas.
for ADDR in "${SIGNER_ADDRS[@]}"; do
    evm send --private-key "$DEPLOYER_KEY" "$ADDR" --value 1ether >/dev/null
done

# ---------------------------------------------------------------------------
log "5/9 TrueOpen validators and the relayer account"
# Newer Foundry wraps --json output in {data: ...}; accept both shapes.
TRUEOPEN_RELAYER_KEY="$(cast wallet new --json | jq -r '(.data // .) | (if type == "array" then .[0] else . end) | .private_key')"
for i in $(seq 0 $((NODES - 1))); do
    H="$(home_of "$i")"
    noded init "validator-$i" --chain-id "$CHAIN_ID" --home "$H" >/dev/null 2>&1
    noded keys add validator --keyring-backend "$KEYRING" --home "$H" >/dev/null 2>&1
    ADDR="$(noded keys show validator -a --keyring-backend "$KEYRING" --home "$H")"
    noded genesis add-genesis-account "$ADDR" 2000000000ubond --home "$(home_of 0)" >/dev/null
    [ "$i" != 0 ] && noded genesis add-genesis-account "$ADDR" 2000000000ubond --home "$H" >/dev/null
    noded genesis gentx validator 1000000000ubond --chain-id "$CHAIN_ID" \
        --keyring-backend "$KEYRING" --home "$H" >/dev/null 2>&1
    [ "$i" != 0 ] && cp "$H"/config/gentx/*.json "$(home_of 0)/config/gentx/"
done
n0 keys import-hex relayer "${TRUEOPEN_RELAYER_KEY#0x}" >/dev/null 2>&1
RELAYER="$(n0 keys show relayer -a)"
noded genesis add-genesis-account "$RELAYER" 1ubond --home "$(home_of 0)" >/dev/null
noded genesis collect-gentxs --home "$(home_of 0)" >/dev/null 2>&1

log "6/9 first inbound on anvil, bound in genesis"
USER="$(cast wallet address --private-key "$USER_KEY")"
RELAYER_BYTES32="0x000000000000000000000000$(noded debug addr "$RELAYER" | awk '/Address \(hex\)/ {print tolower($3)}')"
evm send --private-key "$DEPLOYER_KEY" "$EVM_USDC" 'mint(address,uint256)' "$USER" 1000000000000 >/dev/null
evm send --private-key "$USER_KEY" "$EVM_USDC" 'approve(address,uint256)' "$EVM_ROUTER" "$(cast max-uint)" >/dev/null
transfer_in() {   # amount -> prints the dispatched message id
    local quote receipt
    quote="$(evm call "$EVM_ROUTER" 'quoteGasPayment(uint32)(uint256)' "$LOCAL_DOMAIN" | awk '{print $1}')"
    receipt="$(evm send --private-key "$USER_KEY" "$EVM_ROUTER" 'transferRemote(uint32,bytes32,uint256)' \
        "$LOCAL_DOMAIN" "$RELAYER_BYTES32" "$1" --value "$quote" --json)"
    # DispatchId(bytes32 indexed messageId) from the Mailbox.
    jq -r --arg mailbox "$(tr 'A-F' 'a-f' <<<"$EVM_MAILBOX")" --arg topic "$(cast keccak 'DispatchId(bytes32)')" \
        '(.data // .) | .logs[] | select((.address | ascii_downcase) == $mailbox and .topics[0] == $topic) | .topics[1]' <<<"$receipt"
}
FIRST_ID="$(transfer_in "$BOOTSTRAP_AMOUNT")"
[ -n "$FIRST_ID" ] || die "the first transferRemote dispatched nothing"
log "    first inbound message_id $FIRST_ID"

GENESIS="$(home_of 0)/config/genesis.json"
BRIDGE_PARAMS="$(jq '.app_state.hub.params.bridge' "$GENESIS")"
SIGNERS="[]"
for i in $(seq 0 $((NODES - 1))); do
    OPERATOR="$(noded keys show validator -a --keyring-backend "$KEYRING" --home "$(home_of "$i")")"
    # The storage location must be exactly what the TrueOpen-origin agent would
    # announce, because TrueOpen accepts no MsgAnnounceValidator.
    ROW="$(noded bridge signer-pop "$OPERATOR" --chain-id "$CHAIN_ID" --key-file "$(signer_key_file "$i")" \
        --storage-location "file://$(checkpoints trueopen "$i")" | jq .genesis_signer)"
    SIGNERS="$(jq --argjson row "$ROW" '. + [$row]' <<<"$SIGNERS")"
done
codehash() { cast keccak "$(evm code "$1")"; }
DEPLOY_BLOCK="$(evm block-number)"
jq -n \
    --argjson local_domain "$LOCAL_DOMAIN" --argjson origin_domain "$ANVIL_DOMAIN" \
    --arg token "$EVM_USDC" --arg router "$EVM_ROUTER" --arg mailbox "$EVM_MAILBOX" --arg ism "$EVM_ISM" \
    --argjson params "$BRIDGE_PARAMS" --argjson signers "$SIGNERS" \
    --arg message_id "$FIRST_ID" --arg relayer "$RELAYER" --arg amount "$BOOTSTRAP_AMOUNT" \
    --argjson max_gas "$(jq -r .bridge_bootstrap_max_gas <<<"$BRIDGE_PARAMS")" \
    --arg owner "$DEPLOYER" --arg mailbox_code "$(codehash "$EVM_MAILBOX")" \
    --arg router_code "$(codehash "$EVM_ROUTER")" --arg ism_code "$(codehash "$EVM_ISM")" \
    --argjson block "$DEPLOY_BLOCK" --arg block_hash "$(evm block "$DEPLOY_BLOCK" --field hash)" '{
  version: 1,
  hyperlane_local_domain: $local_domain,
  origin: {eip155_chain_id: $origin_domain, domain: $origin_domain, token_address: $token,
           warp_router_address: $router, mailbox_address: $mailbox, ism_address: $ism, decimals: 6},
  remote_router_gas: "200000",
  limits: {inbound_limit_per_epoch: $params.initial_inbound_limit_per_epoch.atomic_units,
           outbound_limit_per_epoch: $params.initial_outbound_limit_per_epoch.atomic_units},
  signers: $signers,
  bootstrap: {message_id: $message_id, recipient: $relayer, amount: $amount,
              fee_payer: $relayer, max_gas: $max_gas},
  manifest: {evm_owner_or_proxy_admin: $owner,
             finality_source: "BRIDGE_ORIGIN_FINALITY_SOURCE_V1_FINALIZED_RPC",
             relayers: [$relayer],
             evm_mailbox_code_hash: $mailbox_code, evm_warp_router_code_hash: $router_code,
             evm_ism_code_hash: $ism_code,
             evm_deployment_tx_hash: $block_hash, evm_deployment_block_number: $block,
             evm_deployment_block_hash: $block_hash,
             evm_ingress_pause_controller: $owner, evm_ingress_pause_controller_code_hash: $router_code}
}' > "$WORK_DIR/bridge.json"
noded genesis apply-bridge "$WORK_DIR/bridge.json" --home "$(home_of 0)" > "$WORK_DIR/bridge-report.json"
noded genesis validate --home "$(home_of 0)" >/dev/null

# ---------------------------------------------------------------------------
log "7/9 start TrueOpen"
PEERS=""
for i in $(seq 0 $((NODES - 1))); do
    H="$(home_of "$i")"
    [ "$i" != 0 ] && cp "$GENESIS" "$H/config/genesis.json"
    PEERS="${PEERS:+$PEERS,}$(noded comet show-node-id --home "$H")@127.0.0.1:$(port "$i" 0)"
    sed -i.bak -e 's/^addr_book_strict = .*/addr_book_strict = false/' \
        -e 's/^allow_duplicate_ip = .*/allow_duplicate_ip = true/' \
        -e 's/^pprof_laddr = .*/pprof_laddr = ""/' \
        -e 's/^timeout_commit = .*/timeout_commit = "1s"/' "$H/config/config.toml"
done
for i in $(seq 0 $((NODES - 1))); do
    background "node-$i" "$NODED" start --home "$(home_of "$i")" \
        --p2p.laddr "tcp://127.0.0.1:$(port "$i" 0)" --p2p.persistent_peers "$PEERS" \
        --rpc.laddr "$(rpc_of "$i")" --grpc.address "127.0.0.1:$(port "$i" 2)" \
        --api.enable=false --minimum-gas-prices "${GAS_PRICE}uusdc"
done
trueopen_height() { curl -s "http://127.0.0.1:$(port 0 1)/status" | jq -er '.result.sync_info.latest_block_height | tonumber > 2'; }
wait_for 60 "TrueOpen blocks" trueopen_height

# ---------------------------------------------------------------------------
log "8/9 agent config, signer agents, relayer"
(cd "$WORK_DIR" && "$HYPERLANE" registry agent-config -r ./registry --chains "$ANVIL_CHAIN" \
    --out "$WORK_DIR/anvil-agent-config.json" < /dev/null) > "$WORK_DIR/logs/agent-config.log" 2>&1 \
    || die "agent-config failed; see logs/agent-config.log"
LOCAL_ISM="$(jq -r .local_ism_id <<<"$IDS")"
DEFAULT_HOOK="$(jq -r .default_hook_id <<<"$IDS")"
MERKLE_HOOK="$(jq -r .merkle_tree_hook_id <<<"$IDS")"
jq --arg chain_id "$CHAIN_ID" --argjson domain "$LOCAL_DOMAIN" \
    --arg rpc "http://127.0.0.1:$(port 0 1)" --arg grpc "http://127.0.0.1:$(port 0 2)" \
    --arg mailbox "$MAILBOX" --arg ism "$LOCAL_ISM" --arg merkle "$MERKLE_HOOK" --arg igp "$DEFAULT_HOOK" '
  .chains.trueopen = {
    name: "trueopen", domainId: $domain, chainId: $chain_id, protocol: "cosmosnative",
    rpcUrls: [{http: $rpc}], grpcUrls: [{http: $grpc}],
    bech32Prefix: "trueopen", canonicalAsset: "uusdc", contractAddressBytes: 32,
    gasPrice: {denom: "uusdc", amount: "0"},
    nativeToken: {name: "USDC", symbol: "USDC", denom: "uusdc", decimals: 6},
    ethSecp256k1PubKeyTypeUrl: "/cosmos.evm.crypto.v1.ethsecp256k1.PubKey",
    mailbox: $mailbox, merkleTreeHook: $merkle, validatorAnnounce: $mailbox,
    interchainSecurityModule: $ism, interchainGasPaymaster: $igp,
    blocks: {confirmations: 1, reorgPeriod: 1, estimateBlockTime: 1},
    index: {from: 1, chunk: 10}
  }' "$WORK_DIR/anvil-agent-config.json" > "$WORK_DIR/agent-config.json"

METRICS="$METRICS_BASE"
for origin in "$ANVIL_CHAIN" trueopen; do
    for i in $(seq 0 $((NODES - 1))); do
        KEY="$(tr -d '\n' < "$(signer_key_file "$i")")"
        METRICS=$((METRICS + 1))
        background "validator-$origin-$i" env CONFIG_FILES="$WORK_DIR/agent-config.json" \
            HYP_ORIGINCHAINNAME="$origin" HYP_VALIDATOR_TYPE=hexKey HYP_VALIDATOR_KEY="$KEY" \
            HYP_CHECKPOINTSYNCER_TYPE=localStorage HYP_CHECKPOINTSYNCER_PATH="$(checkpoints "$origin" "$i")" \
            HYP_CHAINS_TEST4_SIGNER_KEY="$KEY" HYP_DB="$WORK_DIR/db/validator-$origin-$i" \
            HYP_METRICSPORT="$METRICS" HYP_LOG_FORMAT=pretty \
            "$AGENT_BIN_DIR/validator"
    done
done

# The relayer caches a validator's announced storage locations, including an
# empty answer, so it must not start before the EVM-side agents have
# announced. TrueOpen-side locations are already in genesis.
EVM_VALIDATOR_ANNOUNCE="$(addr_of validatorAnnounce)"
all_announced() {
    [ "$(evm call "$EVM_VALIDATOR_ANNOUNCE" 'getAnnouncedValidators()(address[])' | tr ',' '\n' | grep -c 0x)" -ge "$NODES" ]
}
wait_for 120 "the EVM-side signer agents to announce" all_announced

start_relayer() {   # gas price on TrueOpen
    METRICS=$((METRICS + 1))
    background relayer env CONFIG_FILES="$WORK_DIR/agent-config.json" \
        HYP_RELAYCHAINS="$ANVIL_CHAIN,trueopen" HYP_ALLOWLOCALCHECKPOINTSYNCERS=true \
        HYP_GASPAYMENTENFORCEMENT='[{"type":"none"}]' HYP_DB="$WORK_DIR/db/relayer" \
        HYP_CHAINS_TEST4_SIGNER_KEY="$EVM_RELAYER_KEY" \
        HYP_CHAINS_TRUEOPEN_SIGNER_TYPE=cosmosKey HYP_CHAINS_TRUEOPEN_SIGNER_KEY="$TRUEOPEN_RELAYER_KEY" \
        HYP_CHAINS_TRUEOPEN_SIGNER_PREFIX=trueopen HYP_CHAINS_TRUEOPEN_SIGNER_ACCOUNTADDRESSTYPE=Ethereum \
        HYP_CHAINS_TRUEOPEN_GASPRICE_AMOUNT="$1" \
        HYP_METRICSPORT="$METRICS" HYP_LOG_FORMAT=pretty \
        "$AGENT_BIN_DIR/relayer"
}
# The first delivery is the genesis-bound zero-fee bootstrap: nobody holds
# uusdc yet, so the relayer starts with a zero gas price.
start_relayer 0

# ---------------------------------------------------------------------------
log "9/9 drill"
uusdc() { q0 bank balance "$RELAYER" uusdc | jq -r .balance.amount; }
status() { q0 hub bridge-status | jq .status; }
bootstrap_consumed() { status | jq -e '.bootstrap_mode == "BRIDGE_BOOTSTRAP_MODE_V1_CONSUMED"'; }
wait_for 180 "the relayer to deliver the bootstrap inbound" bootstrap_consumed
[ "$(uusdc)" = "$BOOTSTRAP_AMOUNT" ] || die "relayer holds $(uusdc) uusdc, want $BOOTSTRAP_AMOUNT"
log "    bootstrap inbound delivered by the relayer at zero fee: $BOOTSTRAP_AMOUNT uusdc, CONSUMED"

kill "$(cat "$WORK_DIR/pids/relayer.pid")"; sleep 2
start_relayer "$GAS_PRICE"
log "    relayer restarted with gas price ${GAS_PRICE}uusdc"

BEFORE="$(uusdc)"
SECOND_ID="$(transfer_in "$INBOUND_AMOUNT")"
log "    inbound $INBOUND_AMOUNT dispatched on anvil: $SECOND_ID"
inbound_arrived() { [ "$(uusdc)" -gt "$BEFORE" ]; }
wait_for 180 "the ordinary inbound" inbound_arrived
log "    relayer uusdc $BEFORE -> $(uusdc) (amount minus the fee it paid)"

USER_BYTES32="0x000000000000000000000000$(tr 'A-F' 'a-f' <<<"${USER#0x}")"
EVM_BEFORE="$(evm call "$EVM_USDC" 'balanceOf(address)(uint256)' "$USER" | awk '{print $1}')"
OUT="$(n0 tx warp transfer "$WARP_TOKEN" "$ANVIL_DOMAIN" "$USER_BYTES32" "$OUTBOUND_AMOUNT" \
    --from relayer --chain-id "$CHAIN_ID" --node "$(rpc_of 0)" --gas 1000000 --fees 200000uusdc \
    --max-hyperlane-fee 0uusdc -y -o json)"
[ "$(jq -r .code <<<"$OUT")" = 0 ] || die "outbound refused: $(jq -r .raw_log <<<"$OUT")"
log "    outbound $OUTBOUND_AMOUNT submitted on TrueOpen: $(jq -r .txhash <<<"$OUT")"
outbound_arrived() {
    [ "$(evm call "$EVM_USDC" 'balanceOf(address)(uint256)' "$USER" | awk '{print $1}')" -eq $((EVM_BEFORE + OUTBOUND_AMOUNT)) ]
}
wait_for 180 "the relayer to deliver the outbound to anvil" outbound_arrived
log "    anvil USDC of $USER: $EVM_BEFORE -> $((EVM_BEFORE + OUTBOUND_AMOUNT))"

status | jq '{lifecycle, frozen, bootstrap_mode, cumulative_bridge_minted, cumulative_bridge_burned, current_bank_supply}'
log "router collateral on anvil: $(evm call "$EVM_USDC" 'balanceOf(address)(uint256)' "$EVM_ROUTER" | awk '{print $1}')"
log "drill passed. everything keeps running; stop with: $0 stop"
