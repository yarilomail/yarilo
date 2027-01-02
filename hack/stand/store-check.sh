#!/usr/bin/env bash
# Compares the test accounts three ways, after a run has ended: the index of
# each backend with the message files, the two backends with each other, and
# the index with every message read whole by IMAP. Reads only; no other domain
# on the volume is opened. Nothing may write the accounts meanwhile.
#
# Usage:
#   CGO_ENABLED=0 GOOS=linux go build -o ~/bin/storecheck ./hack/stand/storecheck
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/store-check.sh <out-dir>
#
# Exit 0: no fault; 1: faults, each a FAULT line in <out-dir>; 2: a part could
# not run.

set -u
OUT="${1:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
# The directories of the domains; only test domains belong here.
DIRS="${STORE_CHECK_DIRS:-/var/mail/vhosts/d00001.test /var/mail/vhosts/d00002.test /var/mail/vhosts/d00003.test}"
BIN="${STORECHECK:-$(command -v storecheck)}"
[ -x "$BIN" ] || { echo "store-check: no storecheck; build it as the usage says" >&2; exit 2; }
[ -e "$OUT" ] && { echo "store-check: $OUT exists" >&2; exit 2; }
mkdir -p "$OUT"
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/../sandbox/creds.sh"
PASSWORD="$(sandbox_password)"
[ -n "$PASSWORD" ] || { echo "store-check: no password of the test accounts" >&2; exit 2; }

kube() { kubectl -n "$NS" "$@"; }
in_pod() { kube exec -i "$1" -c yarilo-backend-api -- "${@:2}"; }
PODS="$(kube get pods -l app.kubernetes.io/component=backend -o jsonpath='{.items[*].metadata.name}')"
# put <pod> <file> <path>: kubectl exec can end before all of its input is
# written and still answer 0, so the pod says how much it has.
put() {
  local got
  got=$(in_pod "$1" sh -c "cat > $3 && wc -c < $3" < "$2" | tr -d ' ')
  [ "$got" = "$(wc -c < "$2" | tr -d ' ')" ] || { echo "store-check: $1 has ${got:-0} bytes of $2" >&2; return 1; }
}
rc=0
# worse <code>: 1 is a fault, anything else means a part did not run.
worse() { case "$1" in 0) ;; 1) [ "$rc" = 0 ] && rc=1 ;; *) rc=2 ;; esac; }
scans=()
for p in $PODS; do
  put "$p" "$BIN" /tmp/storecheck && in_pod "$p" chmod +x /tmp/storecheck < /dev/null || exit 2
done
for p in $PODS; do
  # shellcheck disable=SC2086 # the directories are words
  in_pod "$p" /tmp/storecheck scan $DIRS < /dev/null > "$OUT/scan-$p.txt" 2> "$OUT/scan-$p.err" &
  scans+=($!)
done
n=0
for p in $PODS; do
  wait "${scans[$n]}"
  worse $?
  n=$((n + 1))
  echo "$p: $(grep -v '^{' "$OUT/scan-$p.txt" | tail -1)$(cat "$OUT/scan-$p.err")"
done
[ "$n" -ge 2 ] || { echo "store-check: $n backend pods; two are needed to compare" >&2; rc=2; }
first=${PODS%% *}
for p in $PODS; do
  [ "$p" = "$first" ] && continue
  "$BIN" compare "$OUT/scan-$first.txt" "$OUT/scan-$p.txt" > "$OUT/compare-$p.txt" 2>&1
  worse $?
  echo "$first and $p: $(tail -1 "$OUT/compare-$p.txt")"
done
# The accounts of the load only: the others have passwords of their own.
grep -E '^\{"user":"u[0-9]+@' "$OUT/scan-$first.txt" > "$OUT/read-list.txt"
put "$first" "$OUT/read-list.txt" /tmp/storecheck-list || exit 2
printf '%s\n' "$PASSWORD" | in_pod "$first" /tmp/storecheck read yarilo-imap-login:143 /tmp/storecheck-list > "$OUT/read.txt" 2>&1
worse $?
echo "read: $(tail -1 "$OUT/read.txt")"
for p in $PODS; do in_pod "$p" rm -f /tmp/storecheck /tmp/storecheck-list < /dev/null; done
grep -h '^FAULT' "$OUT"/*.txt | head -20
case "$rc" in 0) echo "store-check: ok" ;; 1) echo "store-check: FAULTS" ;; *) echo "store-check: NOT COMPLETE" ;; esac
exit "$rc"
