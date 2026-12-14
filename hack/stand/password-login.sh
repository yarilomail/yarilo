#!/usr/bin/env bash
# The login step of a run under user_key: password: one IMAP login of every
# account the seed owns, before anything is delivered, since the first login
# makes the user's key and a delivery to a user with none is answered 451.
# Then every account is checked for the key its login made.
#
# Two accounts cannot log in over IMAP, and that is their purpose:
#   nologin@  the passdb marks it nologin: every login is refused;
#   ruleimap@ the stand's rule turns IMAP off for it.
# For them the login is NO, they have no key, and a delivery is answered 451;
# that is a pass, not a failed step. Any other account that logs in and has
# no key, or does not log in, is a FAIL.
#
# The password is the sandbox account's, read as every stand tool reads it;
# it goes into the conversation only. Each login prints the account and OK or
# NO, never what was sent.
#
# Usage: NS=yarilo-sb KCFG=~/.kube/sbox.yaml bash hack/stand/password-login.sh <out-dir> <arm>

set -euo pipefail

OUT="${1:?output directory}"
ARM="${2:?arm}"
NS="${NS:-${YARILO_NS:-yarilo-sb}}"
KCFG="${KCFG:-${KUBECONFIG:-$HOME/.kube/config}}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
export YARILO_NS="$NS" KCFG
. "$HERE/../sandbox/creds.sh"
. "$HERE/session.sh"

kube() { kubectl --kubeconfig="$KCFG" -n "$NS" --request-timeout=60s "$@"; }
PASSWORD="$(sandbox_password)" || exit 1
POD=$(kube get pods -l app.kubernetes.io/component=backend -o name | head -1 | cut -d/ -f2)
[ -n "$POD" ] || { echo "password-login: no backend pod" >&2; exit 1; }

# The accounts that cannot log in over IMAP by design, with the reason.
no_imap_reason() {
  case "$1" in
    nologin@*) echo "the passdb marks it nologin" ;;
    ruleimap@*) echo "the stand's rule turns IMAP off" ;;
    *) return 1 ;;
  esac
}

RESULT="$OUT/password-login-$ARM.txt"
: > "$RESULT"
failed=0
line() { printf '%s\n' "$*" | tee -a "$RESULT"; }

# login answers OK or NO for one account; the password is in the
# conversation file stand_session writes and removes, never printed.
login() {
  local answer
  answer=$(stand_session "$POD" yarilo-imap yarilo-imap-login 143 60 "a LOGIN $1 $PASSWORD\r\nb LOGOUT\r\n" 2>/dev/null | tr -d '\r')
  case "$answer" in
    "a OK"* | *$'\n'"a OK"*) echo OK ;;
    *) echo NO ;;
  esac
}

# key_protection is the protection of the account's active user key, "" with none.
key_protection() {
  kube exec "$POD" -c yarilo-backend-api -- yarctl -O json backend crypt user-key list "$1" 2>/dev/null |
    python3 -I -c 'import json, sys
try:
    j = json.loads(sys.stdin.read())
except ValueError:
    j = {}
print(j.get("protection") if j.get("active") else "")'
}

# deliver answers the first 4xx or 5xx code of one LMTP delivery, or 250.
deliver() {
  {
    printf 'LHLO run.invalid\r\nMAIL FROM:<run@test.invalid>\r\nRCPT TO:<%s>\r\nDATA\r\n' "$1"
    printf 'Subject: password run\r\nFrom: <run@test.invalid>\r\nTo: <%s>\r\n\r\nx\r\n.\r\nQUIT\r\n' "$1"
  } | stand_session "$POD" yarilo-imap yarilo-lmtp-login 24 60 - '^221 ' 2>/dev/null | tr -d '\r' |
    awk '/^[45][0-9][0-9][ -]/ { print substr($0, 1, 3); found = 1; exit } END { if (!found) print "250" }'
}

echo "== login of every seeded account, before any delivery" | tee -a "$RESULT"
for u in $(bash "$REPO/hack/db/seed-sandbox.sh" --accounts); do
  got=$(login "$u")
  if reason=$(no_imap_reason "$u"); then
    prot=$(key_protection "$u")
    code=$(deliver "$u")
    if [ "$got" = NO ] && [ -z "$prot" ] && [ "$code" = 451 ]; then
      line "PASS $u login NO, no key, delivery 451 ($reason)"
    else
      line "FAIL $u login $got, key '${prot}', delivery $code; want NO, none, 451 ($reason)"
      failed=1
    fi
    continue
  fi
  prot=$(key_protection "$u")
  if [ "$got" = OK ] && [ "$prot" = password ]; then
    line "$u OK"
  else
    line "FAIL $u login $got, key '${prot}'; want OK and a password key"
    failed=1
  fi
done
total=$(grep -c . "$RESULT")
echo "-- password-login: $((total - 1)) accounts, failed=$failed" | tee -a "$RESULT"
exit "$failed"
