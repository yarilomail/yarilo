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
# Exit 0: no fault. Every fault is a FAULT line in <out-dir>.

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
rc=0
n=0
for p in $PODS; do
  n=$((n + 1))
  in_pod "$p" sh -c 'cat > /tmp/storecheck && chmod +x /tmp/storecheck' < "$BIN" || exit 2
  # shellcheck disable=SC2086 # the directories are words
  in_pod "$p" /tmp/storecheck scan $DIRS < /dev/null > "$OUT/scan-$p.txt" 2> "$OUT/scan-$p.err" || rc=1
  echo "$p: $(grep -v '^{' "$OUT/scan-$p.txt" | tail -1)$(cat "$OUT/scan-$p.err")"
  first="${first:-$p}"
  [ "$p" = "$first" ] && continue
  "$BIN" compare "$OUT/scan-$first.txt" "$OUT/scan-$p.txt" > "$OUT/compare-$p.txt" 2>&1 || rc=1
  echo "$first and $p: $(tail -1 "$OUT/compare-$p.txt")"
done
[ "$n" -ge 2 ] || { echo "store-check: $n backend pods; two are needed to compare" >&2; rc=1; }
# The accounts of the load only: the others have passwords of their own.
grep -E '^\{"user":"u[0-9]+@' "$OUT/scan-$first.txt" > "$OUT/read-list.txt"
in_pod "$first" sh -c 'cat > /tmp/storecheck-list' < "$OUT/read-list.txt" || exit 2
printf '%s\n' "$PASSWORD" | in_pod "$first" /tmp/storecheck read yarilo-imap-login:143 /tmp/storecheck-list > "$OUT/read.txt" 2>&1 || rc=1
echo "read: $(tail -1 "$OUT/read.txt")"
for p in $PODS; do in_pod "$p" rm -f /tmp/storecheck /tmp/storecheck-list < /dev/null; done
grep -h '^FAULT' "$OUT"/*.txt | head -20
echo "store-check: $([ "$rc" = 0 ] && echo ok || echo FAILED)"
exit "$rc"
