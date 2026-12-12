#!/usr/bin/env bash
# Installs or updates the stand's mail trap (mailtrap.yaml) on a yarilo image
# tag, and waits for it. It can be run again.
#
# Usage: KUBECONFIG=~/.kube/ihorru-sbox-nc.yaml bash hack/sandbox/mailtrap-apply.sh <image tag>

set -Eeuo pipefail

TAG="${1:?image tag, e.g. 2.4.9-dev.2210}"
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
IMAGE="${YARILO_IMAGE_REPO:-ghcr.io/yarilomail/yarilo}:$TAG"

sed "s|image: IMAGE|image: $IMAGE|" "$DIR/mailtrap.yaml" | kubectl apply -f -
kubectl -n ext-trap rollout status deploy/mailtrap --timeout=300s
ip=$(kubectl -n ext-trap get svc mailtrap -o jsonpath='{.spec.clusterIP}')
echo "mailtrap: $IMAGE on $ip; mx.ext.test in stand-dns/test.db must say the same"
