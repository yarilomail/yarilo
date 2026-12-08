#!/usr/bin/env bash
# The MAILCRYPT window's keys: a one-time hybrid age key and the test key of
# the reference-format vector, as the Secret the mailcrypt overlays mount.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/mailcrypt-keys.sh create
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/mailcrypt-keys.sh rotate-add
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/mailcrypt-keys.sh rotate-drop
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/mailcrypt-keys.sh delete
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/mailcrypt-keys.sh server-create
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/mailcrypt-keys.sh server-delete
#     only when no pod mounts the key and the server, without it, reads every
#     message in every folder of the smoketest accounts
#
# rotate-add puts a new key beside the old one and makes it the one new mail is
# sealed to; rotate-drop leaves the new key alone (MAILCRYPT §13.10).
#
# The age key is made here, never printed, and lives only in the Secret: the
# temporary directory goes when the script ends, the Secret when the window
# does. A row or a PR names the key's type alone.

set -euo pipefail

NS="${YARILO_NS:-yarilo-sb}"
KCFG="${KUBECONFIG:-$HOME/.kube/config}"
SECRET=yarilo-mail-crypt-window
SERVER_SECRET=yarilo-mail-crypt-window-server
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
REF_KEY="$REPO/internal/mailcrypt/refstream/testdata/reference/X25519.pem"

kube() { kubectl --kubeconfig="$KCFG" -n "$NS" --request-timeout=60s "$@"; }

umask 077
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT

# newkey writes a new hybrid key to $1/private and its recipient to $1/public.
newkey() {
  if command -v age-keygen >/dev/null; then
    age-keygen -pq -o "$1/private" 2>/dev/null
    age-keygen -y "$1/private" > "$1/public"
  elif command -v go >/dev/null; then
    (cd "$REPO" && go run filippo.io/age/cmd/age-keygen -pq -o "$1/private" 2>/dev/null)
    (cd "$REPO" && go run filippo.io/age/cmd/age-keygen -y "$1/private") > "$1/public"
  else
    echo "mailcrypt-keys: neither age-keygen (1.3 or later) nor go is on PATH" >&2
    exit 1
  fi
  grep -q '^AGE-SECRET-KEY-PQ-' "$1/private" || { echo "mailcrypt-keys: no hybrid key was made" >&2; exit 1; }
  grep -q '^age1pq1' "$1/public" || { echo "mailcrypt-keys: no hybrid recipient was made" >&2; exit 1; }
}

# replace rewrites the Secret's public and private keys, the reference key kept.
replace() {
  kube get secret "$SECRET" -o jsonpath='{.data.reference\.pem}' | base64 -d > "$dir/reference.pem"
  kube create secret generic "$SECRET" --dry-run=client -o yaml \
    --from-file=public="$1" --from-file=private="$2" --from-file=reference.pem="$dir/reference.pem" |
    kube apply -f - >/dev/null
}

case "${1:?create, rotate-add, rotate-drop or delete}" in
  create)
    if kube get secret "$SECRET" >/dev/null 2>&1; then
      echo "mailcrypt-keys: Secret $SECRET is there already; delete it first, a window key is used once" >&2
      exit 1
    fi
    newkey "$dir"
    kube create secret generic "$SECRET" \
      --from-file=public="$dir/public" --from-file=private="$dir/private" \
      --from-file=reference.pem="$REF_KEY" >/dev/null
    echo "mailcrypt-keys: Secret $SECRET made: hybrid age key (mlkem768x25519), reference test key X25519"
    ;;
  rotate-add)
    kube get secret "$SECRET" -o jsonpath='{.data.private}' | base64 -d > "$dir/old"
    [ "$(grep -c '^AGE-SECRET-KEY-' "$dir/old")" = 1 ] || { echo "mailcrypt-keys: rotate-add wants a Secret holding one key" >&2; exit 1; }
    newkey "$dir"
    cat "$dir/old" "$dir/private" > "$dir/both"
    replace "$dir/public" "$dir/both"
    echo "mailcrypt-keys: Secret $SECRET holds the old key and a new hybrid key; new mail is sealed to the new one"
    ;;
  rotate-drop)
    kube get secret "$SECRET" -o jsonpath='{.data.private}' | base64 -d > "$dir/both"
    kube get secret "$SECRET" -o jsonpath='{.data.public}' | base64 -d > "$dir/public"
    [ "$(grep -c '^AGE-SECRET-KEY-' "$dir/both")" = 2 ] || { echo "mailcrypt-keys: rotate-drop wants a Secret holding two keys" >&2; exit 1; }
    grep '^AGE-SECRET-KEY-' "$dir/both" | tail -1 > "$dir/new"
    replace "$dir/public" "$dir/new"
    echo "mailcrypt-keys: Secret $SECRET holds the new key alone"
    ;;
  delete)
    # Only a key nothing still needs goes (reviewer, 2026-12-06): no pod
    # mounts it, so the server answers without it, and that server reads every
    # message in every folder of the smoketest accounts. Anything else and the
    # mail it sealed would stay unreadable for good.
    # The pods' Secrets read into a variable first: a kubectl that fails says
    # nothing about who mounts the key, so it keeps the key, and a pipe into
    # grep -q under pipefail could read a mount as none (docs-internal#391).
    if ! mounts=$(kube get pods -o jsonpath='{range .items[*]}{.spec.volumes[*].secret.secretName}{"\n"}{end}'); then
      echo "mailcrypt-keys: the pods' Secrets could not be read, so nothing says Secret $SECRET is unused. Kept." >&2
      exit 1
    fi
    if grep -qE "(^| )$SECRET( |$)" <<< "$mounts"; then
      echo "mailcrypt-keys: a pod still mounts Secret $SECRET; restore the stand's own values first. Kept." >&2
      exit 1
    fi
    if kube get secret "$SECRET" >/dev/null 2>&1; then
      . "$REPO/hack/stand/smoke-sealed.sh"
      SMOKE_EVIDENCE="$dir/smoke-evidence"
      if ! smoke_check > "$dir/check.txt" 2>&1; then
        echo "mailcrypt-keys: without the key the server cannot read every message of the smoketest accounts; Secret $SECRET kept:" >&2
        cat "$dir/check.txt" >&2
        exit 1
      fi
      cat "$dir/check.txt"
    fi
    kube delete secret "$SECRET" --ignore-not-found >/dev/null
    echo "mailcrypt-keys: Secret $SECRET deleted"
    ;;
  server-create)
    # The server key pair of the folder-key window: it wraps the user keys
    # under keys: folder, user_key: server.
    if kube get secret "$SERVER_SECRET" >/dev/null 2>&1; then
      echo "mailcrypt-keys: Secret $SERVER_SECRET is there already; delete it first, a window key is used once" >&2
      exit 1
    fi
    newkey "$dir"
    kube create secret generic "$SERVER_SECRET" \
      --from-file=public="$dir/public" --from-file=private="$dir/private" >/dev/null
    echo "mailcrypt-keys: Secret $SERVER_SECRET made: hybrid age key (mlkem768x25519)"
    ;;
  server-delete)
    # Only once no pod mounts it: the caller has the mail back in plaintext
    # and the stand on its own values first.
    if ! mounts=$(kube get pods -o jsonpath='{range .items[*]}{.spec.volumes[*].secret.secretName}{"\n"}{end}'); then
      echo "mailcrypt-keys: the pods' Secrets could not be read, so nothing says Secret $SERVER_SECRET is unused. Kept." >&2
      exit 1
    fi
    if grep -qE "(^| )$SERVER_SECRET( |$)" <<< "$mounts"; then
      echo "mailcrypt-keys: a pod still mounts Secret $SERVER_SECRET; restore the stand's own values first. Kept." >&2
      exit 1
    fi
    kube delete secret "$SERVER_SECRET" --ignore-not-found >/dev/null
    echo "mailcrypt-keys: Secret $SERVER_SECRET deleted"
    ;;
  *) echo "mailcrypt-keys: create, rotate-add, rotate-drop, delete, server-create or server-delete" >&2; exit 1 ;;
esac
