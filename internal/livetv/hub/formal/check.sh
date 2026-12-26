#!/usr/bin/env bash
# Checks one of the models here with TLC: every configuration in its check.conf
# has to pass, or to violate the invariant named there.
#
#   TLA2TOOLS=/path/to/tla2tools.jar ./check.sh live-hub-slots
#
# TLC 1.7.4 is what the models were last checked with:
# https://github.com/tlaplus/tlaplus/releases/tag/v1.7.4
set -euo pipefail

: "${TLA2TOOLS:?names no tla2tools.jar}"
cd "$(dirname "$0")/${1:?names no model}"
covers='' pass='' fail=''
# shellcheck source=/dev/null
source ./check.conf
: "$covers"

states=$(mktemp -d)
trap 'rm -rf "$states"' EXIT

# tlc writes what TLC says of a configuration to $states/out. It exits with an
# error for one that does not pass, as those in $fail must not. The bounds end
# every run somewhere, which is no deadlock.
tlc() {
	java -XX:+UseParallelGC -cp "$TLA2TOOLS" tlc2.TLC -deadlock -workers auto -metadir "$states/run" -config "$1" MC.tla >"$states/out" 2>&1 || true
}

bad=0
report() {
	echo "$1  $2"
	if [ "$1" != ok ]; then
		tail -n 40 "$states/out"
		bad=1
	fi
}

for item in $pass; do
	config=${item%:*} least=${item##*:}
	tlc "$config"
	found=$(sed -n 's/.* \([0-9][0-9]*\) distinct states found, 0 states left.*/\1/p' "$states/out" | tail -n 1)
	if grep -q 'No error has been found' "$states/out" && [ "${found:-0}" -ge "$least" ]; then
		report ok "$config passes, ${found} states"
	else
		report FAILED "$config has to pass with at least $least states, found ${found:-none}"
	fi
done
for item in $fail; do
	config=${item%:*} invariant=${item##*:}
	tlc "$config"
	if grep -q "Invariant $invariant is violated" "$states/out"; then
		report ok "$config violates $invariant"
	else
		report FAILED "$config has to violate $invariant"
	fi
done
exit "$bad"
