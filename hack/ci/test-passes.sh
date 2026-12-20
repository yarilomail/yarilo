#!/usr/bin/env bash
# Splits the gate's tests into a plain pass and a race pass, so that no
# package runs twice and none is left out.
#
# Both lists live in the gate's Test job, once:
#   RACE_PACKAGES     package patterns tested under the race detector only.
#   PLAIN_ONLY_TESTS  "<package>:<Test>" entries in those packages that cannot
#                     run under the detector and get a plain call of their own.
#
#   test-passes.sh plan DIR
#       Writes DIR/plain.pkgs and DIR/race.pkgs and fails unless the two
#       together are exactly `go list ./...`.
#   test-passes.sh plain-only DIR RACE_LOG
#       Runs, without the detector, every test of the race packages that the
#       race pass did not run: those it skipped (RACE_LOG is its -v output)
#       and those in files the race build leaves out. Fails when one of them
#       ran here but is not in PLAIN_ONLY_TESTS, or when an entry of
#       PLAIN_ONLY_TESTS did not run.
set -euo pipefail

module_prefix() { go list -m; }

plan() {
	local dir="$1" all race plain
	[ -n "${RACE_PACKAGES:-}" ] || { echo "RACE_PACKAGES is empty" >&2; exit 1; }
	mkdir -p "${dir}"
	all="${dir}/all.pkgs"; race="${dir}/race.pkgs"; plain="${dir}/plain.pkgs"
	go list ./... | LC_ALL=C sort -u > "${all}"
	# shellcheck disable=SC2086 # the patterns are a word list
	go list ${RACE_PACKAGES} | LC_ALL=C sort -u > "${race}"
	LC_ALL=C comm -23 "${all}" "${race}" > "${plain}"

	local outside
	outside=$(LC_ALL=C comm -13 "${all}" "${race}")
	if [ -n "${outside}" ]; then
		echo "race packages outside the tree:" >&2; echo "${outside}" >&2; exit 1
	fi
	local n_all n_race n_plain
	n_all=$(($(wc -l < "${all}"))); n_race=$(($(wc -l < "${race}"))); n_plain=$(($(wc -l < "${plain}")))
	echo "packages: ${n_plain} plain + ${n_race} race = $((n_plain + n_race)); go list ./...: ${n_all}"
	if [ $((n_plain + n_race)) -ne "${n_all}" ]; then
		echo "the two passes do not cover the tree" >&2; exit 1
	fi
}

# Top-level tests the race pass reported as skipped, as "<package>:<Test>".
race_skips() {
	awk -v pfx="$(module_prefix)/" '
		/^--- SKIP: / { pend[++n] = $3; next }
		/^(ok|FAIL|---)[ \t]/ && index($2, pfx) == 1 {
			p = substr($2, length(pfx) + 1)
			for (i = 1; i <= n; i++) print p ":" pend[i]
			n = 0
		}' "$1"
}

# Tests in the race packages' files that the race build leaves out.
not_under_race() {
	local race="$1" pfx p f
	pfx="$(module_prefix)/"
	while IFS= read -r p; do
		comm -23 \
			<(go list -f '{{range .TestGoFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}{{range .XTestGoFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}' "${p}" | LC_ALL=C sort) \
			<(go list -tags race -f '{{range .TestGoFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}{{range .XTestGoFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}' "${p}" | LC_ALL=C sort) |
			while IFS= read -r f; do
				[ -n "${f}" ] || continue
				sed -nE 's/^func (Test[A-Za-z0-9_]*)\(.*/\1/p' "${f}" | sed "s|^|${p#"${pfx}"}:|"
			done
	done < "${race}"
}

plain_only() {
	local dir="$1" race_log="$2" want cand
	want="${dir}/plain-only.want"; cand="${dir}/plain-only.cand"
	printf '%s\n' ${PLAIN_ONLY_TESTS:-} | grep -v '^$' | LC_ALL=C sort -u > "${want}" || true
	{ cat "${want}"; race_skips "${race_log}"; not_under_race "${dir}/race.pkgs"; } | LC_ALL=C sort -u > "${cand}"
	[ -s "${cand}" ] || { echo "nothing to run without the detector"; return 0; }

	local pkgs names out pfx
	pfx="$(module_prefix)/"
	pkgs=$(cut -d: -f1 "${cand}" | LC_ALL=C sort -u | sed "s|^|./|")
	names=$(cut -d: -f2 "${cand}" | LC_ALL=C sort -u | paste -sd'|' -)
	out="${dir}/plain-only.log"
	echo "without the detector: $(($(wc -l < "${cand}"))) tests in $(($(echo "${pkgs}" | wc -l))) packages"
	local rc=0
	# shellcheck disable=SC2086 # a word list of packages
	go test -v -run "^(${names})\$" ${pkgs} > "${out}" 2>&1 || rc=$?
	cat "${out}"

	local ran
	ran=$(awk -v pfx="${pfx}" '
		/^--- (PASS|FAIL): / { pend[++n] = $3; next }
		/^--- SKIP: / { next }
		/^(ok|FAIL|---)[ \t]/ && index($2, pfx) == 1 {
			p = substr($2, length(pfx) + 1)
			for (i = 1; i <= n; i++) print p ":" pend[i]
			n = 0
		}' "${out}" | LC_ALL=C sort -u)

	local unnamed missing bad=0
	unnamed=$(LC_ALL=C comm -13 "${want}" <(printf '%s\n' "${ran}" | grep -v '^$' || true))
	missing=$(LC_ALL=C comm -23 "${want}" <(printf '%s\n' "${ran}" | grep -v '^$' || true))
	if [ -n "${unnamed}" ]; then
		echo "::error::tests that run only without the race detector but are not in PLAIN_ONLY_TESTS:"
		echo "${unnamed}"; bad=1
	fi
	if [ -n "${missing}" ]; then
		echo "::error::PLAIN_ONLY_TESTS entries that did not run without the race detector:"
		echo "${missing}"; bad=1
	fi
	[ "${rc}" -eq 0 ] || exit "${rc}"
	[ "${bad}" -eq 0 ] || exit 1
}

case "${1:-}" in
	plan) plan "$2" ;;
	plain-only) plain_only "$2" "$3" ;;
	*) echo "usage: $0 plan DIR | plain-only DIR RACE_LOG" >&2; exit 2 ;;
esac
