#!/usr/bin/env bash
# A store the reference wrote with folder keys, served by yarilo in place
# (MAILCRYPT §14.13, the run after PR 5). One test account a call:
#   none      its key unprotected, read under user_key: server;
#   password  its key under its login password, read under user_key:
#             password, then the password changed through the route: the
#             mail reads with the new password and not with the old.
# The store comes made, as a tar of the account's home, with the account's
# login password in a file: INBOX with one message, Work with two under two
# keys. This puts it at the account's home, takes its keys in with
# yarilo-migrate --reference-keys before any session opens it, reads every
# message over IMAP, and removes the account, its home and the files. Nothing
# is printed of the password or a key.
#
# Usage: NS=yarilo-sb KCFG=~/.kube/sbox.yaml \
#   bash hack/stand/reference-inplace.sh <out-dir> none|password <account> <store.tar> <password-file> [sdbox|mdbox]

set -euo pipefail

OUT="${1:?output directory}"
MODE="${2:?none or password}"
USER_="${3:?account}"
STORE="${4:?store tar}"
PWFILE="${5:?password file}"
DRIVER="${6:-sdbox}"
case "$DRIVER" in sdbox | mdbox) ;; *) echo "reference-inplace: driver sdbox or mdbox" >&2; exit 2 ;; esac
case "$MODE" in none | password) ;; *) echo "reference-inplace: mode none or password" >&2; exit 2 ;; esac
NS="${NS:-${YARILO_NS:-yarilo-sb}}"
KCFG="${KCFG:-${KUBECONFIG:-$HOME/.kube/config}}"
DB_NS="${DB_NS:-db}"
DB_POD="${DB_POD:-mysql-0}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
export YARILO_NS="$NS" KCFG
. "$HERE/../sandbox/creds.sh"
. "$HERE/session.sh"

DOMAIN="${USER_#*@}"
HOME_DIR="/var/mail/vhosts/$DOMAIN/$USER_"
[ -s "$STORE" ] && [ -s "$PWFILE" ] || { echo "reference-inplace: no store or no password file" >&2; exit 2; }
RESULT="$OUT/reference-inplace-$DRIVER-$MODE.txt"
WORK=$(mktemp -d)
chmod 700 "$WORK"
mkdir -p "$OUT"
: > "$RESULT"

kube() { kubectl --kubeconfig="$KCFG" -n "$NS" --request-timeout=60s "$@"; }
# The database password stays in the pod (MYSQL_PWD from its MYSQL_PASSWORD).
mysql_do() { kubectl --kubeconfig="$KCFG" exec -i -n "$DB_NS" "$DB_POD" -- sh -c 'MYSQL_PWD="$MYSQL_PASSWORD" exec mysql -u yarilo yarilo "$@"' mysql "$@"; }
verdict() { printf '%s %s: %s\n' "$1" "$2" "$3" | tee -a "$RESULT"; [ "$1" = PASS ] || failed=1; }
failed=0
BACKENDS=$(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2)
POD=${BACKENDS%%$'\n'*}

# The passwords of this run, made here, kept in a file only this run reads.
cp "$PWFILE" "$WORK/pw"
openssl rand -hex 12 > "$WORK/pw-new"
hash_of() { kubectl --kubeconfig="$KCFG" exec -i -n "$DB_NS" "$DB_POD" -- openssl passwd -6 -stdin < "$1"; }

cleanup() {
  local rc=$?
  set +e
  echo "== cleanup" | tee -a "$RESULT"
  mysql_do -e "DELETE FROM mailbox WHERE username = '$USER_';" >/dev/null 2>&1
  for p in $BACKENDS; do kube exec "$p" -c yarilo-imap -- rm -rf "$HOME_DIR" >/dev/null 2>&1; done
  rm -rf "$WORK"
  local rows homes
  rows=$(mysql_do -N -e "SELECT COUNT(*) FROM mailbox WHERE username = '$USER_';" 2>/dev/null)
  homes=0
  for p in $BACKENDS; do
    kube exec "$p" -c yarilo-imap -- test -e "$HOME_DIR" 2>/dev/null && homes=$((homes + 1))
  done
  echo "-- after cleanup: account rows=${rows:-?} homes=$homes" | tee -a "$RESULT"
  [ "${rows:-1}" = 0 ] && [ "$homes" = 0 ] || rc=1
  exit "$rc"
}
trap cleanup EXIT

echo "== $USER_ ($DRIVER, $MODE): the account" | tee -a "$RESULT"
HASH=$(hash_of "$WORK/pw")
mysql_do <<SQL
INSERT INTO mailbox (username, password, mbtype, home, maildir, quota_bytes, local_part, domain, active, mpath)
VALUES ('$USER_', '$HASH', '$DRIVER', '/var/mail/vhosts/', '$DRIVER', 1073741824, '${USER_%@*}', '$DOMAIN', 1, '$DOMAIN/$USER_')
ON DUPLICATE KEY UPDATE password = VALUES(password), mbtype = VALUES(mbtype), home = VALUES(home),
  maildir = VALUES(maildir), mpath = VALUES(mpath), active = 1;
SQL

echo "== the store into the account's home" | tee -a "$RESULT"
for p in $BACKENDS; do
  kube exec "$p" -c yarilo-imap -- rm -rf "$HOME_DIR"
  kube exec -i "$p" -c yarilo-imap -- sh -c "mkdir -p '$HOME_DIR' && tar -C '$HOME_DIR' -xf -" < "$STORE"
done
echo "-- files in the home: $(kube exec "$POD" -c yarilo-imap -- find "$HOME_DIR" -type f | wc -l | tr -d ' ')" | tee -a "$RESULT"

echo "== yarilo-migrate --reference-keys, before any session opens the store" | tee -a "$RESULT"
# The attribute dict is where yarilo-migrate looks by default.
kube exec "$POD" -c yarilo-imap -- yarilo-migrate --reference-keys --config /etc/yarilo/yarilo.yaml --user "$USER_" 2>&1 |
  sed 's/^/   /' | tee -a "$RESULT"

# fetch_all prints each message's body, a line "== <n>" before each, through
# an IMAP session with the password in file $1.
fetch_all() {
  local pw
  pw=$(cat "$1")
  for f in INBOX Work; do
    stand_session "$POD" yarilo-imap yarilo-imap-login 143 60 \
      "a LOGIN $USER_ $pw\r\nb SELECT $f\r\nc FETCH 1:* (BODY.PEEK[])\r\nd LOGOUT\r\n" 2>/dev/null | tr -d '\r'
  done
}
# reads reports how many of the three messages the session reads as sent.
reads() {
  local got n=0
  got=$(fetch_all "$1")
  for want in "$USER_ INBOX 1" "$USER_ Work 1" "$USER_ Work 2"; do
    case $'\n'"$got"$'\n' in *$'\n'"reference body $want"$'\n'*) n=$((n + 1)) ;; esac
  done
  echo "$n"
}

n=$(reads "$WORK/pw")
if [ "$n" = 3 ]; then verdict PASS read "3 of 3 messages read as the reference saved them"; else verdict FAIL read "$n of 3 messages read"; fi

if [ "$MODE" = password ]; then
  echo "== the password changed through the route" | tee -a "$RESULT"
  out=$(cat "$WORK/pw" "$WORK/pw-new" | kube exec -i "$POD" -c yarilo-backend-api -- yarctl backend crypt user-key password "$USER_" 2>&1) &&
    verdict PASS route "the key's password changed" || verdict FAIL route "$(printf '%s\n' "$out" | tail -1)"
  # The login password is still the old one: the session logs in, and the
  # key no longer opens with it.
  n=$(reads "$WORK/pw")
  if [ "$n" = 0 ]; then verdict PASS old "the old password reads none"; else verdict FAIL old "the old password reads $n"; fi
  HASH=$(hash_of "$WORK/pw-new")
  mysql_do -e "UPDATE mailbox SET password = '$HASH' WHERE username = '$USER_';"
  n=$(reads "$WORK/pw-new")
  if [ "$n" = 3 ]; then verdict PASS new "the new password reads 3 of 3"; else verdict FAIL new "the new password reads $n of 3"; fi
fi
[ "$failed" = 0 ]
