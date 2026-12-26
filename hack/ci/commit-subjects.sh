#!/usr/bin/env bash
# Checks the subject of every non-merge commit in a range against the commit
# rule of CLAUDE.md: the release notes read these subjects (cliff.toml).
#
# Usage: bash hack/ci/commit-subjects.sh <base>..<head>
set -euo pipefail

range="${1:?usage: commit-subjects.sh <base>..<head>}"
rule='^(feat|fix|docs|refactor|perf|test|chore|ci)(\([a-z0-9][a-z0-9._/-]*\))?!?: [^ ]'

bad=0
while IFS= read -r line; do
  sha="${line%% *}"
  subject="${line#* }"
  if ! [[ $subject =~ $rule ]]; then
    echo "commit-subjects: ${sha:0:8} is not <type>(<area>): <change>: $subject"
    bad=$((bad + 1))
  fi
done < <(git log --no-merges --format='%H %s' "$range")

if [ "$bad" -gt 0 ]; then
  echo "commit-subjects: $bad commit(s) out of the rule; types: feat fix docs refactor perf test chore ci (CLAUDE.md)" >&2
  exit 1
fi
echo "commit-subjects: every commit of $range follows the rule"
