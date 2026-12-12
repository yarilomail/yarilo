#!/usr/bin/env bash
# live-check.sh: whether the live release is what the chart renders for the
# values it names, without ever reading a Secret.
#
#     NS=yarilo-sb bash hack/stand/live-check.sh <tag> <chart-dir> [helm args...]
#
# Both sides go through drop_secrets before anything is kept: a Secret's
# document is discarded in the pipe, so no key, token or password reaches a
# file, the terminal or a report. Secrets are compared by name alone. Only the
# kind and name of an object that differs are printed, never its content.
# Exit 0 when every object matches, 1 when one differs, 2 on a tool failure.
set -euo pipefail

NS="${NS:-yarilo-sb}"
KCFG="${KCFG:-${KUBECONFIG:-$HOME/.kube/config}}"
[ $# -ge 2 ] || { echo "usage: live-check.sh <tag> <chart-dir> [helm args...]" >&2; exit 2; }
TAG="$1" CHART="$2"; shift 2

# drop_secrets reads a manifest stream and writes it back without any Secret
# document; the kind is read from the document's own top-level line.
drop_secrets() {
  awk '
    function flush() { if (doc != "" && !secret) printf "---\n%s", doc; doc = ""; secret = 0 }
    /^---/ { flush(); next }
    /^kind:[ \t]*Secret[ \t]*$/ { secret = 1 }
    { doc = doc $0 "\n" }
    END { flush() }'
}

# secret_names lists the Secrets of a stream as kind/name lines, from the
# metadata name alone.
secret_names() {
  awk '
    function flush() { if (secret && name != "") print "Secret/" name; secret = 0; name = ""; meta = 0 }
    /^---/ { flush(); next }
    /^kind:[ \t]*Secret[ \t]*$/ { secret = 1 }
    /^metadata:/ { meta = 1; next }
    meta && /^  name:/ { if (name == "") { name = $2; gsub(/"/, "", name) } }
    /^[a-zA-Z]/ { meta = ($0 ~ /^metadata:/) }
    END { flush() }' | sort
}

# split_objects writes each document of a stream to <dir>/<Kind>_<name>, with
# comments and blank lines gone: helm template and helm get manifest differ
# in those alone.
split_objects() {
  awk -v dir="$1" '
    function flush() {
      if (doc != "" && kind != "" && name != "") { f = dir "/" kind "_" name; printf "%s", doc > f; close(f) }
      doc = ""; kind = ""; name = ""; meta = 0 }
    /^---/ { flush(); next }
    /^[ \t]*#/ || /^[ \t]*$/ { next }
    /^kind:/ { kind = $2 }
    /^metadata:/ { meta = 1 }
    meta && /^  name:/ { if (name == "") { name = $2; gsub(/"/, "", name) } }
    /^[a-zA-Z]/ && !/^metadata:/ { meta = 0 }
    { doc = doc $0 "\n" }
    END { flush() }'
}

work=$(umask 077; mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/live" "$work/want"

live=$(helm --kubeconfig="$KCFG" get manifest yarilo -n "$NS") || { echo "live-check: helm get manifest failed" >&2; exit 2; }
want=$(helm --kubeconfig="$KCFG" template yarilo "$CHART" -n "$NS" "$@" --set image.tag="$TAG") || { echo "live-check: helm template failed" >&2; exit 2; }

printf '%s\n' "$live" | secret_names > "$work/live-secrets"
printf '%s\n' "$want" | secret_names > "$work/want-secrets"
printf '%s\n' "$live" | drop_secrets | split_objects "$work/live"
printf '%s\n' "$want" | drop_secrets | split_objects "$work/want"
unset live want

rc=0
while read -r what; do
  case "$what" in
    "< "*) echo "only in the chart: ${what#< }"; rc=1 ;;
    "> "*) echo "only live: ${what#> }"; rc=1 ;;
  esac
done < <(diff "$work/want-secrets" "$work/live-secrets" || true)
for f in "$work"/want/* "$work"/live/*; do
  [ -e "$f" ] || continue
  o=${f##*/}
  case "$f" in
    "$work"/want/*) [ -e "$work/live/$o" ] || { echo "only in the chart: ${o/_//}"; rc=1; continue; }
                    cmp -s "$f" "$work/live/$o" || { echo "differs: ${o/_//}"; rc=1; } ;;
    *) [ -e "$work/want/$o" ] || { echo "only live: ${o/_//}"; rc=1; } ;;
  esac
done
n=$(find "$work/live" -type f | wc -l | tr -d ' ')
s=$(wc -l < "$work/live-secrets" | tr -d ' ')
if [ "$rc" = 0 ]; then
  echo "live-check: $n objects and $s Secret names match the chart at $TAG"
else
  echo "live-check: the live release differs from the chart at $TAG (Secrets compared by name only)"
fi
exit "$rc"
