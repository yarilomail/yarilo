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
# YARILO_SPREAD_WIDE_FOLDERS=<n> then adds one account of n folders (made over
# IMAP as lmtp-index-reads.sh makes it, removed when the script ends), two
# messages to it, and a last line: what one user's many kept folders hold.
#
# YARILO_SPREAD_HEAP=1 also takes a heap profile of every backend's yarilo-lmtp
# (:8083) at each state line, into <out-dir>/heap-<label>-<state>-<pod>.pprof:
# what holds the memory a round leaves. Taken after a forced GC (gc=1): without
# it the profile is the heap as of the last GC, and a read already garbage shows
# as live (#2772).
#
# With mail_index_keep_idle 0 (keeping off, the comparison row) the round-length
# check does not apply and is skipped.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/lmtp-keep-spread.sh <label> <out-dir>

set -Eeuo pipefail
trap 'rc=$?; echo "lmtp-keep-spread: line $LINENO: $BASH_COMMAND exited $rc" >&2' ERR

LABEL="${1:?label}"
OUT="${2:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
DB_NS="${DB_NS:-db}"
WIDE_FOLDERS="${YARILO_SPREAD_WIDE_FOLDERS:-0}"
HEAP="${YARILO_SPREAD_HEAP:-0}"
WIDE="reads-wide@d00003.test"
WIDE_FROM="u149@d00003.test"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/session.sh"
# shellcheck source=../sandbox/creds.sh
. "$HERE/../sandbox/creds.sh"
mkdir -p "$OUT"
L="$OUT/spread-$LABEL.txt"

k() { kubectl --request-timeout=60s "$@"; }
backends() { k -n "$NS" get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2; }
sql() {
  # sed, not grep -v: a filter that prints nothing must not count as a failure.
  k -n "$DB_NS" exec mysql-0 -- sh -c "mysql -uroot -p\"\$MYSQL_ROOT_PASSWORD\" yarilo -N -B -e \"$1\"" 2> >(sed '/Using a password/d' >&2)
}
cleanup() {
  [ "$WIDE_FOLDERS" -gt 0 ] || return 0
  sql "DELETE FROM mailbox WHERE username='$WIDE'" || true
  for pod in $(backends); do
    k -n "$NS" exec "$pod" -c yarilo-imap -- rm -rf "/var/mail/vhosts/d00003.test/$WIDE" >/dev/null 2>&1 || true
  done
}
trap cleanup EXIT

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
    if [ "$HEAP" = 1 ]; then
      k -n "$NS" exec "$pod" -c yarilo-lmtp -- sh -c 'wget -qO- http://127.0.0.1:8083/debug/pprof/heap?gc=1' \
        > "$OUT/heap-$LABEL-$1-$pod.pprof" 2>/dev/null || echo "lmtp-keep-spread: no heap profile from $pod at $1" >&2
      [ -s "$OUT/heap-$LABEL-$1-$pod.pprof" ] || echo "lmtp-keep-spread: the heap profile of $pod at $1 is empty" >&2
    fi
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
  if [ "$round" -eq 1 ] && [ "$idle" -gt 0 ] && [ "$secs" -ge "$idle" ]; then
    echo "lmtp-keep-spread: round 1 took ${secs}s, not less than mail_index_keep_idle ${idle}s: the first users' indexes are closed by their time before round 2 reaches them, so round 2 would measure the timeout, not the caps; deploy the arm with a longer mail_index_keep_idle" | tee -a "$L" >&2
    exit 1
  fi
  state "after-round-$round"
done

if [ "$WIDE_FOLDERS" -gt 0 ]; then
  cleanup >/dev/null 2>&1
  sql "INSERT INTO mailbox (username, password, mbtype, home, maildir, quota_bytes, local_part, domain, active, mpath)
       SELECT '$WIDE', password, mbtype, home, maildir, quota_bytes, 'reads-wide', domain, 1, 'd00003.test/$WIDE'
       FROM mailbox WHERE username='$WIDE_FROM'"
  pass=$(sandbox_password)
  script=$(printf 'a LOGIN %s %s\r\n' "$WIDE" "$pass"
    for i in $(seq -w 1 "$WIDE_FOLDERS"); do printf 'c%s CREATE F%s\r\n' "$i" "$i"; done
    printf 'z LOGOUT\r\n')
  made=$(printf '%s' "$script" | YARILO_NS="$NS" stand_session yarilo-backend-0 yarilo-imap yarilo-imap-login 143 300 - |
    tr -d '\r' | grep -c '^c[0-9]* OK' || true)
  [ "$made" -eq "$WIDE_FOLDERS" ] || { echo "lmtp-keep-spread: $made of $WIDE_FOLDERS folders made for $WIDE" >&2; exit 1; }
  state before-wide
  bash "$HERE/lmtp-rate.sh" "$NS" yarilo-backend-0 yarilo-imap yarilo-lmtp-login 24 "$WIDE" 2 > /dev/null 2>&1 ||
    echo "lmtp-keep-spread: $WIDE failed" >&2
  echo "== $LABEL $WIDE: $WIDE_FOLDERS folders made and delivered to" | tee -a "$L"
  state after-wide
fi
