#!/usr/bin/env bash
# DKIM on yarilo's Sieve mail, three letters through the stand's mail trap
# (hack/sandbox/mailtrap.yaml): a message is signed only with its own From
# domain's key.
#
#   1. tester@ext.test → u2 (vacation) → reply to ext.test: one DKIM-Signature
#      of d00001.test, valid against the stand's DNS, and no ARC set: a reply
#      the stand wrote itself is not sealed (arc-milter#20).
#   2. → u3 (redirect to u51@d00002.test): delivered over LMTP, never through
#      the outbound signer; no DKIM-Signature of ours.
#   3. tester@ext.test → u4 (redirect to x@ext.test): no DKIM-Signature of
#      ours, the envelope rewritten by SRS, an ARC set.
#   4. A bounce to the SRS address of 3, sent to relay-fwd-out's 25 (the SRS
#      domain's MX), reaches
#      tester@ext.test; the same address with a forged hash is refused at RCPT.
#      relay-fwd-out's 25 takes the SRS domain and nothing else:
#      postmaster@localhost is refused (any 5xx, Postfix stops a name with no
#      dot first), and a subdomain of the SRS domain, which relay_domains
#      alone would pass, gets the 550 of the recipient table.
#      The trap's sender cannot send the null sender, so the bounce comes from
#      postmaster@ext.test: srs-milter does not look at the sender.
#
# Each case prints PASS or FAIL with what the trap kept; the scripts are
# removed at the end. Exit 1 on any FAIL.
#
# Usage: KUBECONFIG=~/.kube/ihorru-sbox-nc.yaml bash hack/stand/dkim-three.sh [out-dir]

set -Eeuo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../sandbox/creds.sh
. "$HERE/../sandbox/creds.sh"
# Out of any checkout: a dirty stand checkout stops every arm (#3024).
OUT="${1:-$HOME/windows/dkim-three-$(date -u +%Y%m%d%H%M%S)}"
mkdir -p "$OUT"
RELAY_NS="${YARILO_RELAY_NS:-yarilo-relay}"
MX="relay-mx.$RELAY_NS.svc.cluster.local:25"
# The SRS domain's MX: relay-fwd-out on 25.
SRS_MX="relay-fwd-out-srs.$RELAY_NS.svc.cluster.local:25"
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

cleanup() {
  for u in u2@d00001.test u3@d00001.test u4@d00001.test; do sieve "$u" -mailtrap-sieve-remove >/dev/null 2>&1 || true; done
}
trap cleanup EXIT

sieve u2@d00001.test -mailtrap-sieve='require "vacation";\nvacation :days 1 :subject "dkim-three '"$TAG"'" "Away.";\n'
sieve u3@d00001.test -mailtrap-sieve='redirect "u51@d00002.test";\n'
sieve u4@d00001.test -mailtrap-sieve='redirect "x@ext.test";\n'

before=$(kept)
since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
st -mailtrap-send="$MX" -mailtrap-from=tester@ext.test -mailtrap-to=u2@d00001.test -mailtrap-subject="dkim-three vacation $TAG"
st -mailtrap-send="$MX" -mailtrap-from=tester@d00003.test -mailtrap-to=u3@d00001.test -mailtrap-subject="dkim-three redirect internal $TAG"
st -mailtrap-send="$MX" -mailtrap-from=tester@ext.test -mailtrap-to=u4@d00001.test -mailtrap-subject="dkim-three redirect external $TAG"

# Two messages reach the trap: the vacation reply and the external redirect.
new=""
for _ in $(seq 1 60); do
  new=$(comm -13 <(echo "$before") <(kept) | grep . || true)
  [ "$(echo "$new" | grep -c .)" -ge 2 ] && break
  sleep 2
done

report() {
  kubectl -n ext-trap exec "$trap_pod" -- cat "/var/mailtrap/$1" > "$OUT/$1"
  st -mailtrap-verify="/var/mailtrap/$1" | tee "$OUT/$1.report"
}

reply=$(echo "$new" | grep -e '-tester@ext.test.eml$' | tail -1 || true)
if [ -z "$reply" ]; then
  verdict FAIL "vacation" "no reply reached the trap"
else
  r=$(report "$reply")
  if grep -q '^dkim signatures: 1$' <<< "$r" && grep -q 'd=d00001.test: valid' <<< "$r"; then
    verdict PASS "vacation" "one DKIM-Signature d=d00001.test, valid ($reply)"
  else
    verdict FAIL "vacation" "$(echo "$r" | tr '\n' ' ')"
  fi
  if grep -q '^arc sets: 0$' <<< "$r"; then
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

srs=""
fwd=$(echo "$new" | grep -e '-x@ext.test.eml$' | tail -1 || true)
if [ -z "$fwd" ]; then
  verdict FAIL "redirect external" "the redirect did not reach the trap"
else
  r=$(report "$fwd")
  if grep -q '^dkim signatures: 0$' <<< "$r" && grep -q '^envelope from: <SRS0=' <<< "$r" && ! grep -q '^arc sets: 0$' <<< "$r"; then
    verdict PASS "redirect external" "no DKIM-Signature, SRS envelope, ARC set ($fwd)"
  else
    verdict FAIL "redirect external" "$(echo "$r" | tr '\n' ' ')"
  fi
  srs=$(sed -n 's/^envelope from: <\(SRS0=[^>]*\)>$/\1/p' <<< "$r" | sed -n 1p)
fi

if [ -z "$srs" ]; then
  verdict FAIL "bounce back" "no SRS address from the external redirect"
else
  before=$(kept)
  if ! st -mailtrap-send="$SRS_MX" -mailtrap-from=postmaster@ext.test -mailtrap-to="$srs" -mailtrap-subject="dkim-three bounce $TAG" > "$OUT/bounce.send" 2>&1; then
    verdict FAIL "bounce back" "relay-fwd-out refused $srs: $(tr '\n' ' ' < "$OUT/bounce.send")"
  else
    back=""
    for _ in $(seq 1 30); do
      for f in $(comm -13 <(echo "$before") <(kept) | grep -e '-tester@ext.test.eml$' || true); do
        if kubectl -n ext-trap exec "$trap_pod" -- grep -q "^Subject: dkim-three bounce $TAG" "/var/mailtrap/$f"; then back=$f; fi
      done
      [ -n "$back" ] && break
      sleep 2
    done
    if [ -n "$back" ]; then
      verdict PASS "bounce back" "$srs turned back to tester@ext.test ($back)"
    else
      verdict FAIL "bounce back" "nothing for tester@ext.test with the bounce's subject reached the trap"
    fi
  fi
  # The hash is the field after the tag: replaced, the address is forged.
  forged=$(echo "$srs" | sed 's/^\(SRS0.\)[^=]*=/\1FORGED00=/')
  if st -mailtrap-send="$SRS_MX" -mailtrap-from=postmaster@ext.test -mailtrap-to="$forged" -mailtrap-subject="dkim-three forged $TAG" > "$OUT/forged.send" 2>&1; then
    verdict FAIL "forged bounce" "relay-fwd-out accepted $forged"
  elif grep -q '550' "$OUT/forged.send"; then
    verdict PASS "forged bounce" "refused with 550 at RCPT"
  else
    verdict FAIL "forged bounce" "not a 550: $(tr '\n' ' ' < "$OUT/forged.send")"
  fi
fi

# 25 is the SRS domain's MX and nothing else.
SRS_DOMAIN=$(kubectl -n "$RELAY_NS" get deploy relay-fwd-out \
  -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="SRS_DOMAIN")].value}')
# refused <name> <recipient> <code pattern>: the 25 listener refuses the
# recipient with a code that matches.
refused() {
  local f="$OUT/$1.send"
  if st -mailtrap-send="$SRS_MX" -mailtrap-from=postmaster@ext.test -mailtrap-to="$2" -mailtrap-subject="dkim-three $1 $TAG" > "$f" 2>&1; then
    verdict FAIL "25 refuses $2" "relay-fwd-out accepted it"
  elif grep -qE "SMTP error $3" "$f"; then
    verdict PASS "25 refuses $2" "$(grep -oE "SMTP error [0-9]{3}" "$f" | head -1)"
  else
    verdict FAIL "25 refuses $2" "not $3: $(tr '\n' ' ' < "$f")"
  fi
}
refused localhost postmaster@localhost '5[0-9]{2}'
if [ -z "$SRS_DOMAIN" ]; then
  verdict FAIL "25 refuses a subdomain" "relay-fwd-out has no SRS_DOMAIN"
else
  refused subdomain "postmaster@sub.$SRS_DOMAIN" 550
fi

echo "dkim-three: $fails failed; files in $OUT"
[ "$fails" -eq 0 ]
