#!/usr/bin/env bash
# What an NFS export gives two pods of this cluster, before any mail is on it:
# does the node mount it, is a lock of one pod refused in the other, have the
# two pods one attribute cache or two. Touches the namespace nfs-probe, two
# PersistentVolumes of that name and <export>/<subdir>/probe; no yarilo pod.
# It makes <export>/<subdir>/mail too, for helm_values/nfs-mail-sandbox.yaml.
#
# Usage (the pods run the image the backends run now):
#   CGO_ENABLED=0 GOOS=linux go build -o ~/bin/nfsprobe ./hack/stand/nfsprobe
#   KUBECONFIG=~/.kube/sbox.yaml NFS_SERVER=<ip> NFS_EXPORT=<path> bash hack/stand/nfs-probe.sh <out-dir>
#
# Everything but the two directories is removed at the end, also after a
# failure. The result is in <out-dir>/probe.txt.

set -u
OUT="${1:?output directory}"
SERVER="${NFS_SERVER:?address of the NFS server}"
EXPORT="${NFS_EXPORT:?exported path}"
SUB="${NFS_SUBDIR:-yarilo-stand}"
NS=nfs-probe
BIN="${NFSPROBE:-$(command -v nfsprobe)}"
[ -x "$BIN" ] || { echo "nfs-probe: no nfsprobe; build it as the usage says" >&2; exit 1; }
[ -e "$OUT" ] && { echo "nfs-probe: $OUT exists" >&2; exit 1; }
mkdir -p "$OUT"

IMAGE="$(kubectl --request-timeout=60s -n "${YARILO_NS:-yarilo-sb}" get sts yarilo-backend -o jsonpath='{.spec.template.spec.containers[0].image}')"
[ -n "$IMAGE" ] || { echo "nfs-probe: the backend image could not be read" >&2; exit 1; }
kube() { kubectl --request-timeout=60s "$@"; }
say() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$OUT/probe.txt"; }

kube get ns "$NS" > /dev/null 2>&1 && { echo "nfs-probe: namespace $NS exists; look at it first" >&2; exit 1; }

cleanup() {
  kube -n "$NS" get events --sort-by=.lastTimestamp > "$OUT/events.txt" 2>&1
  kube -n "$NS" get pods -o wide > "$OUT/pods.txt" 2>&1
  kube delete ns "$NS" --wait=true --timeout=50s > "$OUT/cleanup.txt" 2>&1
  kube delete pv "$NS-root" "$NS-shared" "$NS-own" --ignore-not-found --wait=true --timeout=50s >> "$OUT/cleanup.txt" 2>&1
  if kube get ns "$NS" > /dev/null 2>&1 || [ "$(kube get pv --no-headers 2>/dev/null | grep -c "^$NS-")" != 0 ]; then
    say "cleanup: NOT complete, see cleanup.txt"
  else
    say "cleanup: the pods, the volumes and the namespace are gone"
  fi
}

volume() { # name path extra-mount-option
  cat <<YAML
---
apiVersion: v1
kind: PersistentVolume
metadata: {name: $NS-$1}
spec:
  capacity: {storage: 1Gi}
  accessModes: [ReadWriteMany]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ""
  mountOptions: [vers=3, hard$3]
  claimRef: {namespace: $NS, name: $1}
  nfs: {server: $SERVER, path: $2}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: $1, namespace: $NS}
spec:
  accessModes: [ReadWriteMany]
  storageClassName: ""
  volumeName: $NS-$1
  resources: {requests: {storage: 1Gi}}
YAML
}

pod() { # name uid claim...
  local name=$1 uid=$2 c
  shift 2
  cat <<YAML
---
apiVersion: v1
kind: Pod
metadata: {name: $name, namespace: $NS}
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  securityContext: {runAsUser: $uid, runAsGroup: $uid}
  containers:
    - name: probe
      image: $IMAGE
      command: [/bin/sleep, "1800"]
      resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {memory: 128Mi}}
      volumeMounts:
        - {name: tmp, mountPath: /tmp}
YAML
  for c in "$@"; do echo "        - {name: $c, mountPath: /$c}"; done
  echo "  volumes:"
  echo "    - {name: tmp, emptyDir: {}}"
  for c in "$@"; do echo "    - {name: $c, persistentVolumeClaim: {claimName: $c}}"; done
}

ready() {
  kube -n "$NS" wait --for=condition=Ready "pod/$1" --timeout=55s > /dev/null 2>&1 &&
    kube -n "$NS" exec -i "$1" -- sh -c "cat > /tmp/nfsprobe && chmod +x /tmp/nfsprobe" < "$BIN" && return 0
  say "pod $1 did not start:"
  kube -n "$NS" get events --field-selector "involvedObject.name=$1" -o custom-columns=R:.reason,M:.message --no-headers | tail -5 | tee -a "$OUT/probe.txt"
  return 1
}
# No request timeout: a step may wait longer than the one of kube.
at() { local p=$1; shift; kubectl -n "$NS" exec "$p" -- /tmp/nfsprobe "$@" 2>&1; }

trap cleanup EXIT
say "start server=$SERVER export=$EXPORT subdir=$SUB image=$IMAGE"
kube create ns "$NS" > /dev/null || exit 1

{ volume root "$EXPORT" ""; pod setup 0 root; } | kube apply -f - > "$OUT/apply.txt" 2>&1 || { say "apply failed"; exit 1; }
ready setup || exit 1
say "root: $(at setup mounts /root)"
kube -n "$NS" exec setup -- sh -c "mkdir -p /root/$SUB/probe /root/$SUB/mail && chown 1000:1000 /root/$SUB /root/$SUB/probe /root/$SUB/mail && ls -ln /root/ && df -h /root | tail -1" 2>&1 | tee -a "$OUT/probe.txt"

{ volume shared "$EXPORT/$SUB/probe" ""; volume own "$EXPORT/$SUB/probe" ", nosharecache"; pod one 1000 shared own; pod two 1000 shared own; } |
  kube apply -f - >> "$OUT/apply.txt" 2>&1 || { say "apply failed"; exit 1; }
ready one || exit 1
ready two || exit 1

for d in shared own; do
  say "== $d"
  for p in one two; do say "$p: $(at $p mounts /$d)"; done
  say "write by uid 1000: $(at one owner /$d)"
  for m in flock fcntl; do
    kube -n "$NS" exec one -- sh -c "rm -f /tmp/held; nohup /tmp/nfsprobe hold $m /$d/lock-$m 10m > /tmp/held 2>&1 &"
    say "$m one: $(at one line /tmp/held "" 30s)"
    say "$m two, while one holds it: $(at two try $m /$d/lock-$m 0s)"
    kube -n "$NS" exec one -- pkill -f "hold $m"
    say "$m two, after the holder was killed: $(at two try $m /$d/lock-$m 30s)"
  done
  at one write "/$d/attr" 10 > /dev/null
  at one size "/$d/attr" > /dev/null
  kube -n "$NS" exec one -- sh -c "rm -f /tmp/seen; nohup /tmp/nfsprobe watch /$d/attr 20 90s > /tmp/seen 2>&1 &"
  say "attributes: one watches the size ($(at one line /tmp/seen "" 30s))"
  wrote=$(at two write "/$d/attr" 20)
  seen=$(at one line /tmp/seen seen 100s)
  say "attributes: two wrote at $wrote, the last old answer in one: $seen, later by $(awk -v w="$wrote" -v s="${seen#seen }" 'BEGIN { printf "%.2f", s - w }') s"
  at two write "/$d/gone" 4096 > /dev/null
  kube -n "$NS" exec one -- sh -c "rm -f /tmp/open; nohup /tmp/nfsprobe reader /$d/gone /tmp/go 60s > /tmp/open 2>&1 &"
  at one line /tmp/open open 30s > /dev/null
  say "unlink in two of a file open in one: $(at two unlink "/$d/gone")"
  kube -n "$NS" exec one -- touch /tmp/go
  say "one then reads it: $(at one line /tmp/open read 60s)"
  kube -n "$NS" exec one -- rm -f /tmp/go
done

for m in flock fcntl; do
  [ "$m" = flock ] || { { pod one 1000 shared own; } | kube apply -f - >> "$OUT/apply.txt" 2>&1; ready one || exit 1; }
  kube -n "$NS" exec one -- sh -c "nohup /tmp/nfsprobe hold $m /own/lock-$m 10m > /tmp/held 2>&1 &"
  say "$m one: $(at one line /tmp/held "" 30s)"
  say "$m two, before the delete: $(at two try $m /own/lock-$m 0s)"
  kube -n "$NS" delete pod one --grace-period=0 --force > /dev/null 2>&1
  say "$m two, pod one deleted with no grace: $(at two try $m /own/lock-$m 50s)"
done
kube -n "$NS" exec two -- sh -c 'rm -rf /own/*; ls -la /own' 2>&1 | tee -a "$OUT/probe.txt"
say "done"
