#!/usr/bin/env bash
# Runs hack/ci/commit-subjects.sh on a throwaway repository, one commit per row.
#   bash hack/ci/commit-subjects_test.sh
set -Eeuo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
script="$PWD/hack/ci/commit-subjects.sh"

fails=0
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
git -C "$tmp" init -q
g() { git -C "$tmp" -c user.name=t -c user.email=t@t "$@"; }
g commit -q --allow-empty -m "root"

# subject | want rc
rows=(
  "feat(imap): COMPRESS=DEFLATE|0"
  "fix: one line for each decision|0"
  "ci(release): the chart signature|0"
  "chore(deps): bump golang.org/x/net from 0.1.0 to 0.2.0|0"
  "feat!: drop a key|0"
  "refactor(storage/maildir): one walk|0"
  "Lock leases and waits come from config|1"
  "CI: the Docker Hub short description|1"
  "feature(limits): wrong type|1"
  "fix:no space after the colon|1"
  "fix(Backend): an area in capitals|1"
  "build(deps): bump golang.org/x/net|1"
)
for row in "${rows[@]}"; do
  subject="${row%|*}"; want="${row##*|}"
  base=$(g rev-parse HEAD)
  g commit -q --allow-empty -m "$subject" -m "body line"
  rc=0; (cd "$tmp" && bash "$script" "$base..HEAD") > /dev/null 2>&1 || rc=$?
  if [ "$rc" = "$want" ]; then echo "ok   rc=$rc $subject"; else echo "FAIL rc=$rc, want $want: $subject"; fails=$((fails + 1)); fi
done

# A merge commit is not checked: its subject is written by GitHub.
base=$(g rev-parse HEAD)
g checkout -q -b side
g commit -q --allow-empty -m "fix: on a branch"
g checkout -q -
g merge -q --no-ff side -m "Merge pull request #1 from x/side"
rc=0; (cd "$tmp" && bash "$script" "$base..HEAD") > /dev/null 2>&1 || rc=$?
if [ "$rc" = 0 ]; then echo "ok   merge commit left out"; else echo "FAIL merge commit checked, rc=$rc"; fails=$((fails + 1)); fi

[ "$fails" = 0 ] || { echo "commit-subjects_test: $fails failed" >&2; exit 1; }
echo "commit-subjects_test: all passed"
