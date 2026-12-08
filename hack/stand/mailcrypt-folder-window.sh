#!/usr/bin/env bash
# The folder-key A→B→A window: A1 B1 A2 B2 A3 in one slot, on one image.
# A arms seal new mail to the global key; B arms seal each folder to its own
# key (keys: folder, user_key: server). Both mount the same window key and the
# same server key, so the arms differ in the key mode alone and an A arm reads
# what the B arm before it sealed (MAILCRYPT §14.6).
#
# Usage, on the runner, from a clean checkout:
#   KUBECONFIG=~/.kube/sbox.yaml YARILO_ARM_COMMIT=$(git rev-parse HEAD) \
#     bash hack/stand/mailcrypt-folder-window.sh <image-tag> <out-dir>
#
# Every arm wipes and fills its accounts. Both arms seal, so at the end every
# account is taken back to plaintext while the keys are still mounted, and
# the keys go only once crypt status --all finds no sealed body left.

set -euo pipefail

TAG="${1:?image tag}"
OUT="${2:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
KCFG="${KUBECONFIG:-$HOME/.kube/config}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
mkdir -p "$OUT"

kube() { kubectl --kubeconfig="$KCFG" -n "$NS" --request-timeout=60s "$@"; }
. "$HERE/deploy.sh"

# yarctl runs in backend-api; -O json gives the --all summary as one object.
yarctl_all() {
  kube exec yarilo-backend-0 -c yarilo-backend-api -- yarctl -O json backend crypt "$@"
}

# sealed_left prints the bodies still sealed over every account, from a
# crypt status --all summary on stdin; it fails when the summary is missing.
sealed_left() {
  python3 -I -c '
import json, sys
text = sys.stdin.read()
i = text.find("{\n")
if i < 0:
    sys.exit("no summary in the status output")
s = json.loads(text[i:text.rindex("}") + 1])
t = s.get("totals") or {}
print(sum(v for k, v in t.items() if k != "plain"), "sealed of", sum(t.values()), "bodies;", s.get("users"), "users")
sys.exit(0)
'
}

watcher=""
checks_failed=0
finish() {
  rc=$?
  [ -n "$watcher" ] && { kill "$watcher" 2>/dev/null || true; wait "$watcher" 2>/dev/null || true; }
  echo "== every account back to plaintext, the keys still mounted"
  plain=1
  yarctl_all reencrypt --all --to plain --rate 0 > "$OUT/unseal-all.txt" 2>&1 || plain=0
  yarctl_all status --all > "$OUT/status-after-unseal.txt" 2>&1 || plain=0
  left=$(sealed_left < "$OUT/status-after-unseal.txt") || plain=0
  echo "-- after: ${left:-no summary}"
  case "$left" in "0 sealed"*) ;; *) plain=0 ;; esac
  echo "== restore: the stand's own values on $TAG"
  mkdir -p "$OUT/deploy-restore"
  if [ "$plain" = 0 ]; then
    stand_deploy "$OUT/deploy-restore" "$TAG" "$REPO/helm" -f "$REPO/helm_values/values-sandbox.yaml" -f "$REPO/helm_values/values-sandbox-mailcrypt-folder-a.yaml" || true
    echo "mailcrypt-folder-window: sealed bodies are left ($OUT/status-after-unseal.txt); the stand stays on the A values and both window Secrets are kept" >&2
    rc=1
  elif stand_deploy "$OUT/deploy-restore" "$TAG" "$REPO/helm" -f "$REPO/helm_values/values-sandbox.yaml"; then
    bash "$HERE/mailcrypt-keys.sh" server-delete || rc=1
    bash "$HERE/mailcrypt-keys.sh" delete || rc=1
  else
    echo "mailcrypt-folder-window: the restore did not settle; both window Secrets are left for the pods that still mount them" >&2
    rc=1
  fi
  echo "mailcrypt-folder-window: ended with status $rc"
  exit "$rc"
}

bash "$HERE/mailcrypt-keys.sh" create
bash "$HERE/mailcrypt-keys.sh" server-create
trap finish EXIT

bash "$HERE/watch-tmp.sh" "$OUT" &
watcher=$!

for arm in A1 B1 A2 B2 A3; do
  overlay=mailcrypt-folder-a
  case "$arm" in B*) overlay=mailcrypt-folder-b ;; esac
  echo "== window arm $arm ($overlay) from $(date -u +%H:%M:%S)"
  YARILO_ARM_OVERLAY="$overlay" bash "$HERE/ab-arm.sh" "$arm" "$TAG" "$OUT" 2>&1 | tee "$OUT/arm-$arm.log"
  # Both arms seal: each is checked. A failed check is a finding, not a
  # reason to lose the slot: the arms go on.
  bash "$HERE/crypt-checks.sh" "$arm" "$OUT" || checks_failed=1
done
stand_round_end || exit 1
echo "== window done at $(date -u +%H:%M:%S)"
[ "$checks_failed" = 0 ] || { echo "mailcrypt-folder-window: a crypt check failed, see crypt-*.txt" >&2; exit 1; }
