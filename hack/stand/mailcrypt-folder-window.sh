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
# account the seed owns is taken back to plaintext while the keys are still
# mounted, and the keys go only once each of them answers, no job failed, no
# sealed body is left and plaintext bodies were counted.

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

# yarctl runs in backend-api; -O json prints a job as one object.
yarctl_json() {
  kube exec yarilo-backend-0 -c yarilo-backend-api -- yarctl -O json backend crypt "$@"
}

# The accounts the seed owns: the stand has no userdb enumeration, so a
# crypt --all reaches none of them (docs-internal#397).
ACCOUNTS=$(bash "$REPO/hack/db/seed-sandbox.sh" --accounts)

# per_account runs a crypt job for every seeded account, one object per
# account into $1, "== <user> rc <n>" before each.
per_account() {
  local out="$1" u rc
  shift
  : > "$out"
  for u in $ACCOUNTS; do
    rc=0
    echo "== $u" >> "$out"
    yarctl_json "$1" "$u" "${@:2}" >> "$out" 2>&1 || rc=$?
    echo "== $u rc $rc" >> "$out"
  done
}

# tally reads per_account's status output on stdin and prints "sealed N plain
# N failed N nohome N accounts N"; it exits 1 when an account has no answer.
tally() {
  python3 -I -c '
import json, re, sys
text = sys.stdin.read()
blocks = re.split(r"^== (\S+)\n", text, flags=re.M)[1:]
sealed = plain = failed = nohome = seen = 0
for user, body in zip(blocks[0::2], blocks[1::2]):
    if not re.search(r"^== \S+ rc \d+$", body, re.M):
        sys.exit("no end line for " + user)
    i = body.find("{")
    if i < 0:
        if "no mail home" in body:
            nohome += 1
            seen += 1
            continue
        sys.exit("no job for " + user + ": " + body.strip()[:200])
    j = json.loads(body[i:body.rindex("}") + 1])
    seen += 1
    if "no mail home" in (j.get("error") or ""):
        nohome += 1
        continue
    if j.get("state") != "done" or j.get("folders_failed") or j.get("failed"):
        failed += 1
    for k, v in (j.get("totals") or {}).items():
        if k == "plain":
            plain += v
        else:
            sealed += v
print("sealed", sealed, "plain", plain, "failed", failed, "nohome", nohome, "accounts", seen)
'
}
watcher=""
checks_failed=0
finish() {
  rc=$?
  [ -n "$watcher" ] && { kill "$watcher" 2>/dev/null || true; wait "$watcher" 2>/dev/null || true; }
  echo "== every seeded account back to plaintext, the keys still mounted"
  plain=1
  per_account "$OUT/unseal.txt" reencrypt --to plain --rate 0
  per_account "$OUT/status-after-unseal.txt" status
  left=$(tally < "$OUT/status-after-unseal.txt") || { left=""; plain=0; }
  echo "-- after: ${left:-no tally}"
  # The keys go only on proof: every account answered, no job failed, no
  # sealed body left, and plaintext bodies counted, so the jobs read mail.
  set -- $left
  if [ "${2:-x}" != 0 ] || [ "${4:-0}" -le 0 ] 2>/dev/null || [ "${6:-x}" != 0 ]; then
    plain=0
  fi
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
