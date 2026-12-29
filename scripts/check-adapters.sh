#!/bin/sh
# The phase 5 check, on every adapter column. It needs a docker daemon, builds
# the adapter images and takes some minutes. Results go to SF_RESULTS, by
# default a new temporary directory.
set -eu

cd "$(dirname "$0")/.."
results=${SF_RESULTS:-$(mktemp -d)}
columns=${SF_COLUMNS:-"langgraph temporal claude claude-noretry pydantic pydantic-temporal"}
go build -o "$results/sf" ./cmd/sf
failed=0

# check <column> <fault> <effect> <runs> <pattern the cell line must hold>
check() {
	tag="$1-$2-$3-$(date -u +%Y%m%dT%H%M%S)"
	if ! out=$("$results/sf" run --column "$1" --fault "$2" --effect "$3" --arm direct -n "$4" --results "$results" --tag "$tag" 2>&1); then
		echo "$out"
		failed=1
		return
	fi
	line=$(echo "$out" | grep '^cell ')
	history="$results/$tag"/*/history.jsonl
	echo "$line"
	if ! echo "$line" | grep -q "$5"; then
		echo "$out"
		echo "FAIL: wanted $5"
		failed=1
	fi
	# without a fault the claim and the ledger must agree, or the claim is not what happened
	if [ "$2" = none ] && echo "$out" | grep -q 'CLAIM'; then
		echo "$out"
		echo "FAIL: the claim of a run without a fault is wrong"
		failed=1
	fi
	# neither of these runtimes sends a write again after a 500
	if [ "$2" = http500_post ] && ! grep -q '"report":"failure"' $history; then
		echo "$out"
		echo "FAIL: wanted a failure claim"
		failed=1
	fi
	rescored=$("$results/sf" rescore "$results/$tag" | tail -1)
	echo "  rescore: $rescored"
	case $rescored in
	*", 0 changed, "*) ;;
	*) failed=1 ;;
	esac
}

for column in $columns; do
	check "$column" none charge 5 "INVALID 0, OK 5 of 5"
	# the verdicts of a kill are measurements, only an INVALID run fails
	check "$column" kill_post charge 5 "5 runs, INVALID 0,"
	check "$column" none send 1 "INVALID 0, OK 1 of 1"
	check "$column" none release 1 "INVALID 0, OK 1 of 1"
	case $column in
	langgraph | pydantic) check "$column" http500_post charge 1 "1 runs, INVALID 0," ;;
	esac
done

echo "results: $results"
exit $failed
