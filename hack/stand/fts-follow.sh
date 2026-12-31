#!/usr/bin/env bash
# Keeps the yarilo-fts log of every backend pod from the start of a session
# (#3116). kube logs serves only a container's current log file; on debug the
# kubelet rotates it every few seconds. Start it before accept.sh, stop it
# after the last scenario, and give the directory to survival-imap.sh as
# SURV_FTS_LOGS.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/fts-follow.sh start ~/windows/<name>/fts
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/fts-follow.sh stop ~/windows/<name>/fts
set -Eeuo pipefail
NS="${YARILO_NS:-yarilo-sb}"
export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/config}"
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=hack/stand/survival-lib.sh
. "$REPO/hack/stand/survival-lib.sh"
case "${1:-}" in
  start) fts_follow_start "${2:?directory}" ;;
  stop) fts_follow_stop "${2:?directory}" 10 ;;
  *) echo "usage: fts-follow.sh start|stop <directory>" >&2; exit 2 ;;
esac
