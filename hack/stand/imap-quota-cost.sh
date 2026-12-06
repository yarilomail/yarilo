#!/usr/bin/env bash
# What a quota count costs IMAP (#2812, #2814): APPEND (its save check counts
# the account) and GETQUOTAROOT, on a 206-folder account and on one with only
# the configured folders. Each account is a copy of the sdbox user's row under
# its own name, its folders made over IMAP; one session sends MSGS APPENDs and
# MSGS GETQUOTAROOTs, and the backends' yarilo-imap imap_command_seconds for
# Append and GetQuotaRoot are read before and after, summed. The accounts and
# their mail are removed when the script ends, however it ends.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/imap-quota-cost.sh <label> <out-dir>
#
# YARILO_QUOTA_COST_MSGS (100) and YARILO_QUOTA_COST_FOLDERS (200) size the run.
# GETQUOTAROOT answers from a display cache of one second, so its count is
# measured by YARILO_QUOTA_COST_QUOTAS (30) commands 1.1 s apart, each one a
# count; the APPENDs run back to back, as a client's do.

set -Eeuo pipefail
trap 'rc=$?; echo "imap-quota-cost: line $LINENO: $BASH_COMMAND exited $rc" >&2' ERR

LABEL="${1:?label}"
OUT="${2:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
DB_NS="${DB_NS:-db}"
MSGS="${YARILO_QUOTA_COST_MSGS:-100}"
FOLDERS="${YARILO_QUOTA_COST_FOLDERS:-200}"
QUOTAS="${YARILO_QUOTA_COST_QUOTAS:-30}"
FROM_USER="u149@d00003.test"
WIDE="quota-wide@d00003.test"
SMALL="quota-small@d00003.test"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/session.sh"
# shellcheck source=../sandbox/creds.sh
. "$HERE/../sandbox/creds.sh"
mkdir -p "$OUT"
L="$OUT/quota-cost-$LABEL.txt"

k() { kubectl --request-timeout=60s "$@"; }
sql() {
  k -n "$DB_NS" exec mysql-0 -- sh -c "mysql -uroot -p\"\$MYSQL_ROOT_PASSWORD\" yarilo -N -B -e \"$1\"" 2> >({ grep -v 'Using a password' >&2 || true; })
}
backends() { k -n "$NS" get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2; }

# counters prints "<append n> <append s> <getquotaroot n> <getquotaroot s>
# <folders from the summary> <folders from the index> <summary metric seen>"
# summed over the backends' yarilo-imap containers. The last three come from
# mailbox_folder_count_rows_total, which an image before the summary lacks.
counters() {
  local pod
  for pod in $(backends); do
    k -n "$NS" exec "$pod" -c yarilo-imap -- sh -c 'wget -qO- http://127.0.0.1:8080/metrics' 2>/dev/null ||
      { echo "imap-quota-cost: $pod does not answer on :8080/metrics" >&2; return 1; }
  done | awk '
    /^imap_command_seconds_count\{command="Append",/ { an += $2 }
    /^imap_command_seconds_sum\{command="Append",/ { as += $2 }
    /^imap_command_seconds_count\{command="GetQuotaRoot",/ { qn += $2 }
    /^imap_command_seconds_sum\{command="GetQuotaRoot",/ { qs += $2 }
    /^mailbox_folder_count_rows_total\{source="summary"\}/ { rs += $2; seen = 1 }
    /^mailbox_folder_count_rows_total\{source="counted"\}/ { rc += $2; seen = 1 }
    END { printf "%d %.6f %d %.6f %d %d %d\n", an, as, qn, qs, rs, rc, seen }'
}

# The conversation on stdin; the client's side stays open until its last
# command is answered (docs-internal#390).
imap() {
  YARILO_NS="$NS" stand_session yarilo-backend-0 yarilo-imap yarilo-imap-login 143 300 - | tr -d '\r'
}

cleanup() {
  for u in "$WIDE" "$SMALL"; do
    sql "DELETE FROM mailbox WHERE username='$u'" || true
    for pod in $(backends); do
      k -n "$NS" exec "$pod" -c yarilo-imap -- rm -rf "/var/mail/vhosts/d00003.test/$u" >/dev/null 2>&1 || true
    done
  done
}
trap cleanup EXIT

# make <user> <folders>: the account, and its folders over IMAP.
make() {
  local local_part=${1%@*} script made
  sql "INSERT INTO mailbox (username, password, mbtype, home, maildir, quota_bytes, local_part, domain, active, mpath)
       SELECT '$1', password, mbtype, home, maildir, quota_bytes, '$local_part', domain, 1, 'd00003.test/$1'
       FROM mailbox WHERE username='$FROM_USER'"
  [ "$2" -gt 0 ] || return 0
  script=$(printf 'a LOGIN %s %s\r\n' "$1" "$PASS"
    for i in $(seq -w 1 "$2"); do printf 'c%s CREATE F%s\r\n' "$i" "$i"; done
    printf 'z LOGOUT\r\n')
  made=$(printf '%s' "$script" | imap | grep -c '^c[0-9]* OK' || true)
  [ "$made" -eq "$2" ] || { echo "imap-quota-cost: $made of $2 folders made for $1" >&2; exit 1; }
}

# measure <user> <folders>: one session of APPENDs and GETQUOTAROOTs.
measure() {
  local a b body ok
  body="Subject: quota cost\r\n\r\n$(printf 'x%.0s' $(seq 1 400))\r\n"
  local n=${#body}
  # Literal+ ({n+}) needs no continuation, so the session is one stream.
  local size line
  size=$(printf "$body" | wc -c)
  a=$(counters)
  # One session: the APPENDs back to back, then GETQUOTAROOTs 1.1 s apart.
  ok=$({ printf 'a LOGIN %s %s\r\nw SELECT INBOX\r\n' "$1" "$PASS"
    for i in $(seq 1 "$MSGS"); do
      printf 'p%s APPEND INBOX {%d+}\r\n' "$i" "$size"; printf "$body"; printf '\r\n'
    done
    for i in $(seq 1 "$QUOTAS"); do sleep 1.1; printf 'q%s GETQUOTAROOT INBOX\r\n' "$i"; done
    printf 'z LOGOUT\r\n'; } | imap | grep -cE '^[pq][0-9]+ OK' || true)
  b=$(counters)
  [ "$ok" -eq $((MSGS + QUOTAS)) ] || { echo "imap-quota-cost: $ok of $((MSGS + QUOTAS)) commands answered OK for $1" >&2; exit 1; }
  line=$(printf '%s %s\n' "$a" "$b" | awk -v label="$LABEL" -v user="$1" -v f="$2" -v msgs="$MSGS" -v quotas="$QUOTAS" '{
    an = $8 - $1; as = $9 - $2; qn = $10 - $3; qs = $11 - $4; rs = $12 - $5; rc = $13 - $6
    # The counters must have seen exactly what was sent: another session on
    # the same backends would mix into the numbers.
    if (an != msgs || qn != quotas) {
      printf "%s %s: the counters saw %d APPENDs and %d GETQUOTAROOTs, %d and %d were sent\n", label, user, an, qn, msgs, quotas
      exit 1
    }
    src = "folders counted: no summary metric on this image"
    if ($14) src = sprintf("folders counted: %d from the summary, %d from the index", rs, rc)
    printf "%s %s (%s extra folders): APPEND %d, %.2f ms each; GETQUOTAROOT %d, %.2f ms each (imap_command_seconds); %s\n",
      label, user, f, an, as * 1000 / an, qn, qs * 1000 / qn, src
  }') || { echo "$line" | tee -a "$L" >&2; exit 1; }
  echo "$line" | tee -a "$L"
}

PASS=$(sandbox_password)
image=$(k -n "$NS" get pod yarilo-backend-0 -o jsonpath='{.spec.containers[0].image}')
echo "== $LABEL $image, $MSGS APPENDs and $QUOTAS GETQUOTAROOTs an account" | tee "$L"
cleanup >/dev/null 2>&1
make "$SMALL" 0
make "$WIDE" "$FOLDERS"
measure "$SMALL" 0
measure "$WIDE" "$FOLDERS"
