#!/usr/bin/env bash
# Run xdpos-beacon + dora against an XDPoS devnet.
#   RPC=http://127.0.0.1:38101,http://127.0.0.1:38102 ./xdpos/run-devnet.sh
#   REPLAY_FROM=27500 RPC=http://127.0.0.1:38201 ./xdpos/run-devnet.sh   # replay a stopped net
# Env: RPC, GENESIS, DORA (dora-explorer binary), WORKDIR, PORT, REPLAY_FROM
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT=$PWD
RPC=${RPC:-http://127.0.0.1:38101,http://127.0.0.1:38102}
WORKDIR=${WORKDIR:-$HOME/xdpos-run}
PORT=${PORT:-8090}
DORA=${DORA:-$ROOT/bin/dora-explorer}
mkdir -p "$WORKDIR"

go build -o "$WORKDIR/xdpos-beacon" ./cmd/xdpos-beacon
args=(--rpc "$RPC" --listen 127.0.0.1:5052 --datadir "$WORKDIR/data")
[ -n "${GENESIS:-}" ] && args+=(--genesis "$GENESIS")
[ -n "${REPLAY_FROM:-}" ] && args+=(--replay-from "$REPLAY_FROM")
"$WORKDIR/xdpos-beacon" "${args[@]}" > "$WORKDIR/xdpos-beacon.log" 2>&1 &
echo "xdpos-beacon pid $! (log $WORKDIR/xdpos-beacon.log)"
for _ in $(seq 1 120); do curl -sf http://127.0.0.1:5052/eth/v1/node/syncing >/dev/null && break; sleep 1; done

EL=${RPC%%,*}
sed -e "s#xdpos/config/validator-names.yaml#$ROOT/xdpos/config/validator-names.yaml#" \
    -e "s#http://127.0.0.1:38102#$EL#g" \
    -e "s#\./xdpos-dora.sqlite#$WORKDIR/xdpos-dora.sqlite#" \
    -e "s#port: \"8090\"#port: \"$PORT\"#" \
    xdpos/config/dora-xdpos.config.yml > "$WORKDIR/dora.yml"
exec "$DORA" -config "$WORKDIR/dora.yml"
