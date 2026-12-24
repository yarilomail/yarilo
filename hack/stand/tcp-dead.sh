#!/usr/bin/env bash
# How long the kernel keeps a TCP connection to a peer that went silent
# (yarilo#2988): builds hack/stand/tcpdead as a static binary and runs it once
# in a throwaway container. The container has its own network namespace, and
# tcpdead's DROP rules go on that namespace's lo only.
#
# Usage, on the runner:
#   bash hack/stand/tcp-dead.sh ~/windows/<name>
set -Eeuo pipefail
trap 'rc=$?; echo "tcp-dead: line $LINENO: $BASH_COMMAND exited $rc" >&2' ERR
OUT="${1:?output directory}"
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
TCPDEAD_IMAGE="${TCPDEAD_IMAGE:-alpine:3.25}"
TCPDEAD_RUN_LIMIT="${TCPDEAD_RUN_LIMIT:-240s}"
TCPDEAD_TOTAL_LIMIT="${TCPDEAD_TOTAL_LIMIT:-300s}"
TCPDEAD_CHECK_TIMEOUT="${TCPDEAD_CHECK_TIMEOUT:-2s}"

mkdir -p "$OUT"
(cd "$REPO" && CGO_ENABLED=0 GOOS=linux go build -trimpath -o "$OUT/tcpdead" ./hack/stand/tcpdead)
sum=$(sha256sum "$OUT/tcpdead" | cut -d' ' -f1)
echo "-- tooling: $(git -C "$REPO" log --oneline -1) image=$TCPDEAD_IMAGE tcpdead sha256=$sum run-limit=$TCPDEAD_RUN_LIMIT total-limit=$TCPDEAD_TOTAL_LIMIT check-timeout=$TCPDEAD_CHECK_TIMEOUT"
# Only the binary is mounted, read-only; NET_ADMIN and NET_RAW are what
# iptables needs inside the container's own namespace, nothing more.
docker run --rm --cap-add=NET_ADMIN --cap-add=NET_RAW \
  -v "$OUT/tcpdead:/tcpdead:ro" "$TCPDEAD_IMAGE" \
  sh -c "apk add --no-cache -q iptables && exec /tcpdead -run-limit=$TCPDEAD_RUN_LIMIT -total-limit=$TCPDEAD_TOTAL_LIMIT -check-timeout=$TCPDEAD_CHECK_TIMEOUT" |
  tee "$OUT/tcpdead.txt"
