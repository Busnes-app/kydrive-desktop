#!/usr/bin/env bash
# After ctest: fails if a test of the window skipped, did not report or was not built. A skipped test protects nobody.
#   linux/tests/no-skips.sh BUILD_FOLDER
set -euo pipefail
log=$1/Testing/Temporary/LastTest.log
# Asked of the sources, so that one that is no longer built is missed too.
want=$(find "$(dirname "$0")" -maxdepth 1 -name 'tst_*.cpp' | wc -l)
ran=$(grep -c '^Totals: ' "$log" || true)
if [ "$want" = 0 ] || [ "$ran" != "$want" ]; then echo "$ran of $want test programs reported a result" >&2; exit 1; fi
if grep '^SKIP' "$log" >&2; then echo "These tests did not run" >&2; exit 1; fi
echo "$ran test programs, nothing left out"
