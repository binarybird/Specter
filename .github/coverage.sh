#!/bin/sh
# Fails if the tests cover less than a share of the statements.
# Usage: coverage.sh PROFILE PERCENT
set -eu
own=$(mktemp)
trap 'rm -f "$own"' EXIT
# Packages that only help tests do not count.
grep -v -e /internal/testmcp -e /internal/apitest -e /internal/db/dbtest "$1" > "$own"
total=$(go tool cover -func="$own" | awk '$1 == "total:" { sub("%", "", $3); print $3 }')
echo "The tests cover $total% of the statements. At least $2% is needed."
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  echo "**Test coverage: $total%** (at least $2% is needed)" >> "$GITHUB_STEP_SUMMARY"
fi
awk -v total="$total" -v least="$2" 'BEGIN { exit !(total != "" && total + 0 >= least + 0) }'
