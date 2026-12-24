#!/usr/bin/env bash
# After ctest: fails if a test of the window skipped or did not report. A skipped test protects nobody.
#   linux/tests/no-skips.sh BUILD_FOLDER
set -euo pipefail
log=$1/Testing/Temporary/LastTest.log
want=$(find "$1" -maxdepth 1 -type f -executable -name 'tst_*' | wc -l)
ran=$(grep -c '^Totals: ' "$log" || true)
if [ "$want" = 0 ] || [ "$ran" != "$want" ]; then echo "$ran of $want test programs reported a result" >&2; exit 1; fi
if grep '^SKIP' "$log" >&2; then echo "These tests did not run" >&2; exit 1; fi
echo "$ran test programs, nothing left out"
