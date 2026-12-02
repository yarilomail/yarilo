#!/usr/bin/env bash
# What keeping folder indexes between deliveries costs yarilo-lmtp (#2766):
# one message to each of many users, twice round, with the process's memory,
# its file descriptors and the keep counters read on every backend before,
# between and after the rounds.
#
# With more users than storage.mail_index_keep_users, the second round finds
# the oldest closed and opens them from disk again; with fewer, it opens none.
# The stand has 150 test users (u1-u150, d00001-d00003), so a row over the cap
# runs on a release deployed with a lower one.
#
# A round takes minutes, one kubectl exec a user. An index idle longer than
# mail_index_keep_idle is closed by its time whatever the caps, and the second
# round would measure that instead: deploy the arm with a keep_idle longer than
# a round. The script prints each round's length beside the settings and stops,
# saying why, when a round outlasts keep_idle.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/lmtp-keep-spread.sh <label> <out-dir>

set -Eeuo pipefail
trap 'rc=$?; echo "lmtp-keep-spread: line $LINENO: $BASH_COMMAND exited $rc" >&2' ERR

LABEL="${1:?label}"
OUT="${2:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
mkdir -p "$OUT"
L="$OUT/spread-$LABEL.txt"

k() { kubectl --request-timeout=60s "$@"; }
backends() { k -n "$NS" get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2; }

users() {
  local n
  for n in $(seq 1 50); do echo "u$n@d00001.test"; done
  for n in $(seq 51 100); do echo "u$n@d00002.test"; done
  for n in $(seq 101 150); do echo "u$n@d00003.test"; done
}

# state <name>: a line a backend: yarilo-lmtp's resident memory and open file
# descriptors, the container's cgroup memory, and the keep counters.
state() {
  local pod page
  for pod in $(backends); do
    page=$(k -n "$NS" exec "$pod" -c yarilo-lmtp -- sh -c '
      for p in /proc/[0-9]*; do
        [ "$(cat "$p/comm" 2>/dev/null)" = yarilo-lmtp ] || continue
        echo "rss_kb $(awk "/^VmRSS/ { print \$2 }" "$p/status")"
        echo "fds $(ls "$p/fd" | wc -l)"
      done
      echo "cgroup_bytes $(cat /sys/fs/cgroup/memory.current)"
      wget -qO- http://127.0.0.1:8083/metrics | grep -E "^fileindex_(kept_|folder_opened_from_disk)"') ||
      { echo "lmtp-keep-spread: $pod does not answer" >&2; return 1; }
    printf '%s\n' "$page" | awk -v label="$LABEL" -v name="$1" -v pod="$pod" '
      $1 == "rss_kb" { rss = $2 } $1 == "fds" { fds = $2 } $1 == "cgroup_bytes" { cg = $2 }
      $1 == "fileindex_kept_users_idle" { idle = $2 }
      $1 == "fileindex_folder_opened_from_disk_total" { disk = $2 }
      $1 ~ /^fileindex_kept_user_total\{/ { match($1, /event="[^"]*"/); ev = ev " " substr($1, RSTART + 7, RLENGTH - 8) "=" $2 }
      END {
        printf "%s %s %s: rss %.1f MiB, fds %d, cgroup %.1f MiB, kept idle %d, opened from disk %d, kept events:%s\n",
          label, name, pod, rss / 1024, fds, cg / 1048576, idle, disk, ev
      }'
  done | tee -a "$L"
}

image=$(k -n "$NS" get pod yarilo-backend-0 -o jsonpath='{.spec.containers[0].image}')
# The keep settings as the release has them, its chart defaults included.
keep=$(helm -n "$NS" get values yarilo -a -o json 2>/dev/null |
  awk 'match($0, /"mail_index_keep_[a-z]+":[0-9]+/) { while (match($0, /"mail_index_keep_[a-z]+":[0-9]+/)) { printf "%s ", substr($0, RSTART + 1, RLENGTH - 1); $0 = substr($0, RSTART + RLENGTH) } }' | tr -d '"')
echo "== $LABEL $image, $(users | wc -l) users, ${keep:-keep settings unread}" | tee "$L"
idle=$(printf '%s\n' $keep | awk -F: '$1 == "mail_index_keep_idle" { print $2 }')
[ -n "$idle" ] || { echo "lmtp-keep-spread: the release's mail_index_keep_idle cannot be read" >&2; exit 1; }
state before
for round in 1 2; do
  t0=$(date +%s)
  for u in $(users); do
    bash "$HERE/lmtp-rate.sh" "$NS" yarilo-backend-0 yarilo-imap yarilo-lmtp-login 24 "$u" 2 > /dev/null 2>&1 ||
      echo "lmtp-keep-spread: $u round $round failed" >&2
  done
  secs=$(($(date +%s) - t0))
  echo "== $LABEL round $round took ${secs}s, mail_index_keep_idle ${idle}s" | tee -a "$L"
  if [ "$round" -eq 1 ] && [ "$secs" -ge "$idle" ]; then
    echo "lmtp-keep-spread: round 1 took ${secs}s, not less than mail_index_keep_idle ${idle}s: the first users' indexes are closed by their time before round 2 reaches them, so round 2 would measure the timeout, not the caps; deploy the arm with a longer mail_index_keep_idle" | tee -a "$L" >&2
    exit 1
  fi
  state "after-round-$round"
done
