#!/usr/bin/env bash
# DKIM on yarilo's Sieve mail, three letters through the stand's mail trap
# (hack/sandbox/mailtrap.yaml): a message is signed only with its own From
# domain's key.
#
#   1. tester-<run>@ext.test → u2 (vacation) → reply to ext.test: one DKIM-Signature
#      of d00001.test, valid against the stand's DNS, and no ARC set: a reply
#      the stand wrote itself is not sealed (arc-milter#20).
#   2. → u3 (redirect to u51@d00002.test): delivered over LMTP, never through
#      the outbound signer; no DKIM-Signature of ours.
#   3. tester@ext.test → u4 (redirect to x@ext.test): no DKIM-Signature of
#      ours, the envelope rewritten by SRS, an ARC set.
#   4. tester@ext.test → ext-alias@d00001.test, an alias to y@ext.test that
#      relay-mx expands itself: measured, not judged. The line records what
#      the trap kept (DKIM, envelope, ARC) for the reviewer.
#
# Each case prints PASS or FAIL with what the trap kept; the scripts are
# removed at the end. Exit 1 on any FAIL.
#
# Usage: KUBECONFIG=~/.kube/ihorru-sbox-nc.yaml bash hack/stand/dkim-three.sh [out-dir]

set -Eeuo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../sandbox/creds.sh
. "$HERE/../sandbox/creds.sh"
OUT="${1:-./dkim-three-$(date -u +%Y%m%d%H%M%S)}"
mkdir -p "$OUT"
RELAY_NS="${YARILO_RELAY_NS:-yarilo-relay}"
MX="relay-mx.$RELAY_NS.svc.cluster.local:25"
SIEVE_HOST="yarilo-managesieve-login.${YARILO_NS:-yarilo-sb}.svc.cluster.local"
PASS="$(sandbox_password)"
TAG="$(date -u +%Y%m%d%H%M%S)"

trap_pod=$(kubectl -n ext-trap get pod -l app=mailtrap -o jsonpath='{.items[0].metadata.name}')
[ -n "$trap_pod" ] || { echo "dkim-three: no mail trap; run hack/sandbox/mailtrap-apply.sh" >&2; exit 1; }
st() { kubectl -n ext-trap exec "$trap_pod" -- yarilo-smoketest "$@"; }
sieve() { st -managesieve-host="$SIEVE_HOST" -managesieve-user="$1" -managesieve-pass="$PASS" -insecure "${@:2}"; }
kept() { kubectl -n ext-trap exec "$trap_pod" -- sh -c "ls /var/mailtrap 2>/dev/null" | sort; }

fails=0
verdict() { echo "$1 $2: $3" | tee -a "$OUT/verdict.txt"; [ "$1" = PASS ] || fails=$((fails + 1)); }

ALIAS=ext-alias@d00001.test
sql() {
  kubectl -n db --request-timeout=30s exec mysql-0 -- sh -c \
    "mysql -uroot -p\"\$MYSQL_ROOT_PASSWORD\" yarilo -N -B -e \"$1\"" 2> >(grep -v 'Using a password' >&2)
}
cleanup() {
  for u in u2@d00001.test u3@d00001.test u4@d00001.test; do sieve "$u" -mailtrap-sieve-remove >/dev/null 2>&1 || true; done
  sql "DELETE FROM alias WHERE address='$ALIAS'" || true
}
trap cleanup EXIT

sieve u2@d00001.test -mailtrap-sieve='require "vacation";\nvacation :days 1 :subject "dkim-three '"$TAG"'" "Away.";\n'
sieve u3@d00001.test -mailtrap-sieve='redirect "u51@d00002.test";\n'
sieve u4@d00001.test -mailtrap-sieve='redirect "x@ext.test";\n'
sql "DELETE FROM alias WHERE address='$ALIAS'; INSERT INTO alias (address, goto, domain, active, created, modified) VALUES ('$ALIAS', 'y@ext.test', 'd00001.test', 1, NOW(), NOW())"

before=$(kept)
since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
# A sender of its own each run: vacation answers one sender once per :days,
# so a second run with the same sender gets no reply at all.
VACATION_FROM="tester-$TAG@ext.test"
st -mailtrap-send="$MX" -mailtrap-from="$VACATION_FROM" -mailtrap-to=u2@d00001.test -mailtrap-subject="dkim-three vacation $TAG"
st -mailtrap-send="$MX" -mailtrap-from=tester@d00003.test -mailtrap-to=u3@d00001.test -mailtrap-subject="dkim-three redirect internal $TAG"
st -mailtrap-send="$MX" -mailtrap-from=tester@ext.test -mailtrap-to=u4@d00001.test -mailtrap-subject="dkim-three redirect external $TAG"
st -mailtrap-send="$MX" -mailtrap-from=tester@ext.test -mailtrap-to="$ALIAS" -mailtrap-subject="dkim-three alias $TAG"

# Three messages reach the trap: the vacation reply, the external redirect and
# the alias.
new=""
for _ in $(seq 1 60); do
  new=$(comm -13 <(echo "$before") <(kept) | grep . || true)
  [ "$(echo "$new" | grep -c .)" -ge 3 ] && break
  sleep 2
done

report() {
  kubectl -n ext-trap exec "$trap_pod" -- cat "/var/mailtrap/$1" > "$OUT/$1"
  st -mailtrap-verify="/var/mailtrap/$1" | tee "$OUT/$1.report"
}

reply=$(echo "$new" | grep -e "-$VACATION_FROM.eml\$" | tail -1 || true)
if [ -z "$reply" ]; then
  verdict FAIL "vacation" "no reply reached the trap"
else
  r=$(report "$reply")
  if echo "$r" | grep -q '^dkim signatures: 1$' && echo "$r" | grep -q 'd=d00001.test: valid'; then
    verdict PASS "vacation" "one DKIM-Signature d=d00001.test, valid ($reply)"
  else
    verdict FAIL "vacation" "$(echo "$r" | tr '\n' ' ')"
  fi
  if echo "$r" | grep -q '^arc sets: 0$'; then
    verdict PASS "vacation ARC" "no ARC set"
  else
    verdict FAIL "vacation ARC" "$(echo "$r" | grep -A3 '^arc sets' | tr '\n' ' ')"
  fi
fi

lmtp=$(kubectl -n "$RELAY_NS" logs deploy/relay-fwd --since-time="$since" | grep -E 'to=<u51@d00002.test>.*relay=[^ ]*lmtp.*status=sent' | tail -1 || true)
if [ -n "$lmtp" ]; then
  verdict PASS "redirect internal" "delivered over LMTP by relay-fwd, never through the outbound signer"
else
  verdict FAIL "redirect internal" "no LMTP delivery to u51@d00002.test in relay-fwd's log since $since"
fi

fwd=$(echo "$new" | grep -e '-x@ext.test.eml$' | tail -1 || true)
if [ -z "$fwd" ]; then
  verdict FAIL "redirect external" "the redirect did not reach the trap"
else
  r=$(report "$fwd")
  if echo "$r" | grep -q '^dkim signatures: 0$' && echo "$r" | grep -q '^envelope from: <SRS0=' && ! echo "$r" | grep -q '^arc sets: 0$'; then
    verdict PASS "redirect external" "no DKIM-Signature, SRS envelope, ARC set ($fwd)"
  else
    verdict FAIL "redirect external" "$(echo "$r" | tr '\n' ' ')"
  fi
fi

alias=$(echo "$new" | grep -e '-y@ext.test.eml$' | tail -1 || true)
if [ -z "$alias" ]; then
  echo "MEASURE alias: nothing reached the trap" | tee -a "$OUT/verdict.txt"
else
  r=$(report "$alias")
  echo "MEASURE alias: $(echo "$r" | grep -E '^(envelope from|dkim signatures|  d=|arc sets)' | tr '\n' ' ')($alias)" | tee -a "$OUT/verdict.txt"
fi

echo "dkim-three: $fails failed; files in $OUT"
[ "$fails" -eq 0 ]
