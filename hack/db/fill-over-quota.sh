#!/usr/bin/env bash
# Takes the over-quota account past its limit over LMTP and prints, as its last
# line, "over quota: <bytes> bytes against a <limit>-byte limit (+<n> delivered
# now)". A delivery answered with anything but 250 prints the LMTP transcript
# and exits 1; so does an account still within its limit after FILL_TRIES
# deliveries. seed-sandbox.sh calls it after provisioning the row; accept.sh
# calls it before the smoketest, because any run that empties the seeded
# homes leaves the OVERQUOTA row nothing to refuse (docs-internal#413).
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/db/fill-over-quota.sh

set -euo pipefail

OVER_USER="${OVER_USER:-over@d00001.test}"
# The row's quota_bytes, as seed-sandbox.sh provisions it.
OVER_LIMIT=65536
FILL_BYTES=16384
FILL_TRIES=8
YARILO_NS="${YARILO_NS:-yarilo-sb}"
LMTP_HOST="${LMTP_HOST:-yarilo-lmtp-login}"
LMTP_PORT="${LMTP_PORT:-24}"
KCFG="${KCFG:-${KUBECONFIG:-$HOME/.kube/config}}"

kube() { kubectl --kubeconfig="$KCFG" -n "$YARILO_NS" "$@"; }
# The client's side of a delivery stays open until the server closes after
# QUIT (docs-internal#390).
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/../stand/session.sh"

BACKEND_POD=$(kube get pods -l app.kubernetes.io/component=backend -o name 2>/dev/null | head -1 | cut -d/ -f2)
if [ -z "$BACKEND_POD" ]; then
  echo "fill-over-quota: no backend pod in $YARILO_NS; nothing was filled or verified" >&2
  exit 1
fi

# deliver_filler prints the LMTP transcript of one delivery. The body is lines,
# not one run of bytes: a line over 1000 octets is a protocol error, not a test.
deliver_filler() {
  local lines=$((FILL_BYTES / 64))
  {
    printf 'LHLO seed.invalid\r\nMAIL FROM:<seed@test.invalid>\r\nRCPT TO:<%s>\r\nDATA\r\n' "$OVER_USER"
    printf 'Subject: over-quota filler %s\r\nFrom: <seed@test.invalid>\r\nTo: <%s>\r\n\r\n' "$1" "$OVER_USER"
    awk -v n="$lines" 'BEGIN { for (i = 0; i < n; i++) printf "%s\r\n", "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx" }'
    printf '.\r\nQUIT\r\n'
  } | stand_session "$BACKEND_POD" yarilo-imap "$LMTP_HOST" "$LMTP_PORT" 120 - '' 2>&1
}

# usage_bytes prints the storage usage as a number, or fails with what yarctl
# said: a read swallowed under pipefail kills the fill with no line naming it.
usage_bytes() {
  local out
  out=$(kube exec "$BACKEND_POD" -c yarilo-backend-api -- yarctl -O json backend quota show "$1" 2>&1) || {
    printf '%s\n' "$out" >&2
    return 1
  }
  # storage_value is KiB, as the endpoint reports it.
  printf '%s\n' "$out" | awk -F'[:,]' '/"storage_value"/ { gsub(/[^0-9-]/, "", $2); printf "%d\n", $2 * 1024; exit }'
}

echo "Filling $OVER_USER past $OVER_LIMIT bytes ..."
# Before the first delivery the mailbox may not exist yet, and no usage is not
# a broken read; after one it is, and the loop below says so.
HAVE=$(usage_bytes "$OVER_USER") || HAVE=0
[ -n "$HAVE" ] || HAVE=0
i=0
while [ "$HAVE" -le "$OVER_LIMIT" ] && [ "$i" -lt "$FILL_TRIES" ]; do
  i=$((i + 1))
  TRANSCRIPT=$(deliver_filler "$i") || {
    echo "$TRANSCRIPT" >&2
    echo "fill-over-quota: the LMTP session to $LMTP_HOST:$LMTP_PORT failed" >&2
    exit 1
  }
  # The reply to the final dot, not any 250 in the session: LHLO, MAIL and RCPT
  # answer 250 too, so a refused delivery passes a transcript-wide match.
  STATUS=$(printf '%s' "$TRANSCRIPT" | grep -E '^[0-9]{3} ' | grep -v '^221 ' | tail -1)
  case "$STATUS" in
    250\ *) ;;
    *)
      echo "$TRANSCRIPT" >&2
      echo "fill-over-quota: filler delivery $i was answered [$STATUS], want 250" >&2
      exit 1
      ;;
  esac
  HAVE=$(usage_bytes "$OVER_USER") || {
    echo "fill-over-quota: the usage of $OVER_USER could not be read back after delivery $i" >&2
    exit 1
  }
done

if [ "$HAVE" -le "$OVER_LIMIT" ]; then
  echo "fill-over-quota: $OVER_USER holds $HAVE bytes, still within the $OVER_LIMIT-byte limit" >&2
  exit 1
fi
echo "over quota: $HAVE bytes against a $OVER_LIMIT-byte limit (+$i delivered now)"
