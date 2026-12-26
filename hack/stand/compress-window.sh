#!/usr/bin/env bash
# The COMPRESS window (#2883): three arms on one image, in one slot.
#   N  no multiplexed stream (compress_deflate off), imaptest plain
#   M  the multiplexed stream, imaptest plain
#   C  the multiplexed stream, imaptest sends COMPRESS DEFLATE on every connection
#   Cp (C prime) C again with the login pod's memory limit cut, from C's own
#      figure, so the memory guard crosses its line: NO [LIMIT], no OOM
# One storage type, since the question is the login pod's. Each arm reads the
# login path's metrics at 30 s and 60 s into the run, and compress-report.sh
# turns them into CPU per login, memory per compressed session and the guard's
# NO [LIMIT] count.
#
# Usage, on the runner; a login shell, since kubectl and helm live in ~/bin:
#   screen -dmS compress bash -lc 'cd ~/stand && KUBECONFIG=~/.kube/sbox.yaml \
#     bash hack/stand/compress-window.sh <image-tag> <out-dir> > <out-dir>.out 2>&1'

set -u
TAG="${1:?image tag}"
W="${2:?output directory}"
# Every command the arms call, checked before the window touches the stand: a
# shell without ~/bin on its PATH otherwise fails inside the first arm.
for c in kubectl helm git curl python3 timeout awk; do
  command -v "$c" > /dev/null || { echo "compress-window: $c is not on PATH ($PATH)" >&2; exit 1; }
done
NS="${YARILO_NS:-yarilo-sb}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
TYPE="${YARILO_COMPRESS_TYPE:-mdbox}"
export YARILO_ARM_COMMIT="${YARILO_ARM_COMMIT:-$(git -C "$REPO" rev-parse HEAD)}"
# imaptest from 0kaba0hub/imaptest yarilo-patches (2c25d579): upstream's client
# drops planned commands while COMPRESS is pending and never opens a folder in
# a compressed session, and stops after a refused COMPRESS (docs-internal#435,
# #439). Every arm takes the same build.
export YARILO_ARM_IMAPTEST_IMAGE="${YARILO_ARM_IMAPTEST_IMAGE:-ghcr.io/0kaba0hub/imaptest@sha256:9f1b3bee3edc39c380fcc7223bd07745e68f48fe4c9d20a4d661d9cb90ee8576}"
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
# restarts <file>: every imap-login container's restart count and last end.
restarts() {
  kube get pods --no-headers -o custom-columns='N:.metadata.name,R:.status.containerStatuses[*].restartCount,WHY:.status.containerStatuses[*].lastState.terminated.reason' |
    awk '$1 ~ /^yarilo-imap-login-/' > "$1"
}
run_arm() { # label overlay compress-percent
  p "arm $1 overlay=${2:-none} compress=$3"
  restarts "$W/restarts-$1-before.txt"
  YARILO_ARM_OVERLAY_FILE="${YARILO_ARM_OVERLAY_FILE:-}" YARILO_ARM_TYPES="$TYPE" YARILO_ARM_LOGIN_MID=1 YARILO_ARM_LOGIN_SAMPLE="${YARILO_ARM_LOGIN_SAMPLE:-5}" YARILO_ARM_OVERLAY="$2" YARILO_ARM_COMPRESS="$3" \
    bash "$HERE/ab-arm.sh" "$1" "$TAG" "$W" > "$W/arm-$1.out" 2>&1 || { p "arm $1 FAILED"; snap "$1"; }
  # An arm whose imaptest logged errors is not a cost figure.
  grep -E '^Error|BYE|Error:' "$W/ab-$1-$TYPE.log" > "$W/errors-$1.txt" 2>/dev/null || true
  restarts "$W/restarts-$1-after.txt"
  p "arm $1 done, imaptest error lines: $(wc -l < "$W/errors-$1.txt" | tr -d ' ')"
}
. "$HERE/deploy.sh"

p "start image=$TAG type=$TYPE tooling=$(git -C "$REPO" rev-parse --short HEAD) imaptest=$YARILO_ARM_IMAPTEST_IMAGE"
# ARMS picks the arms, in this order: a repeat of C and Cp leaves N and M to
# the window they ran in.
ARMS=" ${YARILO_COMPRESS_ARMS:-N M C Cp} "
has() { case "$ARMS" in *" $1 "*) return 0 ;; esac; return 1; }
has N && run_arm N compress-off 0
has M && run_arm M "" 0
has C && run_arm C "" 100
# finish: the report, then the stand back on its own values.
finish() {
  bash "$HERE/compress-report.sh" "$W" "$TYPE" > "$W/report.txt" 2>&1 || p "report FAILED"
  p "back to the stand's own values on $TAG"
  mkdir -p "$W/deploy-back"
  local back_rc=0
  stand_deploy "$W/deploy-back" "$TAG" "$REPO/helm" -f "$REPO/helm_values/values-sandbox.yaml" > "$W/back.txt" 2>&1 || { p "back FAILED"; back_rc=1; }
  stand_round_end || p "round void: containerd restarted"
  p "done"
  # A stand not back on its values is a red step for the chain that runs next (#3025).
  return "$back_rc"
}
has Cp || { finish; exit; }

# Cp's limit: the guard's line (the share of GOMEMLIMIT, itself 90 % of the
# container limit) set at CPRIME_FACTOR of the most C held on one pod, so the
# guard crosses it while the runtime still has room under the kernel's limit.
SHARE="${YARILO_COMPRESS_SHARE:-0.8}"
FACTOR="${YARILO_COMPRESS_CPRIME_FACTOR:-0.85}"
held=$(for f in "$W"/loginmetrics-C-"$TYPE"-mid30-yarilo-imap-login-*.txt "$W"/loginmetrics-C-"$TYPE"-mid60-yarilo-imap-login-*.txt \
    "$W"/loginmetrics-C-"$TYPE"-s[0-9][0-9][0-9]-yarilo-imap-login-*.txt; do
  [ -f "$f" ] && awk '$1 == "go_memstats_sys_bytes" { s = $2 } $1 == "go_memstats_heap_released_bytes" { r = $2 } END { printf "%.0f\n", s - r }' "$f"
done | sort -n | tail -1)
[ -n "$held" ] && [ "$held" -gt 0 ] || { p "no held figure from arm C"; snap C; }
limit=$(awk -v h="$held" -v f="$FACTOR" -v s="$SHARE" 'BEGIN { printf "%d", h * f / (s * 0.9) / 1048576 }')
# A limit given outright wins: the derived one can put the guard's line under
# what the pod holds before any session compresses, and then every COMPRESS
# is refused and the arm shows no share.
if [ -n "${YARILO_COMPRESS_CPRIME_LIMIT_MIB:-}" ]; then
  p "arm C held at most $((held / 1048576))Mi on one pod; derived Cp limit ${limit}Mi, given ${YARILO_COMPRESS_CPRIME_LIMIT_MIB}Mi"
  limit=$YARILO_COMPRESS_CPRIME_LIMIT_MIB
else
  p "arm C held at most $((held / 1048576))Mi on one pod; Cp limit ${limit}Mi"
fi
cat > "$W/values-login-memory.yaml" <<YAML
# Written by compress-window.sh from arm C: held ${held} bytes, factor ${FACTOR}, share ${SHARE}.
components:
  imapLogin:
    resources:
      requests:
        memory: $([ "$limit" -lt 128 ] && echo "$limit" || echo 128)Mi
      limits:
        memory: ${limit}Mi
YAML
echo "$limit" > "$W/cprime-limit-mib.txt"
YARILO_ARM_OVERLAY_FILE="$W/values-login-memory.yaml" run_arm Cp login-memory 100
finish
