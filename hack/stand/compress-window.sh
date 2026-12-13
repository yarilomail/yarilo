#!/usr/bin/env bash
# The COMPRESS window (#2883): three arms on one image, in one slot.
#   N  no multiplexed stream (compress_deflate off), imaptest plain
#   M  the multiplexed stream, imaptest plain
#   C  the multiplexed stream, imaptest sends COMPRESS DEFLATE on every connection
# One storage type, since the question is the login pod's. Each arm reads the
# login path's metrics at 30 s and 60 s into the run, and compress-report.sh
# turns them into CPU per login, memory per compressed session and the guard's
# NO [LIMIT] count.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/compress-window.sh <image-tag> <out-dir>

set -u
TAG="${1:?image tag}"
W="${2:?output directory}"
NS="${YARILO_NS:-yarilo-sb}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
TYPE="${YARILO_COMPRESS_TYPE:-mdbox}"
export YARILO_ARM_COMMIT="${YARILO_ARM_COMMIT:-$(git -C "$REPO" rev-parse HEAD)}"
[ -e "$W" ] && { echo "compress-window: $W exists; a window never writes over another's evidence" >&2; exit 1; }
mkdir -p "$W"
cd "$REPO" || exit 1
git -C "$REPO" diff --quiet HEAD || { echo "compress-window: the checkout is not clean" >&2; exit 1; }

kube() { kubectl -n "$NS" --request-timeout=60s "$@"; }
p() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$W/progress.txt"; }
snap() {
  local d="$W/snap-$1" po
  mkdir -p "$d"
  kube get pods -o wide > "$d/pods.txt" 2>&1
  kube get events --sort-by=.lastTimestamp > "$d/events.txt" 2>&1
  helm status yarilo -n "$NS" > "$d/helm-status.txt" 2>&1
  for po in $(kube get pods --no-headers | awk '{split($2,r,"/"); if (r[1]!=r[2] && $3!="Completed") print $1}'); do
    kube describe pod "$po" > "$d/describe-$po.txt" 2>&1
    kube logs "$po" --all-containers --timestamps > "$d/logs-$po.txt" 2>&1
    kube logs "$po" --all-containers --timestamps --previous > "$d/logs-previous-$po.txt" 2>&1
  done
  p "snapshot $1 saved in snap-$1; window stopped, stand left as it is"
  exit 1
}
run_arm() { # label overlay compress-percent
  p "arm $1 overlay=${2:-none} compress=$3"
  YARILO_ARM_TYPES="$TYPE" YARILO_ARM_LOGIN_MID=1 YARILO_ARM_OVERLAY="$2" YARILO_ARM_COMPRESS="$3" \
    bash "$HERE/ab-arm.sh" "$1" "$TAG" "$W" > "$W/arm-$1.out" 2>&1 || { p "arm $1 FAILED"; snap "$1"; }
  # An arm whose imaptest logged errors is not a cost figure.
  grep -E '^Error|BYE|Error:' "$W/ab-$1-$TYPE.log" > "$W/errors-$1.txt" 2>/dev/null || true
  p "arm $1 done, imaptest error lines: $(wc -l < "$W/errors-$1.txt" | tr -d ' ')"
}
. "$HERE/deploy.sh"

p "start image=$TAG type=$TYPE tooling=$(git -C "$REPO" rev-parse --short HEAD)"
run_arm N compress-off 0
run_arm M "" 0
run_arm C "" 100
bash "$HERE/compress-report.sh" "$W" "$TYPE" > "$W/report.txt" 2>&1 || p "report FAILED"
p "back to the stand's own values on $TAG"
mkdir -p "$W/deploy-back"
stand_deploy "$W/deploy-back" "$TAG" "$REPO/helm" -f "$REPO/helm_values/values-sandbox.yaml" > "$W/back.txt" 2>&1 || p "back FAILED"
stand_round_end || p "round void: containerd restarted"
p "done"
