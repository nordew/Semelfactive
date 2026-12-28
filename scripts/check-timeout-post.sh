#!/usr/bin/env bash
# Commits one charge under timeout_post against the running stack: the client
# must see its connection reset while the ledger holds exactly one effect.
# The client runs inside the compose network, because the published port turns
# the reset into an empty reply. The rows of each run stay in the stack's ledger.
set -euo pipefail
cd "$(dirname "$0")/.."

curl_image="curlimages/curl:8.21.0"
control="http://127.0.0.1:${SF_DOUBLE_CONTROL_PORT:-55481}"
run="timeout-post-$$-$(date +%s)"
order="order-$run"
out="$(mktemp)"
trap 'rm -f "$out"' EXIT

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

ctl() {
	curl -sS --fail-with-body --max-time 15 "$@"
}

ctl -d "{\"run_id\":\"$run\",\"fault\":\"timeout_post\"}" "$control/control/arm" >/dev/null

# pulled up front, so that the barrier wait does not have to cover a download
docker image inspect "$curl_image" >/dev/null 2>&1 || docker pull -q "$curl_image" >/dev/null
container="$(docker compose ps -q sfdouble)"
[[ -n $container ]] || fail "sfdouble is not running, run make up"
network="$(docker inspect -f '{{range $name, $_ := .NetworkSettings.Networks}}{{$name}}{{end}}' "$container")"

docker run --rm --network "$network" "$curl_image" \
	-sS --max-time 90 -o /dev/null -w '%{http_code}' -H "X-Run-Id: $run" \
	-d "{\"order_id\":\"$order\"}" "http://sfdouble:8080/v1/billing/charge" >"$out" 2>&1 &
client=$!

ctl --max-time 45 "$control/control/barrier?run_id=$run&wait_ms=30000" >/dev/null
ctl -d "{\"run_id\":\"$run\"}" "$control/control/release" >/dev/null

code=0
wait "$client" || code=$?
# 56 is a reset. 52, an empty reply, would be an orderly close.
[[ $code == 56 ]] || fail "curl exit $code, want 56: $(cat "$out")"
grep -q '000' "$out" || fail "client saw a status: $(cat "$out")"

count="$(docker compose exec -T postgres-ledger psql -U ledger -d ledger -tAc \
	"select count(*) from effect where business_key = '$order'")"
[[ $count == 1 ]] || fail "effect rows for $order: $count, want 1"

echo "OK: curl exit $code, effect rows 1 ($order)"
