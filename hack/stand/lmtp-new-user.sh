#!/usr/bin/env bash
# A user created after a refused delivery (#2789): how long until the next
# delivery to them is accepted. The negative auth cache lifetime decides it,
# 0 (the chart default) meaning at once.
#
# Sends RCPT for an address no userdb row has (want 550), inserts the row as
# a copy of u149's, then repeats RCPT once a second until it is accepted or
# YARILO_NEW_USER_WAIT seconds (default 90) pass. Prints the first reply, and
# the seconds and attempts until the 250. The row and the mailbox are removed
# when the script ends, as they were before it, and so are the user's entries
# in a redis auth cache, before and after: an entry an earlier run left would
# outlive the redeploy and answer for this one (docs-internal#373).
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/lmtp-new-user.sh <label> <out-dir>

set -Eeuo pipefail
trap 'rc=$?; echo "lmtp-new-user: line $LINENO: $BASH_COMMAND exited $rc" >&2' ERR

LABEL="${1:?label}"
OUT="${2:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/session.sh"
DB_NS="${DB_NS:-db}"
WAIT="${YARILO_NEW_USER_WAIT:-90}"
USER_NEW="late-created@d00003.test"
FROM_USER="u149@d00003.test"
mkdir -p "$OUT"
L="$OUT/new-user-$LABEL.txt"

k() { kubectl --request-timeout=60s "$@"; }
sql() {
  k -n "$DB_NS" exec mysql-0 -- sh -c "mysql -uroot -p\"\$MYSQL_ROOT_PASSWORD\" yarilo -N -B -e \"$1\"" 2> >(sed '/Using a password/d' >&2)
}
backends() { k -n "$NS" get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2; }
# The redis auth cache's entries for the user, deleted on the Valkey master;
# nothing to do when the cache is in memory.
REDIS_NS="${YARILO_REDIS_NS:-redis}"
flush_cache() {
  local prefix p
  prefix=$(helm -n "$NS" get values yarilo -a -o json 2>/dev/null |
    awk 'match($0, /"cache":\{[^}]*"driver":"redis"[^}]*\}/) { c = substr($0, RSTART, RLENGTH); if (match(c, /"key_prefix":"[^"]*"/)) print substr(c, RSTART + 14, RLENGTH - 15) }')
  [ -n "$prefix" ] || return 0
  for p in $(k -n "$REDIS_NS" get pods -o name | cut -d/ -f2); do
    role=$(k -n "$REDIS_NS" exec "$p" -c valkey -- sh -c 'REDISCLI_AUTH=$VALKEY_PROBE_PASSWORD valkey-cli --no-auth-warning ROLE' 2>/dev/null) || continue
    [ "$(sed -n 1p <<< "$role")" = master ] || continue
    k -n "$REDIS_NS" exec "$p" -c valkey -- sh -c "REDISCLI_AUTH=\$VALKEY_PROBE_PASSWORD valkey-cli --no-auth-warning EVAL \"for _, k in ipairs(redis.call('KEYS', ARGV[1])) do redis.call('DEL', k) end; return redis.call('ZREM', ARGV[2], ARGV[3])\" 0 '${prefix}*${USER_NEW}' '${prefix}users' '$USER_NEW'" >/dev/null 2>&1 || true
  done
}
cleanup() {
  flush_cache
  sql "DELETE FROM mailbox WHERE username='$USER_NEW'" >/dev/null 2>&1 || true
  for pod in $(backends); do
    k -n "$NS" exec "$pod" -c yarilo-imap -- rm -rf "/var/mail/vhosts/d00003.test/$USER_NEW" >/dev/null 2>&1 || true
  done
}
trap cleanup EXIT

# rcpt prints the reply code lmtp-login gives RCPT for the new user.
rcpt() {
  printf 'LHLO newuser.invalid\r\nMAIL FROM:<newuser@test.invalid>\r\nRCPT TO:<%s>\r\nRSET\r\nQUIT\r\n' "$USER_NEW" |
    YARILO_NS="$NS" stand_session yarilo-backend-0 yarilo-imap yarilo-lmtp-login 24 60 - '^221 ' |
    tr -d '\r' | awk 'NR > 1 && /^[0-9][0-9][0-9] / { n++; if (n == 3) { print $1; exit } }'
}

cleanup
neg=$(helm -n "$NS" get values yarilo -a -o json 2>/dev/null |
  awk 'match($0, /"negative_ttl_seconds":[0-9]+/) { print substr($0, RSTART + 23, RLENGTH - 23); exit }')
image=$(k -n "$NS" get pod yarilo-backend-0 -o jsonpath='{.spec.containers[0].image}')
first=$(rcpt)
[ "$first" = 550 ] || { echo "lmtp-new-user: RCPT before the user exists answered '$first', not 550" | tee -a "$L" >&2; exit 1; }
sql "INSERT INTO mailbox (username, password, mbtype, home, maildir, quota_bytes, local_part, domain, active, mpath)
     SELECT '$USER_NEW', password, mbtype, home, maildir, quota_bytes, 'late-created', domain, 1, 'd00003.test/$USER_NEW'
     FROM mailbox WHERE username='$FROM_USER'"
t0=$(date +%s)
tries=0 got=""
while :; do
  tries=$((tries + 1))
  got=$(rcpt)
  [ "$got" = 250 ] && break
  if [ $(($(date +%s) - t0)) -ge "$WAIT" ]; then break; fi
  sleep 1
done
secs=$(($(date +%s) - t0))
if [ "$got" = 250 ]; then
  echo "$LABEL $image negative_ttl ${neg:-?}s: before creation $first; after creation 250 at attempt $tries, ${secs}s" | tee -a "$L"
else
  echo "$LABEL $image negative_ttl ${neg:-?}s: before creation $first; after creation still $got after ${secs}s ($tries attempts)" | tee -a "$L"
fi
