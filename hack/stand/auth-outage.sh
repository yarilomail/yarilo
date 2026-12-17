#!/usr/bin/env bash
# The auth outage run (#2909, docs-internal#466 section 5): the auth pods lose
# the passdb/userdb database for six minutes, and the run counts what the
# cache answered meanwhile.
#
#   1. A probe pod shows that the stand's network enforces a NetworkPolicy:
#      the database reachable before the policy, not with it, Redis and DNS
#      reachable with it.
#   2. The stand goes on the image with the auth-outage overlay: entries live
#      60 s and answer an outage 180 s more. The auth cache is flushed after
#      the deploy: an entry keeps the lifetimes it was stored with, and the
#      cache in Redis outlives the deploy.
#   3. Load: imaptest on the three storage types' accounts, for the whole run.
#      Two probers log in account by account and print each result: the warm
#      set from the start, the cold set (never logged in before) from the cut.
#   4. Two minutes warm, the policy in for six, out for two more. The policy
#      stops new connections only: right after it, a privileged pod on the
#      auth pods' node deletes the conntrack entries of their connections to
#      the database port, so the pool's open connections stop too. If neither
#      the outage counter nor the skip counter moves within 30 s, the policy
#      is deleted and the run stops. Every 30 s the auth pods' outage answers
#      by result, their skipped lookups, their passdb calls by driver and
#      result (ok, fail and next are the database's answers, error is none)
#      and their CPU. yarilo-auth logs at debug for the run; before the stand
#      goes back, the lines of logins answered from an expired entry are kept,
#      time, kind, user, mechanism or service only.
#   5. Return: the policy deleted, one login of an account no run used (it
#      can only go through the database), the stand on its own values, the
#      auth cache flushed again so no entry of the run's lifetimes is left. A
#      return step that fails stops the run with the stand as it is.
#
# Each prober line is "<epoch> <account> <set> <result> <ms>", the result OK, TEMP
# (NO [UNAVAILABLE], the auth server's temp_fail), REFUSED
# (NO [AUTHENTICATIONFAILED]) or ERR<curl exit>, ms the login's time. A prober never prints what it
# sent; the password reaches it from the Secret, never through this script.
#
# Usage, on the runner; a login shell, since kubectl and helm live in ~/bin:
#   screen -dmS outage bash -lc 'cd ~/stand && KUBECONFIG=~/.kube/sbox.yaml \
#     bash hack/stand/auth-outage.sh <image-tag> <out-dir> > <out-dir>.out 2>&1'

set -u
TAG="${1:?image tag}"
W="${2:?output directory}"
for c in kubectl helm git awk sed timeout python3; do
  command -v "$c" > /dev/null || { echo "auth-outage: $c is not on PATH ($PATH)" >&2; exit 1; }
done
NS="${YARILO_NS:-yarilo-sb}"
DB_NS="${YARILO_OUTAGE_DB_NS:-db}"
DB_ADDR="${YARILO_OUTAGE_DB_ADDR:-mysql.db.svc.cluster.local}"
DB_PORT="${YARILO_OUTAGE_DB_PORT:-3306}"
REDIS_ADDR="${YARILO_OUTAGE_REDIS_ADDR:-valkey.redis.svc.cluster.local}"
WARM_SECS="${YARILO_OUTAGE_WARM_SECS:-120}"
CUT_SECS="${YARILO_OUTAGE_CUT_SECS:-360}"
AFTER_SECS="${YARILO_OUTAGE_AFTER_SECS:-120}"
EVERY="${YARILO_OUTAGE_EVERY:-30}"
# Small images, the current alpine as everywhere on the stand; curl is added
# at the prober's start.
PROBE_IMAGE="${YARILO_OUTAGE_PROBE_IMAGE:-alpine:3.25}"
LOGIN_HOST="yarilo-imap-login.$NS.svc.cluster.local"
# Accounts by storage type: mdbox u1-50@d00001, maildir u51-100@d00002, sdbox
# u101-150@d00003. imaptest takes 1-20 of each as accept does; the probers take
# sets no other stand tool logs into.
WARM="u31@d00001.test u32@d00001.test u33@d00001.test u81@d00002.test u82@d00002.test u83@d00002.test u131@d00003.test u132@d00003.test u133@d00003.test"
COLD="u36@d00001.test u37@d00001.test u38@d00001.test u86@d00002.test u87@d00002.test u88@d00002.test u136@d00003.test u137@d00003.test u138@d00003.test"
THROUGH_DB="${YARILO_OUTAGE_THROUGH_DB:-u139@d00003.test}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
[ -e "$W" ] && { echo "auth-outage: $W exists; a run never writes over another's evidence" >&2; exit 1; }
mkdir -p "$W"
cd "$REPO" || exit 1
git -C "$REPO" diff --quiet HEAD || { echo "auth-outage: the checkout is not clean" >&2; exit 1; }

kube() { kubectl -n "$NS" --request-timeout=60s "$@"; }
p() { echo "$(date -u +%H:%M:%S) $*" | tee -a "$W/progress.txt"; }
stop() { p "STOP: $*; the stand is left as it is"; exit 1; }
. "$HERE/deploy.sh"

# flush_auth_cache drops every auth cache entry, through a backend's API
# container; the output goes to $1.
flush_auth_cache() {
  kube exec yarilo-backend-0 -c yarilo-backend-api -- yarctl auth cache flush > "$1" 2>&1
}

# policy <name> <label-key> <label-value>: egress from the selected pods to
# anything but the database port in the database's namespace.
policy() {
  cat <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: $1
  namespace: $NS
spec:
  podSelector:
    matchLabels:
      $2: "$3"
  policyTypes: [Egress]
  egress:
  - to:
    - namespaceSelector:
        matchExpressions:
        - {key: kubernetes.io/metadata.name, operator: NotIn, values: [$DB_NS]}
  - to:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: $DB_NS
    ports:
    - {protocol: TCP, port: 1, endPort: $((DB_PORT - 1))}
    - {protocol: TCP, port: $((DB_PORT + 1)), endPort: 65535}
    - {protocol: UDP, port: 1, endPort: 65535}
YAML
}

# reach <pod> <host> <port>: 0 if a TCP connection opens within 3 s.
reach() { kube exec "$1" -- nc -z -w 3 "$2" "$3" > /dev/null 2>&1; }

# 1. The network enforces the policy, on a pod of its own.
p "start image=$TAG tooling=$(git -C "$REPO" rev-parse --short HEAD) warm=${WARM_SECS}s cut=${CUT_SECS}s after=${AFTER_SECS}s"
kube get networkpolicy -o wide > "$W/networkpolicies-before.txt" 2>&1
kube run auth-outage-netcheck --image="$PROBE_IMAGE" --restart=Never --labels=yarilo-outage-netcheck=1 \
  --command -- sleep 600 > /dev/null || stop "the network check pod was not created"
kube wait --for=condition=Ready pod/auth-outage-netcheck --timeout=120s > /dev/null || stop "the network check pod is not Ready"
netcheck() {
  local want="$1" host="$2" port="$3" got=closed
  reach auth-outage-netcheck "$host" "$port" && got=open
  p "netcheck $4: $host:$port $got (want $want)"
  [ "$got" = "$want" ]
}
ok=1
netcheck open "$DB_ADDR" "$DB_PORT" "no policy" || ok=0
policy auth-outage-netcheck yarilo-outage-netcheck 1 > "$W/policy-netcheck.yaml"
kube apply -f "$W/policy-netcheck.yaml" > /dev/null || ok=0
sleep 5
netcheck closed "$DB_ADDR" "$DB_PORT" "policy in" || ok=0
netcheck open "$REDIS_ADDR" 6379 "policy in" || ok=0
kube exec auth-outage-netcheck -- nslookup "$DB_ADDR" > "$W/netcheck-dns.txt" 2>&1 || ok=0
kube delete networkpolicy auth-outage-netcheck --ignore-not-found > /dev/null
kube delete pod auth-outage-netcheck --ignore-not-found --wait=false > /dev/null
[ "$ok" = 1 ] || stop "the stand's network does not enforce the policy as the run needs"
p "the network enforces the policy"

# The conntrack pod, on the node of the auth pods: the policy alone leaves
# the pool's open connections working until the pool retires them (300 s).
auth_nodes() {
  kube get pods -l app.kubernetes.io/component=auth \
    -o go-template='{{range .items}}{{if not .metadata.deletionTimestamp}}{{.spec.nodeName}}{{"\n"}}{{end}}{{end}}' | sort -u
}
NODE=$(auth_nodes)
[ "$(wc -l <<< "$NODE")" = 1 ] && [ -n "$NODE" ] || stop "the auth pods are not on one node ($NODE); the conntrack pod covers one"
kube apply -f - > /dev/null <<YAML || stop "the conntrack pod was not created"
apiVersion: v1
kind: Pod
metadata:
  name: auth-outage-ct
  namespace: $NS
spec:
  restartPolicy: Never
  nodeName: $NODE
  hostNetwork: true
  containers:
  - name: ct
    image: $PROBE_IMAGE
    securityContext: {privileged: true}
    command: [sh, -c, "apk add -q --no-cache conntrack-tools > /dev/null && sleep 1800"]
YAML
kube wait --for=condition=Ready pod/auth-outage-ct --timeout=120s > /dev/null || stop "the conntrack pod is not Ready"
for _ in $(seq 1 24); do
  kube exec auth-outage-ct -- conntrack -C > "$W/conntrack-count.txt" 2>&1 && break
  sleep 5
done
grep -qE '^[0-9]+$' "$W/conntrack-count.txt" || stop "conntrack does not work in the conntrack pod: $(head -1 "$W/conntrack-count.txt")"
p "conntrack pod on $NODE: $(cat "$W/conntrack-count.txt") entries on the node"

# 2. The image with the overlay.
p "deploy $TAG with the auth-outage overlay"
stand_deploy "$W/deploy" "$TAG" "$REPO/helm" -f "$REPO/helm_values/values-sandbox.yaml" \
  -f "$REPO/helm_values/values-sandbox-auth-outage.yaml" > "$W/deploy.txt" 2>&1 || stop "the deploy failed"
kube rollout status deploy/yarilo-auth --timeout=180s > /dev/null || stop "yarilo-auth did not roll out"
cm=$(kube get configmap -o go-template='{{range .items}}{{range $k, $v := .data}}{{$v}}{{"\n"}}{{end}}{{end}}')
grep -qE '^ +auth_cache_ttl: 60$' <<< "$cm" && grep -qE '^ +auth_cache_outage_ttl: 180$' <<< "$cm" ||
  stop "the rendered config does not carry auth_cache_ttl 60 and auth_cache_outage_ttl 180"
unset cm
flush_auth_cache "$W/flush.txt" || stop "the auth cache flush after the deploy failed: $(tail -1 "$W/flush.txt")"
p "auth cache flushed: $(tail -1 "$W/flush.txt")"
AUTH_PODS=$(kube get pods -l app.kubernetes.io/component=auth \
  -o go-template='{{range .items}}{{if not .metadata.deletionTimestamp}}{{.metadata.name}} {{end}}{{end}}')
[ -n "$AUTH_PODS" ] || stop "no auth pod"
[ "$(auth_nodes)" = "$NODE" ] || stop "the auth pods moved off $NODE in the deploy"
AUTH_IPS=$(kube get pods -l app.kubernetes.io/component=auth \
  -o go-template='{{range .items}}{{if not .metadata.deletionTimestamp}}{{.status.podIP}} {{end}}{{end}}')
p "auth pods: $AUTH_PODS ($AUTH_IPS) on $NODE"

# The sampler: every EVERY s, each auth pod's outage counter and CPU.
sample() {
  local t pod
  while [ ! -e "$W/sampler.stop" ]; do
    t=$(date +%s)
    for pod in $AUTH_PODS; do
      kubectl --request-timeout=20s get --raw "/api/v1/namespaces/$NS/pods/$pod:8080/proxy/metrics" 2>/dev/null |
        awk -v t="$t" -v pod="$pod" '/^yarilo_auth_cache_outage_answers_total\{|^yarilo_auth_backend_unreachable_skips_total\{|^yarilo_auth_passdb_seconds_count\{|^process_cpu_seconds_total / { print t, pod, $1, $2 }' >> "$W/samples.txt"
    done
    sleep "$EVERY"
  done
}

# moved: the auth pods' outage answers and skipped lookups, summed.
moved() {
  local pod
  for pod in $AUTH_PODS; do
    kubectl --request-timeout=20s get --raw "/api/v1/namespaces/$NS/pods/$pod:8080/proxy/metrics" 2>/dev/null
  done | awk '/^yarilo_auth_cache_outage_answers_total\{|^yarilo_auth_backend_unreachable_skips_total\{/ { s += $2 } END { printf "%d\n", s }'
}

# prober <name> <set> <accounts>: a pod logging in each account in turn.
prober() {
  cat <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: $1
  namespace: $NS
  labels: {yarilo-outage-prober: "$2"}
spec:
  restartPolicy: Never
  containers:
  - name: prober
    image: $PROBE_IMAGE
    env:
    - name: SANDBOX_PASSWORD
      valueFrom: {secretKeyRef: {name: sandbox-test-account, key: password}}
    - {name: ACCOUNTS, value: "$3"}
    - {name: SET, value: "$2"}
    - {name: HOST, value: "$LOGIN_HOST"}
    command: [sh, -c]
    args:
    - |
      apk add -q --no-cache curl > /dev/null || exit 1
      # /tmp/login <account>: one IMAP login. The credentials reach curl as a
      # config on its stdin, never as an argument: a process's arguments are
      # visible to ps on its node.
      cat > /tmp/login <<'EOS'
      #!/bin/sh
      pw=\$(printf '%s' "\$SANDBOX_PASSWORD" | sed 's/[\\\\"]/\\\\&/g')
      printf 'user = "%s:%s"\\n' "\$1" "\$pw" | curl -K - -sv --max-time 30 "imap://\$HOST:143/" -X NOOP
      EOS
      chmod 700 /tmp/login
      up() { cut -d' ' -f1 /proc/uptime; }
      one() {
        t0=\$(up)
        out=\$(/tmp/login "\$1" 2>&1)
        rc=\$?
        ms=\$(awk -v a="\$t0" -v b="\$(up)" 'BEGIN { printf "%d", (b - a) * 1000 }')
        if [ "\$rc" = 0 ]; then r=OK
        elif printf '%s\n' "\$out" | grep -q 'NO \[UNAVAILABLE\]'; then r=TEMP
        elif printf '%s\n' "\$out" | grep -q 'NO \[AUTHENTICATIONFAILED\]'; then r=REFUSED
        else r="ERR\$rc"; fi
        echo "\$r \$ms"
      }
      echo ready
      while [ ! -e /tmp/stop ]; do
        for a in \$ACCOUNTS; do s=\$(date +%s); echo "\$s \$a \$SET \$(one "\$a")"; done
        sleep 1
      done
      # Stays up for the return's login through the database.
      sleep 600
YAML
}
start_prober() {
  prober "auth-outage-$1" "$1" "$2" | kube apply -f - > /dev/null || stop "prober $1 not created"
  kube wait --for=condition=Ready "pod/auth-outage-$1" --timeout=120s > /dev/null || stop "prober $1 not Ready"
}

# imaptest on each type's accounts for the whole run, 17 clients each: the
# 50 of accept spread over the three.
SECS=$((WARM_SECS + CUT_SECS + AFTER_SECS + 30))
for t in "d00001.test 1-20" "d00002.test 51-70" "d00003.test 101-120"; do
  read -r dom range <<< "$t"
  name="auth-outage-imaptest-${dom%%.*}"
  sed -e "s/^  name: imaptest\$/  name: $name/" -e "s/- users=1-20/- users=$range/" -e "s/- user=u%d@d00001.test/- user=u%d@$dom/" \
    -e 's/- clients=50$/- clients=17/' -e "s/- secs=90\$/- secs=$SECS/" "$REPO/hack/imaptest/job.yaml" > "$W/$name.yaml"
  grep -q -- "- secs=$SECS\$" "$W/$name.yaml" && grep -q -- "  name: $name\$" "$W/$name.yaml" ||
    stop "the imaptest job did not substitute; hack/imaptest/job.yaml changed shape"
done

# 3-4. Load, warm, cut, back.
sample &
SAMPLER=$!
for t in d00001 d00002 d00003; do
  kube delete job "auth-outage-imaptest-$t" --ignore-not-found > /dev/null
  kube apply -f "$W/auth-outage-imaptest-$t.yaml" > /dev/null || stop "imaptest $t not started"
done
start_prober warm "$WARM"
T0=$(date +%s)
p "warm: imaptest and the warm prober running"
sleep "$WARM_SECS"

policy auth-outage app.kubernetes.io/component auth > "$W/policy.yaml"
base=$(moved)
kube apply -f "$W/policy.yaml" > /dev/null || stop "the policy did not go in"
T_CUT=$(date +%s)
for ip in $AUTH_IPS; do
  kube exec auth-outage-ct -- conntrack -D -p tcp --orig-src "$ip" --orig-port-dst "$DB_PORT" >> "$W/conntrack-delete.txt" 2>&1
done
p "cut: the auth pods' path to $DB_NS:$DB_PORT is closed; conntrack: $(grep -hoE '[0-9]+ flow entries have been deleted' "$W/conntrack-delete.txt" | tr '\n' ';')"
start_prober cold "$COLD"
now=$base
for _ in $(seq 1 6); do
  sleep 5
  now=$(moved)
  [ "$now" -gt "$base" ] && break
done
if [ "$now" -le "$base" ]; then
  kube delete networkpolicy auth-outage > /dev/null || stop "the outage counters did not move within 30 s, and the policy could not be deleted"
  stop "the outage counters did not move within 30 s of the cut ($base before, $now after); the policy is deleted"
fi
p "the outage counters moved: $base before the cut, $now at +$(( $(date +%s) - T_CUT )) s"
sleep $(( CUT_SECS - ($(date +%s) - T_CUT) ))

kube delete networkpolicy auth-outage > /dev/null || stop "the policy could not be deleted"
kube get networkpolicy auth-outage > /dev/null 2>&1 && stop "the policy is still there after the delete"
T_BACK=$(date +%s)
p "back: the policy is deleted"
sleep "$AFTER_SECS"

# 5. Return.
for s in warm cold; do
  kube exec "auth-outage-$s" -- touch /tmp/stop > /dev/null 2>&1
done
sleep 20
through=$(kube exec auth-outage-cold -- sh -c '/tmp/login "$0" > /dev/null 2>&1 && echo OK || echo FAIL' "$THROUGH_DB")
p "one login through the database ($THROUGH_DB, never logged in by a run): $through"
for s in warm cold; do
  kube logs "auth-outage-$s" > "$W/prober-$s.txt" 2>&1
  kube delete pod "auth-outage-$s" --ignore-not-found --wait=false > /dev/null
done
kube delete pod auth-outage-ct --ignore-not-found --wait=false > /dev/null
touch "$W/sampler.stop"
wait "$SAMPLER"
for t in d00001 d00002 d00003; do
  kube wait --for=condition=complete "job/auth-outage-imaptest-$t" --timeout=180s > /dev/null || p "imaptest $t did not complete"
  kube logs "job/auth-outage-imaptest-$t" > "$W/imaptest-$t.log" 2>&1
done
echo "$T0 $T_CUT $T_BACK" > "$W/marks.txt"
# The expired-entry answers, from the auth pods' own logs before they are
# replaced: time, kind, user, and the mechanism or the service; no other field
# of the line is kept.
for pod in $AUTH_PODS; do
  kube logs "$pod" 2>/dev/null | python3 -c '
import datetime, json, re, sys
def epoch(t):
    t = re.sub(r"(\.\d{6})\d+", r"\1", t).replace("Z", "+00:00")
    return "%.3f" % datetime.datetime.fromisoformat(t).timestamp()
for line in sys.stdin:
    try:
        r = json.loads(line)
        m = r.get("msg", "")
        if "login answered from an expired cache entry" in m:
            print(epoch(r["time"]), "passdb", r.get("user", ""), "mech=" + str(r.get("mech", "")))
        elif "answering from an expired cache entry" in m:
            print(epoch(r["time"]), "userdb", r.get("user", ""), "service=" + str(r.get("service", "")))
    except (ValueError, KeyError):
        continue
' > "$W/expired-answers-$pod.txt" || p "the expired-entry lines of $pod could not be read"
done
p "expired-entry answer lines kept: $(cat "$W"/expired-answers-*.txt | wc -l)"
echo "60 180" > "$W/window.txt"
[ "$through" = OK ] || stop "no login through the database after the policy came out"

p "back to the stand's own values on $TAG"
stand_deploy "$W/deploy-back" "$TAG" "$REPO/helm" -f "$REPO/helm_values/values-sandbox.yaml" > "$W/back.txt" 2>&1 || stop "the deploy back failed"
stand_round_end || p "round void: containerd restarted"
cm=$(kube get configmap -o go-template='{{range .items}}{{range $k, $v := .data}}{{$v}}{{"\n"}}{{end}}{{end}}')
grep -qE '^ +auth_cache_ttl: 1800$' <<< "$cm" && grep -qE '^ +auth_cache_outage_ttl: 1800$' <<< "$cm" ||
  stop "the stand's own values are not back in the rendered config"
unset cm
flush_auth_cache "$W/flush-back.txt" || stop "the auth cache flush after the deploy back failed: $(tail -1 "$W/flush-back.txt")"
p "auth cache flushed: $(tail -1 "$W/flush-back.txt")"
kube get networkpolicy -o wide > "$W/networkpolicies-after.txt" 2>&1
p "stand on its own values; network policies as before: $(cmp -s "$W/networkpolicies-before.txt" "$W/networkpolicies-after.txt" && echo yes || echo NO)"

bash "$HERE/auth-outage-report.sh" "$W" > "$W/report.txt" 2>&1 || p "report FAILED"
p "done"
