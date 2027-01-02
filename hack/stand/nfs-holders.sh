#!/usr/bin/env bash
# Names who holds the .nfs files of the mail volume (#3152): an NFS client
# keeps a file deleted while open as .nfsXXXX until it is closed, and the
# directory does not go before that. Looks at the open and the mapped files of every
# container of every running pod that mounts the claim, each NFS_HOLDERS_EVERY seconds for <seconds>, and writes
# a line when a container's list changes:
#   <UTC time> <pod> <container> <file>...    "-" when it holds none
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/nfs-holders.sh <seconds> <out-file>
#
# Exit 2: a container could not be watched to the end, so its silence is no answer.

set -u
SECS="${1:?seconds}"
OUT="${2:?output file}"
NS="${YARILO_NS:-yarilo-sb}"
EVERY="${NFS_HOLDERS_EVERY:-1}"
CLAIM="${NFS_CLAIM:-yarilo-mail-nfs}"
kube() { kubectl -n "$NS" "$@"; }

# Runs in the container; ends with a line "end" the caller looks for.
# shellcheck disable=SC2016
WATCH='end=$(($(date +%s) + $1)); last=-
while [ "$(date +%s)" -lt "$end" ]; do
  now=$({ ls -l /proc/[0-9]*/fd; cat /proc/[0-9]*/maps; } 2>/dev/null | sed -n "s/.* \(\/.*\/\.nfs[^ ]*\).*/\1/p" | sort -u | tr "\n" " ")
  [ "${now:--}" = "$last" ] || { echo "$(date -u +%FT%TZ) $2 $3 ${now:--}"; last=${now:--}; }
  sleep "$4"
done
echo end'

dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
pids=()
names=()
# One line a pod: its name, then its claims.
for p in $(kube get pods --field-selector=status.phase=Running -o jsonpath='{range .items[*]}{.metadata.name}{range .spec.volumes[*]}{" "}{.persistentVolumeClaim.claimName}{end}{"\n"}{end}' |
  awk -v c="$CLAIM" '{ for (i = 2; i <= NF; i++) if ($i == c) { print $1; break } }'); do
  for c in $(kube get pod "$p" -o jsonpath='{.spec.containers[*].name}'); do
    kube exec "$p" -c "$c" -- sh -c "$WATCH" sh "$SECS" "$p" "$c" "$EVERY" < /dev/null > "$dir/$p.$c" 2> "$dir/$p.$c.err" &
    pids+=($!)
    names+=("$p.$c")
  done
done
[ "${#pids[@]}" -gt 0 ] || { echo "nfs-holders: no running pod mounts $CLAIM" >&2; exit 2; }
wait "${pids[@]}"
rc=0
: > "$OUT"
for n in "${names[@]}"; do
  [ "$(tail -1 "$dir/$n")" = end ] || { echo "nfs-holders: $n was not watched to the end: $(tail -1 "$dir/$n.err")" >&2; rc=2; }
  grep -v '^end$' "$dir/$n" >> "$OUT"
done
sort -o "$OUT" "$OUT"
echo "nfs-holders: watched ${names[*]}"
echo "nfs-holders: ${#names[@]} containers, $(grep -cv -- ' -$' "$OUT") times one held .nfs files"
exit "$rc"
