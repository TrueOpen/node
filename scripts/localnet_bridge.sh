#!/usr/bin/env bash
#
# localnet_bridge.sh — a four-validator TrueOpen network on one machine with
# the canonical USDC bridge open at genesis, plus a drill that moves real
# bridge transactions through the noded CLI.
#
# No EVM is involved. Each validator makes its bridge signer key and PoP with
# `noded bridge signer-keygen` / `signer-pop`, as on a real network; then
# scripts/bridgedrill plays the origin chain and the signer agents, building
# inbound messages with MessageId multisig metadata from those keys, which
# the local ISM cannot tell apart from a relayed Sepolia message. The origin
# addresses below are placeholders.
#
#   init x4 -> validator keys x4 + relayer -> gentx x4 -> collect-gentxs
#   -> bridge signer keys + PoPs x4 -> first inbound (bound in genesis) -> apply-bridge
#   -> copy genesis -> start x4 -> drill
#
# The drill, all through `noded tx`:
#   1. the genesis-bound first inbound, zero fee        (ARMED -> CONSUMED)
#   2. an ordinary inbound paying its fee in uusdc
#   3. an outbound `noded tx warp transfer` to an EVM address
#
# Usage:
#   scripts/localnet_bridge.sh                  # set up, start, drill, leave running
#   RESET=1 scripts/localnet_bridge.sh          # wipe WORK_DIR first
#   START=0 scripts/localnet_bridge.sh          # set up only
#   DRILL=0 scripts/localnet_bridge.sh          # set up and start, no drill
#   scripts/localnet_bridge.sh stop             # stop the nodes
#
# Overrides (env vars):
#   CHAIN_ID=trueopen-bridge-local-1
#   WORK_DIR=$REPO_ROOT/build/bridge-localnet
#   LOCAL_DOMAIN=4242            ORIGIN_DOMAIN=11155111
#   BOOTSTRAP_AMOUNT=25000000    FEE=200000uusdc
#   PORT_BASE=36600              # node i uses PORT_BASE+10*i .. +9
#
# Every key here is a throwaway local key, and the drill reads the bridge
# signer key files directly. Nothing produced by this script may be used on a
# shared network.

if [ -z "${BASH_VERSION:-}" ]; then
    exec bash "$0" "$@"
fi

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

CHAIN_ID="${CHAIN_ID:-trueopen-bridge-local-1}"
WORK_DIR="${WORK_DIR:-$REPO_ROOT/build/bridge-localnet}"
NODES=4
KEYRING=test
LOCAL_DOMAIN="${LOCAL_DOMAIN:-4242}"
ORIGIN_DOMAIN="${ORIGIN_DOMAIN:-11155111}"
BOOTSTRAP_AMOUNT="${BOOTSTRAP_AMOUNT:-25000000}"
FEE="${FEE:-200000uusdc}"
PORT_BASE="${PORT_BASE:-36600}"
RESET="${RESET:-0}"
START="${START:-1}"
DRILL="${DRILL:-1}"

# Placeholder origin deployment. Only the router is part of what the ISM and
# the route guard check; the rest is committed in the route and manifest.
ORIGIN_TOKEN=0x1c7d4b196cb0c7b01d743fbc6116a902379c7238
ORIGIN_ROUTER=0xa2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2a2
ORIGIN_MAILBOX=0xa3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3a3
ORIGIN_ISM=0xa4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4a4
EVM_RECIPIENT=0x5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e

NODED="$WORK_DIR/bin/noded"
DRILLER="$WORK_DIR/bin/bridgedrill"

log()  { printf '\033[1;34m[bridge-localnet]\033[0m %s\n' "$*"; }
die()  { printf '\033[1;31m[bridge-localnet]\033[0m %s\n' "$*" >&2; exit 1; }

home_of() { echo "$WORK_DIR/node-$1"; }
port() { echo $((PORT_BASE + 10 * $1 + $2)); }   # 0 p2p, 1 rpc, 2 grpc
rpc_of() { echo "tcp://127.0.0.1:$(port "$1" 1)"; }
signer_key_file() { echo "$(home_of "$1")/config/bridge_signer.key"; }

noded() { "$NODED" "$@" 2> >(grep -v 'sonic' >&2); }
driller() { "$DRILLER" "$@" 2> >(grep -v 'sonic' >&2); }
n0() { noded "$@" --home "$(home_of 0)" --keyring-backend "$KEYRING"; }
q0() { noded query "$@" --home "$(home_of 0)" --node "$(rpc_of 0)" -o json; }

stop_nodes() {
    for pidfile in "$WORK_DIR"/node-*/noded.pid; do
        [ -f "$pidfile" ] || continue
        kill "$(cat "$pidfile")" 2>/dev/null || true
        rm -f "$pidfile"
    done
}

if [ "${1:-}" = "stop" ]; then
    stop_nodes
    log "stopped"
    exit 0
fi

command -v jq >/dev/null || die "jq is required"

sed_inplace() {
    if sed --version >/dev/null 2>&1; then sed -i "$@"; else sed -i '' "$@"; fi
}

# ---------------------------------------------------------------------------
if [ "$RESET" = "1" ]; then
    stop_nodes
    rm -rf "$WORK_DIR"
fi
[ -e "$WORK_DIR/node-0" ] && die "$WORK_DIR already exists; set RESET=1 to rebuild it"
mkdir -p "$WORK_DIR/bin"

log "build noded and bridgedrill"
(cd "$REPO_ROOT" && go build -o "$NODED" ./cmd/noded && go build -o "$DRILLER" ./scripts/bridgedrill) 2>&1 | grep -v sonic || true

log "1/6 init $NODES validators, gentx with ubond only"
COLLECTOR="$(home_of 0)"
for i in $(seq 0 $((NODES - 1))); do
    H="$(home_of "$i")"
    noded init "validator-$i" --chain-id "$CHAIN_ID" --home "$H" >/dev/null 2>&1
    noded keys add validator --keyring-backend "$KEYRING" --home "$H" >/dev/null 2>&1
    ADDR="$(noded keys show validator -a --keyring-backend "$KEYRING" --home "$H")"
    # A bridged network starts with zero uusdc, so validators hold ubond only.
    noded genesis add-genesis-account "$ADDR" 2000000000ubond --home "$COLLECTOR" >/dev/null
    if [ "$i" != 0 ]; then
        noded genesis add-genesis-account "$ADDR" 2000000000ubond --home "$H" >/dev/null
    fi
    noded genesis gentx validator 1000000000ubond --chain-id "$CHAIN_ID" \
        --keyring-backend "$KEYRING" --home "$H" >/dev/null 2>&1
    [ "$i" != 0 ] && cp "$H"/config/gentx/*.json "$COLLECTOR/config/gentx/"
done
# The relayer receives the first inbound and pays its own later fees. It needs
# an auth account before it holds anything, so it gets a token ubond balance.
n0 keys add relayer >/dev/null 2>&1
RELAYER="$(n0 keys show relayer -a)"
noded genesis add-genesis-account "$RELAYER" 1ubond --home "$COLLECTOR" >/dev/null
noded genesis collect-gentxs --home "$COLLECTOR" >/dev/null 2>&1

log "2/6 bridge signer keys and PoPs (bound to chain-id $CHAIN_ID)"
SIGNERS="[]"
for i in $(seq 0 $((NODES - 1))); do
    OPERATOR="$(noded keys show validator -a --keyring-backend "$KEYRING" --home "$(home_of "$i")")"
    noded bridge signer-keygen --key-file "$(signer_key_file "$i")" >/dev/null
    ROW="$(noded bridge signer-pop "$OPERATOR" --chain-id "$CHAIN_ID" --key-file "$(signer_key_file "$i")" \
        --storage-location "file://$WORK_DIR/checkpoints/signer-$i" | jq .genesis_signer)"
    SIGNERS="$(jq --argjson row "$ROW" '. + [$row]' <<<"$SIGNERS")"
done

log "3/6 build the first inbound and bind it in genesis"
IDS="$(noded genesis apply-bridge --print-ids)"
MAILBOX="$(jq -r .local_mailbox_id <<<"$IDS")"
WARP_TOKEN="$(jq -r .local_warp_token_id <<<"$IDS")"
# Three of the four signers sign each checkpoint, as a threshold of agents would.
SIGNER_KEYS="$(tr -d '\n' < "$(signer_key_file 0)"),$(tr -d '\n' < "$(signer_key_file 1)"),$(tr -d '\n' < "$(signer_key_file 2)")"
inbound() {   # nonce amount
    driller inbound --keys "$SIGNER_KEYS" --origin-domain "$ORIGIN_DOMAIN" \
        --origin-router "$ORIGIN_ROUTER" --local-domain "$LOCAL_DOMAIN" \
        --warp-token "$WARP_TOKEN" --recipient "$RELAYER" --amount "$2" --nonce "$1"
}
FIRST="$(inbound 0 "$BOOTSTRAP_AMOUNT")"
GENESIS="$COLLECTOR/config/genesis.json"
BRIDGE_PARAMS="$(jq '.app_state.hub.params.bridge' "$GENESIS")"
MAX_GAS="$(jq -r '.bridge_bootstrap_max_gas' <<<"$BRIDGE_PARAMS")"
hex32() { printf '0x'; for _ in $(seq 32); do printf '%s' "$1"; done; }

jq -n \
    --argjson local_domain "$LOCAL_DOMAIN" --argjson origin_domain "$ORIGIN_DOMAIN" \
    --arg token "$ORIGIN_TOKEN" --arg router "$ORIGIN_ROUTER" \
    --arg mailbox "$ORIGIN_MAILBOX" --arg ism "$ORIGIN_ISM" \
    --argjson params "$BRIDGE_PARAMS" --argjson signers "$SIGNERS" \
    --arg message_id "$(jq -r .message_id <<<"$FIRST")" --arg relayer "$RELAYER" \
    --arg amount "$BOOTSTRAP_AMOUNT" --argjson max_gas "$MAX_GAS" \
    --arg h1 "$(hex32 d1)" --arg h2 "$(hex32 d2)" --arg h3 "$(hex32 d3)" \
    --arg h4 "$(hex32 d4)" --arg h5 "$(hex32 d5)" --arg h6 "$(hex32 d6)" '{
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
  manifest: {evm_owner_or_proxy_admin: "0xc1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1",
             finality_source: "BRIDGE_ORIGIN_FINALITY_SOURCE_V1_FINALIZED_RPC",
             relayers: [$relayer],
             evm_mailbox_code_hash: $h1, evm_warp_router_code_hash: $h2, evm_ism_code_hash: $h3,
             evm_deployment_tx_hash: $h4, evm_deployment_block_number: 7000000,
             evm_deployment_block_hash: $h5,
             evm_ingress_pause_controller: "0xc2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2",
             evm_ingress_pause_controller_code_hash: $h6}
}' > "$WORK_DIR/bridge.json"

log "4/6 apply-bridge, validate, distribute genesis"
noded genesis apply-bridge "$WORK_DIR/bridge.json" --home "$COLLECTOR" > "$WORK_DIR/bridge-report.json"
noded genesis validate --home "$COLLECTOR" >/dev/null

PEERS=""
for i in $(seq 0 $((NODES - 1))); do
    H="$(home_of "$i")"
    [ "$i" != 0 ] && cp "$GENESIS" "$H/config/genesis.json"
    ID="$(noded comet show-node-id --home "$H")"
    PEERS="${PEERS:+$PEERS,}$ID@127.0.0.1:$(port "$i" 0)"
done

log "5/6 configure ports and peers"
for i in $(seq 0 $((NODES - 1))); do
    CFG="$(home_of "$i")/config/config.toml"
    sed_inplace -e 's/^addr_book_strict = .*/addr_book_strict = false/' \
        -e 's/^allow_duplicate_ip = .*/allow_duplicate_ip = true/' \
        -e 's/^pprof_laddr = .*/pprof_laddr = ""/' \
        -e 's/^timeout_commit = .*/timeout_commit = "1s"/' "$CFG"
done

[ "$START" = "1" ] || { log "set up in $WORK_DIR; START=0, not starting"; exit 0; }

log "6/6 start $NODES nodes (logs in $WORK_DIR/node-*/noded.log)"
for i in $(seq 0 $((NODES - 1))); do
    H="$(home_of "$i")"
    "$NODED" start --home "$H" \
        --p2p.laddr "tcp://127.0.0.1:$(port "$i" 0)" --p2p.persistent_peers "$PEERS" \
        --rpc.laddr "$(rpc_of "$i")" --grpc.address "127.0.0.1:$(port "$i" 2)" \
        --api.enable=false --minimum-gas-prices 0.01uusdc \
        > "$H/noded.log" 2>&1 &
    echo $! > "$H/noded.pid"
done

wait_height() {   # target
    for _ in $(seq 60); do
        HEIGHT="$(curl -s "http://127.0.0.1:$(port 0 1)/status" | jq -r '.result.sync_info.latest_block_height // 0' 2>/dev/null || echo 0)"
        [ "${HEIGHT:-0}" -ge "$1" ] && return 0
        sleep 1
    done
    die "chain did not reach height $1; see $WORK_DIR/node-0/noded.log"
}
wait_height 2
log "    producing blocks (height $HEIGHT)"

[ "$DRILL" = "1" ] || { log "running; DRILL=0. stop with: $0 stop"; exit 0; }

TXFLAGS=(--from relayer --chain-id "$CHAIN_ID" --node "$(rpc_of 0)" -y -o json)
submit() {   # tx args...; waits for inclusion and fails on a non-zero code
    local out hash code
    out="$(n0 tx "$@" "${TXFLAGS[@]}")"
    code="$(jq -r .code <<<"$out")"
    [ "$code" = 0 ] || die "CheckTx refused ($code): $(jq -r .raw_log <<<"$out")"
    hash="$(jq -r .txhash <<<"$out")"
    out="$(q0 wait-tx "$hash" --timeout 30s)"
    code="$(jq -r .code <<<"$out")"
    [ "$code" = 0 ] || die "tx $hash failed ($code): $(jq -r .raw_log <<<"$out")"
    echo "$out"
}
uusdc() { q0 bank balance "$RELAYER" uusdc | jq -r .balance.amount; }
status() { q0 hub bridge-status; }

log "drill 1: genesis-bound first inbound, zero fee"
submit hyperlane mailbox process "$MAILBOX" "$(jq -r .metadata <<<"$FIRST")" "$(jq -r .message <<<"$FIRST")" \
    --gas "$MAX_GAS" >/dev/null
[ "$(uusdc)" = "$BOOTSTRAP_AMOUNT" ] || die "relayer holds $(uusdc) uusdc, want $BOOTSTRAP_AMOUNT"
status | jq -e '.status.bootstrap_mode == "BRIDGE_BOOTSTRAP_MODE_V1_CONSUMED"' >/dev/null \
    || die "bootstrap is not CONSUMED: $(status | jq -c .status.bootstrap_mode)"
log "    minted $BOOTSTRAP_AMOUNT uusdc to $RELAYER; bootstrap CONSUMED"

log "drill 2: ordinary inbound, fee $FEE"
SECOND="$(inbound 1 10000000)"
BEFORE="$(uusdc)"
submit hyperlane mailbox process "$MAILBOX" "$(jq -r .metadata <<<"$SECOND")" "$(jq -r .message <<<"$SECOND")" \
    --gas 1000000 --fees "$FEE" >/dev/null
log "    relayer uusdc $BEFORE -> $(uusdc)"

log "drill 3: outbound 4000000 uusdc to $EVM_RECIPIENT"
RECIPIENT32="0x000000000000000000000000${EVM_RECIPIENT#0x}"
OUT="$(submit warp transfer "$WARP_TOKEN" "$ORIGIN_DOMAIN" "$RECIPIENT32" 4000000 \
    --gas 1000000 --fees "$FEE" --max-hyperlane-fee 0uusdc)"
MESSAGE_ID="$(jq -r '.events[] | select(.type == "hub.v1.EventBridgeOutboundDispatched")
    | .attributes[] | select(.key == "message_id") | .value' <<<"$OUT")"
[ -n "$MESSAGE_ID" ] || die "outbound emitted no EventBridgeOutboundDispatched"
# Typed-event bytes are base64 JSON; show the id as the 0x hex relayers use.
MESSAGE_ID="0x$(jq -r . <<<"$MESSAGE_ID" | base64 -d | od -An -tx1 | tr -d ' \n')"
log "    outbound message_id $MESSAGE_ID"

status | jq '.status | {lifecycle, frozen, bootstrap_mode, cumulative_bridge_minted, cumulative_bridge_burned, current_bank_supply}'
log "drill passed. nodes keep running; stop with: $0 stop"
