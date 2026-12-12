#!/usr/bin/env bash
# Reads of the folder index a delivery makes, and its time, a storage type at a
# time (#2722): messages go through yarilo-lmtp-login as lmtp-rate.sh sends
# them, and the yarilo-lmtp containers' fileindex_read_seconds and
# lmtp_delivery_seconds are read before and after each user, summed over the
# backends.
#
# A last row delivers to an account of YARILO_READS_FOLDERS folders (200), where
# a quota count over every folder weighs most. The account is a copy of the
# sdbox user's row under its own name, its folders made over IMAP; the row and
# its mail are removed when the script ends, however it ends. 0 skips the row.
#
# YARILO_READS_PROFILE=<seconds> also takes a CPU profile of every backend's
# yarilo-lmtp (:8083, pprof is on in the sandbox values) while the wide
# account's messages are delivered, into <out-dir>/lmtp-<label>-<pod>.pprof:
# where a folder's cost goes once the reads are gone (docs-internal#356).
# Set YARILO_READS_WIDE_MSGS so the deliveries fill the window: at about 100 ms
# a delivery to 200 folders, 300 messages fill 30 s.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/lmtp-index-reads.sh <label> <out-dir>
#
# Runs against whatever yarilo is deployed; for a before/after, run it after
# each deploy.sh of one slot.

set -Eeuo pipefail

LABEL="${1:?label}"
OUT="${2:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
DB_NS="${DB_NS:-db}"
MSGS="${YARILO_READS_MSGS:-300}"
USERS="${YARILO_READS_USERS:-u49@d00001.test u99@d00002.test u149@d00003.test}"
FOLDERS="${YARILO_READS_FOLDERS:-200}"
WIDE_MSGS="${YARILO_READS_WIDE_MSGS:-100}"
PROFILE="${YARILO_READS_PROFILE:-0}"
WIDE="reads-wide@d00003.test"
WIDE_FROM="u149@d00003.test"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/session.sh"
# shellcheck source=../sandbox/creds.sh
. "$HERE/../sandbox/creds.sh"
mkdir -p "$OUT"
L="$OUT/reads-$LABEL.txt"

k() { kubectl --request-timeout=60s "$@"; }
sql() {
  k -n "$DB_NS" exec mysql-0 -- sh -c "mysql -uroot -p\"\$MYSQL_ROOT_PASSWORD\" yarilo -N -B -e \"$1\"" 2> >(grep -v 'Using a password' >&2)
}
backends() { k -n "$NS" get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2; }

# counters prints "<reads> <deliveries> <delivery seconds> <folders opened
# from disk>" summed over the backends' yarilo-lmtp containers; deliveries are
# the delivered ones.
counters() {
  local pod
  for pod in $(backends); do
    k -n "$NS" exec "$pod" -c yarilo-lmtp -- sh -c 'wget -qO- http://127.0.0.1:8083/metrics' 2>/dev/null ||
      { echo "lmtp-index-reads: $pod does not answer on :8083/metrics" >&2; return 1; }
  done | awk '
    $1 == "fileindex_read_seconds_count" { r += $2 }
    $1 == "lmtp_delivery_seconds_count{outcome=\"delivered\"}" { n += $2 }
    $1 == "lmtp_delivery_seconds_sum{outcome=\"delivered\"}" { s += $2 }
    $1 == "fileindex_folder_opened_from_disk_total" { o += $2 }
    END { printf "%d %d %.6f %d\n", r, n, s, o }'
}

# measure <user> <messages>: one line of reads and milliseconds a delivery.
measure() {
  local a b rate
  a=$(counters)
  rate=$(bash "$HERE/lmtp-rate.sh" "$NS" yarilo-backend-0 yarilo-imap yarilo-lmtp-login 24 "$1" "$2" 2>&1 | tail -1)
  b=$(counters)
  printf '%s %s\n' "$a" "$b" | awk -v label="$LABEL" -v user="$1" -v rate="$rate" '{
    reads = $5 - $1; n = $6 - $2; s = $7 - $3; o = $8 - $4
    if (n <= 0) { printf "%s %s: no delivery counted (%s)\n", label, user, rate; exit 1 }
    printf "%s %s: %d deliveries, %.1f index reads a delivery, %.1f ms a delivery (lmtp_delivery_seconds), %d folders opened from disk; %s\n",
      label, user, n, reads / n, s * 1000 / n, o, rate
  }' | tee -a "$L"
}

cleanup() {
  [ "$FOLDERS" -gt 0 ] || return 0
  sql "DELETE FROM mailbox WHERE username='$WIDE'" || true
  for pod in $(backends); do
    k -n "$NS" exec "$pod" -c yarilo-imap -- rm -rf "/var/mail/vhosts/d00003.test/$WIDE" >/dev/null 2>&1 || true
  done
  echo "lmtp-index-reads: $WIDE removed" >&2
}
trap cleanup EXIT

image=$(k -n "$NS" get pod yarilo-backend-0 -o jsonpath='{.spec.containers[0].image}')
echo "== $LABEL $image, $MSGS messages a user" | tee "$L"
for u in $USERS; do
  measure "$u" "$MSGS"
done

if [ "$FOLDERS" -gt 0 ]; then
  cleanup >/dev/null 2>&1
  sql "INSERT INTO mailbox (username, password, mbtype, home, maildir, quota_bytes, local_part, domain, active, mpath)
       SELECT '$WIDE', password, mbtype, home, maildir, quota_bytes, 'reads-wide', domain, 1, 'd00003.test/$WIDE'
       FROM mailbox WHERE username='$WIDE_FROM'"
  pass=$(sandbox_password)
  script=$(printf 'a LOGIN %s %s\r\n' "$WIDE" "$pass"
    for i in $(seq -w 1 "$FOLDERS"); do printf 'c%s CREATE F%s\r\n' "$i" "$i"; done
    printf 'z LOGOUT\r\n')
  made=$(printf '%s' "$script" | YARILO_NS="$NS" stand_session yarilo-backend-0 yarilo-imap yarilo-imap-login 143 300 - |
    tr -d '\r' | grep -c '^c[0-9]* OK' || true)
  [ "$made" -eq "$FOLDERS" ] || { echo "lmtp-index-reads: $made of $FOLDERS folders made for $WIDE" >&2; exit 1; }
  echo "== $LABEL $WIDE: $FOLDERS folders made; a first delivery opens them, the next $WIDE_MSGS are measured" | tee -a "$L"
  bash "$HERE/lmtp-rate.sh" "$NS" yarilo-backend-0 yarilo-imap yarilo-lmtp-login 24 "$WIDE" 1 > /dev/null 2>&1
  if [ "$PROFILE" -gt 0 ]; then
    pids=()
    for pod in $(backends); do
      k -n "$NS" exec "$pod" -c yarilo-lmtp -- sh -c "wget -qO- 'http://127.0.0.1:8083/debug/pprof/profile?seconds=$PROFILE'" \
        > "$OUT/lmtp-$LABEL-$pod.pprof" 2>/dev/null &
      pids+=($!)
    done
    # The deliveries start inside the window and run past its end.
    sleep 2
    measure "$WIDE" "$WIDE_MSGS"
    for pid in "${pids[@]}"; do wait "$pid" || echo "lmtp-index-reads: a profile capture failed" >&2; done
    for f in "$OUT"/lmtp-"$LABEL"-*.pprof; do
      [ -s "$f" ] || echo "lmtp-index-reads: $(basename "$f") is empty; that pod was not profiled" >&2
    done
  else
    measure "$WIDE" "$WIDE_MSGS"
  fi
fi
