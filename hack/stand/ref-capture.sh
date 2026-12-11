# shellcheck shell=bash
# What crypt-checks.sh keeps when the reference check fails, so a failure is
# read from its own facts and not from a rerun (docs-internal#421): the file
# on every backend pod (size, mtime, sha256), the index row, which pod served
# the sessions, and the same FETCH again 3 s later in a new session.
#
# Sourced by crypt-checks.sh; expects kube, imap_session, PASSWORD and POD.
#
#   refcap_start <dir>                        before the vector is written
#   refcap_fail <dir> <uid> <resp> <home> <user>   after a FAIL verdict

refcap_start() { # <dir>
  mkdir -p "$1"
  {
    echo "start $(date -u +%Y-%m-%dT%H:%M:%S.%NZ)"
    echo "writer pod: $POD"
  } > "$1/capture.txt"
}

# refcap_parts prints "size bodylen head" of the first BODY[] FETCH in a
# response: the head is the body's first 16 bytes in hex.
refcap_parts() { # <imap file>
  python3 -I - "$1" <<'PY'
import re, sys
b = open(sys.argv[1], 'rb').read()
m = re.search(rb'RFC822\.SIZE (\d+)', b)
size = m.group(1).decode() if m else '?'
m = re.search(rb'BODY\[\] \{(\d+)\}\r\n', b)
if not m:
    print(size, '?', '-')
    sys.exit()
n = int(m.group(1))
print(size, n, b[m.end():m.end() + min(n, 16)].hex())
PY
}

refcap_fail() { # <dir> <uid> <resp> <home> <user>
  local d="$1" uid="$2" resp="$3" home="$4" user="$5" t0 p s n h
  t0=$(sed -n 's/^start \(.*\)\..*Z$/\1Z/p' "$d/capture.txt")
  echo "failed $(date -u +%Y-%m-%dT%H:%M:%S.%NZ) uid=$uid" >> "$d/capture.txt"
  cp "$resp" "$d/fetch-1.imap"
  for p in $(kube get pods -l app.kubernetes.io/component=backend -o name | cut -d/ -f2); do
    echo "## $p"
    kube exec "$p" -c yarilo-imap -- sh -c "cd $home && for f in tmp/reference-window* new/reference-window* cur/reference-window*; do [ -e \"\$f\" ] && echo \"\$f \$(stat -c '%s %y' \"\$f\") \$(sha256sum < \"\$f\" | cut -c1-64)\"; done; true"
    # The pod that served the sessions logged them: a count of its log lines
    # naming the user, whatever the log format (key=value or JSON), names it.
    echo "log lines naming $user since $t0: $(kube logs "$p" -c yarilo-imap --since-time="$t0" 2>/dev/null | grep -cF "$user")"
  done > "$d/pods.txt" 2>&1
  kube exec "$POD" -c yarilo-backend-api -- yarctl backend index dump "$user" INBOX > "$d/index.txt" 2>&1
  python3 -I - "$d/index.txt" "$uid" > "$d/index-row.txt" <<'PY'
import json, sys
t = open(sys.argv[1]).read()
try:
    doc = json.loads(t[t.find('{'):t.rindex('}') + 1])
    recs = next((v for v in doc.values() if isinstance(v, list)), [])
    print([r for r in recs if str(r.get('uid')) == sys.argv[2]])
except ValueError as e:
    print('unparsed:', e)
PY
  sleep 3
  imap_session "a LOGIN $user $PASSWORD\r\nb SELECT INBOX\r\nc UID FETCH $uid (RFC822.SIZE BODY.PEEK[])\r\nd LOGOUT\r\n" > "$d/fetch-3s.imap"
  {
    read -r s n h < <(refcap_parts "$d/fetch-1.imap")
    echo "fetch: size=$s body=$n head=$h"
    read -r s n h < <(refcap_parts "$d/fetch-3s.imap")
    echo "fetch +3s, new session: size=$s body=$n head=$h"
    cat "$d/pods.txt"
    echo "index: $(cat "$d/index-row.txt")"
  } >> "$d/capture.txt"
}
