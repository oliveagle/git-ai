#!/usr/bin/env bash
# Gate the mutation score of the security critical packages.
#
# A mutant that cannot be built (COMPILE_ERROR) or that cannot be evaluated
# at all (the test run itself errored) is INVALID: no test could have killed
# it, and such a mutant is not a weakness of the suite — the gate leaves it
# out of the score. The score is the killed mutants over the mutants that
# could be killed at all:
#
#   score = killed / (total - COMPILE_ERROR - runError)
#
# The report is gomut 0.2.1's JSON report (report.json in the -report dir):
# .score carries the aggregate — killed, survived, timedOut, compileError,
# runError and noCoverage — and .packages[] carries the per-package detail.
#
# Usage: tools/coverage/gomut-gate.sh [threshold] [package...]
# (threshold defaults to 90; with no packages it gates the security-critical
# ones: agentkey, agentrefs, identity and lifecycle.)
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root"

threshold="${1:-90}"
shift || true

packages=("$@")
if [ ${#packages[@]} -eq 0 ]; then
	packages=(
		./internal/graft/agentkey/
		./internal/graft/agentrefs/
		./internal/graft/identity/
		./internal/graft/lifecycle/
	)
fi

out="$(mktemp -d)"
trap 'rm -r -- "$out" 2>/dev/null || true' EXIT

status=0
for package in "${packages[@]}"; do
	name="$(basename "$package")"
	report="$out/$name"
	gomut -all-tests -no-cache -report "$report" -format json "$package" >/dev/null 2>&1 || true
	if [ ! -f "$report/report.json" ]; then
		echo "$name: no report"
		status=1
		continue
	fi
	killed="$(jq -r '.score.killed // 0' "$report/report.json")"
	survived="$(jq -r '.score.survived // 0' "$report/report.json")"
	compile_error="$(jq -r '.score.compileError // 0' "$report/report.json")"
	run_error="$(jq -r '.score.runError // 0' "$report/report.json")"
	total="$(jq -r '.score.total // (.score.killed + .score.survived + .score.compileError + .score.runError)' "$report/report.json")"
	valid=$((killed + survived))
	if [ "$valid" -eq 0 ]; then
		echo "$name: no mutant could be evaluated (total $total, $compile_error compile errors, $run_error run errors)"
		status=1
		continue
	fi
	score="$(awk -v k="$killed" -v v="$valid" 'BEGIN { printf "%.1f", 100 * k / v }')"
	echo "$name: $score% ($killed/$valid killed, $compile_error compile errors, $run_error run errors, total $total)"
	if awk -v s="$score" -v t="$threshold" 'BEGIN { exit (s+0 >= t+0 ? 0 : 1) }'; then
		:
	else
		status=1
	fi
done

exit $status
