# shellcheck shell=bash
# The stand's one rollout step, sourced by every script that deploys a tag.
#
#   stand_deploy <out-dir> <tag> <chart-dir> [helm args...]
#
# 1. A release left pending by a cut-off helm stops the step: clearing it is a
#    manual act, recorded in the run's row.
# 2. The images the release renders are pulled onto every node that runs its
#    pods, by a pod per node and image asking no CPU, before the upgrade: the
#    node never has room for an old and a new backend pod together, and a pull
#    the new pods waited on held a backend down for minutes (2026-11-19).
# 3. How many seconds each backend pod was not Ready during the upgrade goes to
#    <out-dir>/backend-downtime.txt, one "<pod> <seconds>" line each, and how
#    long the new pod waited to be scheduled and to be Ready to
#    <out-dir>/backend-pending.txt: a StatefulSet stops a pod before it starts
#    its successor, so part of the gap is the restart, part a wait for CPU.
# 4. The step opens a round. It does not start one that would run into the
#    node's update band (STAND_BAND, UTC, default 01:55-02:40, where the node's
#    apt-daily-upgrade restarts containerd): it waits the band out first. A
#    round is taken to last STAND_ROUND_MINUTES (45) at most.
# 5. Each node's containerd invocation goes to <out-dir>/containerd-start.txt.
#    The round ends at the next stand_deploy or at stand_round_end; if
#    containerd started again in between, the round is void: ROUND-VOID is
#    written beside it and the step that closes it fails. Every script that
#    deploys calls stand_round_end after its last round.
# 6. A backend pod left on an older revision and not Ready is replaced
#    (stand_replace_stale), with a "-- replaced" line.
#
# Expects NS and a kube() function (kubectl in the namespace); helm takes KCFG,
# else KUBECONFIG.

stand_deploy() {
  local out="$1" tag="$2" chart="$3"
  shift 3
  local status
  if [ -n "${STAND_ROUND_OPEN:-}" ]; then
    stand_round_end || return 1
  fi
  stand_band_wait
  mkdir -p "$out"
  stand_containerd_ids > "$out/containerd-start.txt" || {
    echo "stand_deploy: containerd's invocation on the nodes could not be read; the round would go unchecked" >&2
    return 1
  }
  STAND_ROUND_OPEN=$out
  status=$(helm --kubeconfig="${KCFG:-$KUBECONFIG}" history yarilo -n "$NS" --max 1 -o json 2>/dev/null | sed -n 's/.*"status":"\([a-z-]*\)".*/\1/p')
  case "$status" in
    pending-*)
      echo "stand_deploy: release yarilo is $status; a helm run was cut off. Clear it by hand and record it in the run's row." >&2
      return 1 ;;
  esac
  stand_prepull "$out" "$chart" "$@" --set image.tag="$tag" || return 1
  local lb_changed svc
  lb_changed=$(stand_lb_class_changed "$chart" "$@" --set image.tag="$tag") || return 1
  for svc in $lb_changed; do
    kube delete svc "$svc" --wait=true > /dev/null || { echo "stand_deploy: Service $svc could not be deleted" >&2; return 1; }
  done
  rm -f "$out/backend-downtime.txt"
  stand_watch_backend "$out/backend-downtime.txt" &
  local watcher=$! rc=0 i
  # Its first write comes after its trap: an upgrade that ends before then
  # would stop a watcher that leaves nothing behind.
  for i in $(seq 1 100); do [ -s "$out/backend-downtime.txt" ] && break; sleep 0.1; done
  local settled=1
  helm --kubeconfig="${KCFG:-$KUBECONFIG}" upgrade yarilo "$chart" -n "$NS" "$@" --set image.tag="$tag" --wait --timeout 10m > "$out/deploy.txt" 2>&1 || settled=0
  echo "-- Services deleted for a changed loadBalancerClass: $(echo ${lb_changed:-none})" | tee -a "$out/deploy.txt"
  kube rollout status sts/yarilo-backend --timeout=280s >> "$out/deploy.txt" 2>&1 || settled=0
  # helm's wait cannot pass over a stale pod; once it is replaced and all settled, the step has.
  STAND_REPLACED=
  stand_replace_stale "$out" || rc=1
  [ "$settled" = 1 ] || [ -n "$STAND_REPLACED" ] || rc=1
  stand_lmtp_gomaxprocs "$out" || rc=1
  # shellcheck disable=SC2086
  stand_ports_answer "$out" $lb_changed || rc=1
  kill "$watcher" 2>/dev/null
  wait "$watcher" 2>/dev/null
  stand_backend_pending > "$out/backend-pending.txt"
  echo "-- backend pods, seconds pending and to Ready: $(tr '\n' ' ' < "$out/backend-pending.txt")"
  if [ -s "$out/backend-downtime.txt" ]; then
    echo "-- backend not Ready during the rollout: $(tr '\n' ' ' < "$out/backend-downtime.txt")"
  else
    echo "-- backend not Ready during the rollout: unmeasured, the watcher wrote nothing" >&2
    rc=1
  fi
  return "$rc"
}

# stand_lb_class_changed names each Service whose spec.loadBalancerClass in the
# render differs from the live one: the field cannot change on a live Service,
# and a deploy across a change of it fails half applied. Only name and class
# leave the render; it carries Secrets.
stand_lb_class_changed() {
  local chart="$1" want have
  shift
  want=$(helm --kubeconfig="${KCFG:-$KUBECONFIG}" template yarilo "$chart" -n "$NS" "$@" | awk '
    function flush() { if (kind == "Service" && name != "") print name "\t" cls }
    /^---/ { flush(); kind = ""; name = ""; cls = ""; sect = ""; next }
    /^kind:/ { kind = $2; next }
    /^[a-zA-Z]/ { sect = $1; next }
    sect == "metadata:" && /^  name:/ && name == "" { name = $2; gsub(/"/, "", name); next }
    sect == "spec:" && /^  loadBalancerClass:/ { cls = $2; gsub(/"/, "", cls); next }
    END { flush() }
  '; exit "${PIPESTATUS[0]}") || { echo "stand_deploy: the chart did not render" >&2; return 1; }
  have=$(kube get svc -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.spec.loadBalancerClass}{"\n"}{end}') ||
    { echo "stand_deploy: the live Services could not be read" >&2; return 1; }
  awk -F'\t' 'FNR == NR { want[$1] = $2; next } ($1 in want) && want[$1] != $2 { print $1 }' \
    <(printf '%s\n' "$want") <(printf '%s\n' "$have")
}

# stand_ports_answer waits until every port of each Service made again answers
# on its address: a new Service answers later than the pods are Ready, and load
# before then counts as failed logins.
stand_ports_answer() {
  local out="$1" svc addrs ports a p deadline
  shift
  for svc in "$@"; do
    addrs=$(kube get svc "$svc" -o jsonpath='{.spec.externalIPs[*]} {.status.loadBalancer.ingress[*].ip}')
    ports=$(kube get svc "$svc" -o jsonpath='{.spec.ports[*].port}')
    [ -n "${addrs// /}" ] || { echo "stand_deploy: Service $svc has no address" >&2; return 1; }
    deadline=$(( $(date +%s) + ${YARILO_ARM_PORTS_WAIT:-300} ))
    for a in $addrs; do
      for p in $ports; do
        until timeout 3 bash -c "exec 9<>/dev/tcp/$a/$p" 2>/dev/null; do
          [ "$(date +%s)" -lt "$deadline" ] || { echo "stand_deploy: $svc $a:$p does not answer" >&2; return 1; }
          sleep 5
        done
        echo "-- $svc $a:$p answers" | tee -a "$out/deploy.txt"
      done
    done
  done
}

# stand_stale_backends prints "<pod> <revision> <update-revision>" for each
# backend pod a rollout left on an older revision and not Ready: an OrderedReady
# StatefulSet never replaces such a pod (#2129).
stand_stale_backends() {
  local want pods
  want=$(kube get sts yarilo-backend -o jsonpath='{.status.updateRevision}') || return 1
  [ -n "$want" ] || { echo "stand_deploy: the backend StatefulSet names no update revision" >&2; return 1; }
  pods=$(kube get pods -l app.kubernetes.io/component=backend -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.metadata.labels.controller-revision-hash}{" "}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}') || return 1
  awk -v want="$want" 'NF && $2 != want && $3 != "True" {print $1, $2, want}' <<< "$pods"
}

# stand_replace_stale deletes each stale backend pod and waits for its
# replacement; it succeeds when the backends and every Deployment settle then.
# With none stale it changes nothing.
stand_replace_stale() {
  local out="$1" stale pod rev want
  stale=$(stand_stale_backends) || return 1
  [ -n "$stale" ] || return 0
  while read -r pod rev want; do
    echo "-- replaced $pod: the rollout left it on revision $rev and not Ready, the StatefulSet is at $want"
    kube delete pod "$pod" --wait=false >> "$out/deploy.txt" 2>&1 || return 1
  done <<< "$stale"
  kube rollout status sts/yarilo-backend --timeout=280s >> "$out/deploy.txt" 2>&1 || return 1
  kube wait --for=condition=Available deployment --all --timeout=280s >> "$out/deploy.txt" 2>&1 || return 1
  stale=$(stand_stale_backends) || return 1
  [ -z "$stale" ] || { echo "stand_deploy: still stale after the replacement: $stale" >&2; return 1; }
  STAND_REPLACED=1
}

# stand_lmtp_gomaxprocs makes GOMAXPROCS in the yarilo-lmtp container what
# STAND_LMTP_GOMAXPROCS asks: set to it, or absent when it is empty. kubectl set
# env writes onto the live object, and helm upgrade keeps what it did not
# render, so an upgrade alone does not take it away. The spec as it stands
# afterwards goes to <out-dir>/lmtp-gomaxprocs.txt: "set N" or "absent".
lmtp_gomaxprocs_spec() {
  kube get sts yarilo-backend -o jsonpath='{.spec.template.spec.containers[?(@.name=="yarilo-lmtp")].env[?(@.name=="GOMAXPROCS")].value}' 2>/dev/null
}
stand_lmtp_gomaxprocs() {
  local out="$1" want="${STAND_LMTP_GOMAXPROCS:-}" have
  case "$want" in (*[!0-9]*) echo "stand_deploy: STAND_LMTP_GOMAXPROCS is not a number: $want" >&2; return 1 ;; esac
  have=$(lmtp_gomaxprocs_spec)
  if [ "$have" != "$want" ]; then
    if [ -n "$want" ]; then
      kube set env sts/yarilo-backend -c yarilo-lmtp GOMAXPROCS="$want" >> "$out/deploy.txt" 2>&1 || return 1
    else
      kube set env sts/yarilo-backend -c yarilo-lmtp GOMAXPROCS- >> "$out/deploy.txt" 2>&1 || return 1
    fi
    kube rollout status sts/yarilo-backend --timeout=600s >> "$out/deploy.txt" 2>&1 || return 1
  fi
  have=$(lmtp_gomaxprocs_spec)
  if [ "$have" != "$want" ]; then
    echo "stand_deploy: yarilo-lmtp GOMAXPROCS is '${have}', asked '${want}'" >&2
    return 1
  fi
  if [ -n "$have" ]; then echo "set $have"; else echo "absent"; fi > "$out/lmtp-gomaxprocs.txt"
  echo "-- yarilo-lmtp GOMAXPROCS in the StatefulSet: $(cat "$out/lmtp-gomaxprocs.txt")"
}

# stand_prepull pulls every image the release renders onto every node its pods
# run on, and removes the pods that did it.
stand_prepull() {
  local out="$1" chart="$2"
  shift 2
  local images nodes img node name i=0 rc=0 deadline phase why
  images=$(helm --kubeconfig="${KCFG:-$KUBECONFIG}" template yarilo "$chart" -n "$NS" "$@" 2>/dev/null | sed -n 's/^ *image: *"\{0,1\}\([^" ]*\)"\{0,1\}$/\1/p' | sort -u)
  nodes=$(kube get pods -l app.kubernetes.io/instance=yarilo -o jsonpath='{range .items[*]}{.spec.nodeName}{"\n"}{end}' | sort -u | grep .)
  [ -n "$images" ] || { echo "stand_prepull: the chart renders no image" >&2; return 1; }
  [ -n "$nodes" ] || { echo "stand_prepull: no node runs a yarilo pod" >&2; return 1; }
  : > "$out/prepull.txt"
  for node in $nodes; do
    for img in $images; do
      i=$((i + 1))
      name="yarilo-prepull-$i"
      kube delete pod "$name" --ignore-not-found --wait=true >/dev/null 2>&1
      kube apply -f - >/dev/null <<EOF || { rc=1; continue; }
apiVersion: v1
kind: Pod
metadata:
  name: $name
  labels: {app.kubernetes.io/name: yarilo-prepull}
spec:
  nodeName: $node
  restartPolicy: Never
  containers:
    - name: pull
      image: $img
      imagePullPolicy: IfNotPresent
      command: ["/bin/true"]
      resources: {requests: {cpu: "0", memory: "0"}}
EOF
      local start
      start=$(date +%s)
      deadline=$((start + 900))
      while :; do
        phase=$(kube get pod "$name" -o jsonpath='{.status.phase}' 2>/dev/null)
        why=$(kube get pod "$name" -o jsonpath='{.status.containerStatuses[0].state.waiting.reason}' 2>/dev/null)
        case "$phase:$why" in
          Succeeded:*|Failed:*) break ;;
          *:ErrImagePull|*:ImagePullBackOff|*:InvalidImageName)
            echo "stand_prepull: $img on $node: $why" >&2; rc=1; break ;;
        esac
        [ "$(date +%s)" -lt "$deadline" ] || { echo "stand_prepull: $img on $node not pulled in 15 min" >&2; rc=1; break; }
        sleep 2
      done
      echo "$node $img $phase $(( $(date +%s) - start ))s" >> "$out/prepull.txt"
      kube delete pod "$name" --ignore-not-found --wait=false >/dev/null 2>&1
    done
  done
  echo "-- prepulled: $(awk '{print $1, $4}' "$out/prepull.txt" | tr '\n' ' ')"
  return "$rc"
}

# stand_watch_backend counts, once a second until killed, the seconds each
# backend pod is not Ready; a pod that does not exist counts as not Ready.
# Plain arrays only: bash 3.2, a laptop's, has no associative ones.
stand_watch_backend() {
  local file="$1" replicas n ready prev now
  local -a pods=() down=()
  write() {
    : > "$file"
    for n in "${!pods[@]}"; do echo "${pods[n]} ${down[n]}" >> "$file"; done
  }
  # Ready to stop before anything else, and zeros written before the first
  # look: the step starts the upgrade only once this file is there.
  trap 'write; exit 0' TERM
  pods=(yarilo-backend-0) down=(0)
  write
  replicas=$(kube get sts yarilo-backend -o jsonpath='{.spec.replicas}' 2>/dev/null)
  for n in $(seq 0 $(( ${replicas:-1} - 1 ))); do pods[n]="yarilo-backend-$n"; down[n]=0; done
  write
  prev=$(date +%s)
  while :; do
    now=$(date +%s)
    for n in "${!pods[@]}"; do
      ready=$(kube get pod "${pods[n]}" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)
      # The time since the last look, not one per look: a look takes a while.
      [ "$ready" = "True" ] || down[n]=$(( ${down[n]} + now - prev ))
    done
    prev=$now
    sleep 1 &
    wait $!
  done
}

# stand_backend_pending prints "<pod> pending=<s> ready=<s>" for each backend
# pod: from its creation to being scheduled, and to being Ready.
stand_backend_pending() {
  kube get pods -l app.kubernetes.io/component=backend -o json | python3 -c '
import datetime, json, sys
t = lambda s: datetime.datetime.strptime(s, "%Y-%m-%dT%H:%M:%SZ")
for p in json.load(sys.stdin)["items"]:
    c = {k["type"]: k.get("lastTransitionTime") for k in p["status"].get("conditions", [])}
    made = t(p["metadata"]["creationTimestamp"])
    out = [p["metadata"]["name"]]
    for name, cond in (("pending", "PodScheduled"), ("ready", "Ready")):
        out.append("%s=%s" % (name, int((t(c[cond]) - made).total_seconds()) if c.get(cond) else "-"))
    print(" ".join(out))'
}

# stand_now_minutes prints the minutes since 00:00 UTC.
stand_now_minutes() {
  local hm
  hm=$(date -u +%H:%M)
  echo $(( 10#${hm%:*} * 60 + 10#${hm#*:} ))
}

# stand_band_wait returns once a round of STAND_ROUND_MINUTES started now ends
# before the update band, or the band is over. It waits between rounds, never
# inside one.
stand_band_wait() {
  local band="${STAND_BAND:-01:55-02:40}" len="${STAND_ROUND_MINUTES:-45}"
  local from=${band%-*} to=${band#*-} start end now
  start=$(( 10#${from%:*} * 60 + 10#${from#*:} ))
  end=$(( 10#${to%:*} * 60 + 10#${to#*:} ))
  while :; do
    now=$(stand_now_minutes)
    # A round started now would overlap the band if it starts before the band
    # ends and ends after the band starts, today or across midnight.
    if { [ "$now" -lt "$end" ] && [ $((now + len)) -gt "$start" ]; } ||
       [ $((now + len - 1440)) -gt "$start" ]; then
      echo "-- update band $band UTC: waiting before the round ($(date -u +%H:%M) UTC)"
      sleep "${STAND_BAND_POLL:-60}"
      continue
    fi
    return 0
  done
}

# stand_containerd_ids prints "<node> <containerd InvocationID>" for every
# node, read on the node by a debug pod that is removed afterwards.
stand_containerd_ids() {
  local node pod id k=(kubectl --kubeconfig="${KCFG:-$KUBECONFIG}" --request-timeout=60s)
  for node in $("${k[@]}" get nodes -o jsonpath='{.items[*].metadata.name}'); do
    # Not --attach: it can fall back to logs before the pod has run, and print
    # nothing. The pod is left to finish, then its log is read.
    pod=$("${k[@]}" -n default debug "node/$node" --profile=sysadmin --image=alpine:3.25 -- \
      chroot /host systemctl show -p InvocationID --value snap.microk8s.daemon-containerd 2>&1 |
      grep -Eo 'node-debugger-[a-z0-9.-]+' | head -1)
    id=
    if [ -n "$pod" ]; then
      "${k[@]}" -n default wait --for=jsonpath='{.status.phase}'=Succeeded "pod/$pod" --timeout=120s > /dev/null 2>&1
      id=$("${k[@]}" -n default logs "$pod" 2>/dev/null | grep -Eo '^[0-9a-f]{32}$' | head -1)
      "${k[@]}" -n default delete pod "$pod" --wait=false > /dev/null 2>&1
    fi
    [ -n "$id" ] || { echo "stand_containerd_ids: no containerd invocation read on $node" >&2; return 1; }
    echo "$node $id"
  done
}

# stand_round_end closes the open round: containerd must still be the
# invocation it was when the round started.
stand_round_end() {
  local out="${STAND_ROUND_OPEN:-}"
  [ -n "$out" ] || return 0
  STAND_ROUND_OPEN=
  stand_containerd_ids > "$out/containerd-end.txt" || {
    echo "stand_round_end: containerd could not be read after the round in $out; it is void" | tee "$out/ROUND-VOID" >&2
    return 1
  }
  if ! cmp -s "$out/containerd-start.txt" "$out/containerd-end.txt"; then
    echo "stand_round_end: containerd restarted during the round in $out; it is void ($(tr '\n' ' ' < "$out/containerd-start.txt")-> $(tr '\n' ' ' < "$out/containerd-end.txt"))" | tee "$out/ROUND-VOID" >&2
    return 1
  fi
  echo "-- containerd not restarted during the round: $(tr '\n' ' ' < "$out/containerd-end.txt")"
}
