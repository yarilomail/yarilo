#!/usr/bin/env bash
# The run under user_key: password, with the reference's store served in
# place (MAILCRYPT §14.13), on one image:
#   1. the B values (keys: folder, user_key: server): a reference store
#      whose key is unprotected, read in place;
#   2. the P arm (user_key: password): every seeded account logs in before
#      the seed, then the arm fills and measures as any arm does, and the
#      crypt checks run; a reference store whose key is under the login
#      password, read in place, its password changed through the route.
# The P arm's logins are a trial's numbers: no cost is read from them.
#
# Under password no job opens a sealed body, so the end does not take the
# mail back to plaintext: every seeded account's home is emptied, and the
# keys go only once no file on the volume under those homes or the public
# namespace carries a sealed body, counted file by file.
#
# The three stores come made, each a directory holding store.tar and the
# account's password file: refnone@d00003.test (sdbox, key unprotected),
# refpw@d00003.test (sdbox, key under the login password) and
# refmd@d00001.test (mdbox, key unprotected).
#
# Usage, on the runner, from a clean checkout:
#   KUBECONFIG=~/.kube/sbox.yaml YARILO_ARM_COMMIT=$(git rev-parse HEAD) \
#     bash hack/stand/mailcrypt-password-run.sh <image-tag> <out-dir> <none-store-dir> <password-store-dir> <mdbox-store-dir>

set -euo pipefail

TAG="${1:?image tag}"
OUT="${2:?output directory}"
NONE_DIR="${3:?directory of the unprotected store}"
PW_DIR="${4:?directory of the password store}"
MD_DIR="${5:?directory of the mdbox store}"
for d in "$NONE_DIR" "$PW_DIR" "$MD_DIR"; do
  [ -s "$d/store.tar" ] && [ -s "$d/password" ] || { echo "mailcrypt-password-run: $d holds no store.tar and password" >&2; exit 2; }
done
NS="${YARILO_NS:-yarilo-sb}"
KCFG="${KUBECONFIG:-$HOME/.kube/config}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
PUBLIC_STORE="${YARILO_PUBLIC_STORE:-/var/mail/vhosts/public}"
mkdir -p "$OUT"

kube() { kubectl --kubeconfig="$KCFG" -n "$NS" --request-timeout=60s "$@"; }
. "$HERE/deploy.sh"
ACCOUNTS=$(bash "$REPO/hack/db/seed-sandbox.sh" --accounts)

# home_of maps an account to its home on the volume.
home_of() { echo "/var/mail/vhosts/${1#*@}/$1"; }

# sealed_files counts, over every backend pod, the files under the seeded
# homes and the public store that carry a sealed body: age's header line or
# the reference's stream magic.
sealed_files() {
  local pod dirs="" u n total=0
  for u in $ACCOUNTS; do dirs="$dirs $(home_of "$u")"; done
  for pod in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
    n=$(kube exec "$pod" -c yarilo-imap -- sh -c "find $dirs $PUBLIC_STORE -type f 2>/dev/null |
      while read -r f; do if grep -aqF 'age-encryption.org/v1' \"\$f\" || grep -aq 'CRYPTED' \"\$f\"; then echo \"\$f\"; fi; done | wc -l") || return 1
    total=$((total + n))
  done
  echo "$total"
}

watcher=""
failed=0
finish() {
  rc=$?
  [ -n "$watcher" ] && { kill "$watcher" 2>/dev/null || true; wait "$watcher" 2>/dev/null || true; }
  echo "== every seeded account's home emptied, the keys still mounted"
  for pod in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
    for u in $ACCOUNTS; do kube exec "$pod" -c yarilo-imap -- rm -rf "$(home_of "$u")" >/dev/null || true; done
  done
  left=$(sealed_files) || left=""
  echo "-- after: sealed files ${left:-unreadable} under the seeded homes and $PUBLIC_STORE" | tee "$OUT/sealed-after.txt"
  echo "== restore: the stand's own values on $TAG"
  mkdir -p "$OUT/deploy-restore"
  if [ "${left:-x}" != 0 ]; then
    stand_deploy "$OUT/deploy-restore" "$TAG" "$REPO/helm" -f "$REPO/helm_values/values-sandbox.yaml" -f "$REPO/helm_values/values-sandbox-mailcrypt-folder-a.yaml" || true
    echo "mailcrypt-password-run: sealed files are left; the stand stays on the A values and both window Secrets are kept" >&2
    rc=1
  elif stand_deploy "$OUT/deploy-restore" "$TAG" "$REPO/helm" -f "$REPO/helm_values/values-sandbox.yaml"; then
    bash "$HERE/mailcrypt-keys.sh" server-delete || rc=1
    bash "$HERE/mailcrypt-keys.sh" delete || rc=1
  else
    echo "mailcrypt-password-run: the restore did not settle; both window Secrets are left" >&2
    rc=1
  fi
  [ "$failed" = 0 ] || rc=1
  echo "mailcrypt-password-run: ended with status $rc"
  exit "$rc"
}

bash "$HERE/mailcrypt-keys.sh" create
bash "$HERE/mailcrypt-keys.sh" server-create
trap finish EXIT

bash "$HERE/watch-tmp.sh" "$OUT" &
watcher=$!

echo "== the B values: a reference store in place under user_key: server, from $(date -u +%H:%M:%S)"
mkdir -p "$OUT/deploy-B"
stand_deploy "$OUT/deploy-B" "$TAG" "$REPO/helm" -f "$REPO/helm_values/values-sandbox.yaml" \
  -f "$REPO/helm_values/values-sandbox-mailcrypt-folder-b.yaml"
NS="$NS" KCFG="$KCFG" bash "$HERE/reference-inplace.sh" "$OUT" none refnone@d00003.test "$NONE_DIR/store.tar" "$NONE_DIR/password" sdbox || failed=1
NS="$NS" KCFG="$KCFG" bash "$HERE/reference-inplace.sh" "$OUT" none refmd@d00001.test "$MD_DIR/store.tar" "$MD_DIR/password" mdbox || failed=1

echo "== arm P1 (mailcrypt-folder-p), a trial's numbers, from $(date -u +%H:%M:%S)"
YARILO_ARM_OVERLAY=mailcrypt-folder-p YARILO_ARM_LOGIN_FIRST=1 bash "$HERE/ab-arm.sh" P1 "$TAG" "$OUT" 2>&1 | tee "$OUT/arm-P1.log"
[ "${PIPESTATUS[0]}" = 0 ] || failed=1
bash "$HERE/crypt-checks.sh" P1 "$OUT" || failed=1
NS="$NS" KCFG="$KCFG" bash "$HERE/reference-inplace.sh" "$OUT" password refpw@d00003.test "$PW_DIR/store.tar" "$PW_DIR/password" sdbox || failed=1
stand_round_end || failed=1
echo "== run done at $(date -u +%H:%M:%S)"
