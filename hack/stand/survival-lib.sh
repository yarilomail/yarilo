#!/usr/bin/env bash
# Shared by the backend-restart scenarios survival-jmap.sh, survival-imap.sh,
# survival-pop3.sh and survival-managesieve.sh; sourced, after NS is set.

kube() { kubectl -n "$NS" --request-timeout=60s "$@"; }

# svc_addr is a client Service's address: the load balancer's, else the first
# externalIPs entry (as accept.sh).
svc_addr() {
  local out lb ext
  out=$(kube get svc "$1" -o jsonpath='{.status.loadBalancer.ingress[0].ip}{"|"}{.spec.externalIPs[0]}' || true)
  case "$out" in *"|"*) lb=${out%%|*} ext=${out#*|} ;; *) lb="" ext="" ;; esac
  printf '%s' "${lb:-$ext}"
}

director_pin() {
  kube exec "$1" -- yarctl -O json director map --user "$2" 2>/dev/null |
    sed -n 's/.*"backend": *"\([^"]*\)".*/\1/p' || true
}

# pod_of names the pod holding a backend address, empty when none does.
pod_of() { kube get pods -o wide --no-headers | awk -v ip="${1%%:*}" '$6 == ip {print $1}' | head -1; }

# login_counters prints the series of one login component's metrics that match
# a pattern, each summed over its pods.
login_counters() {
  local p port
  for p in $(kube get pods -l app.kubernetes.io/component="$1" -o name | sed 's#pod/##'); do
    for port in $(kube get pod "$p" -o jsonpath='{range .spec.containers[*].ports[*]}{.containerPort}{"\n"}{end}' | grep -E '^80[0-9]{2}$' | sort -u); do
      kubectl --request-timeout=20s get --raw "/api/v1/namespaces/$NS/pods/$p:$port/proxy/metrics" 2>/dev/null |
        grep -E "$2" || true
    done
  done | awk '{ s[$1] += $2 } END { for (k in s) print k, s[k] }' | sort
}

# pod_counters prints the series of one component's metrics that match a
# pattern, per pod: "pod/series value", summed over the pod's ports. A space in
# a label value becomes "_", so the series stays one field.
pod_counters() {
  local p port
  for p in $(kube get pods -l app.kubernetes.io/component="$1" -o name | sed 's#pod/##'); do
    for port in $(kube get pod "$p" -o jsonpath='{range .spec.containers[*].ports[*]}{.containerPort}{"\n"}{end}' | grep -E '^80[0-9]{2}$' | sort -u); do
      kubectl --request-timeout=20s get --raw "/api/v1/namespaces/$NS/pods/$p:$port/proxy/metrics" 2>/dev/null |
        grep -E "$2" | sed "s#^#$p/#" || true
    done
  done | awk '{ v = $NF; k = substr($0, 1, length($0) - length(v) - 1); gsub(/ /, "_", k); s[k] += v }
    END { for (k in s) print k, s[k] }' | LC_ALL=C sort
}

# survival_reconciles counts the count-check reconciles of yarilo-fts in backend
# logs from $1 (UTC; empty for the whole logs), per pod, as count first last
# pod excess_1 excess_more max_excess; "none" when there are none (#3103).
survival_reconciles() {
  local from=$1; shift
  { cat "$@" 2>/dev/null || true; } |
    { grep -F '"msg":"fts: folder index holds documents of messages that are gone"' || true; } | awk '!seen[$0]++' |
    awk -v from="${from:0:19}" '
      function f(k) { if (match($0, "\"" k "\":[^,}]*")) { v = substr($0, RSTART + length(k) + 3, RLENGTH - length(k) - 3); gsub(/"/, "", v); return v }; return "" }
      {
        t = substr(f("time"), 1, 19); if (from != "" && t < from) next
        pod = $1; sub(/^\[pod\//, "", pod); sub(/\/.*/, "", pod)
        x = f("documents") - f("messages")
        if (!(pod in n) || t < fi[pod]) fi[pod] = t
        if (t > la[pod]) la[pod] = t
        n[pod]++; c++
        if (x == 1) one[pod]++; else more[pod]++
        if (x > mx[pod]) mx[pod] = x
      } END { for (p in n) print n[p], fi[p] "Z", la[p] "Z", p, one[p] + 0, more[p] + 0, mx[p]; if (!c) print "none" }' | sort -k4
}

# survival_reconcile_follow prints, for each count-check reconcile of yarilo-fts
# with an excess of one in backend logs, the nearest EXPUNGE notice yarilo-fts
# logged for the same user and folder, before or after it: time pod user folder
# ms kind, with ms signed (negative: the notice came first) and kind removed or
# deferred; "none none" when the logs have no such notice. The notice lines are
# Debug, so this reads a run with yarilo-fts at debug (#3103).
survival_reconcile_follow() {
  { cat "$@" 2>/dev/null || true; } |
    { grep -E '"msg":"fts: (folder index holds documents of messages that are gone|expunge document|expunge deferred to the folder.s next pass, the index is held)"' || true; } | awk '!seen[$0]++' |
    awk '
      function f(k) { if (match($0, "\"" k "\":[^,}]*")) { v = substr($0, RSTART + length(k) + 3, RLENGTH - length(k) - 3); gsub(/"/, "", v); return v }; return "" }
      function ms(t) { return ((substr(t, 1, 4) * 372 + substr(t, 6, 2) * 31 + substr(t, 9, 2)) * 86400 + substr(t, 12, 2) * 3600 + substr(t, 15, 2) * 60 + substr(t, 18, 6)) * 1000 }
      {
        t = f("time"); k = f("user") " " f("folder")
        pod = $1; sub(/^\[pod\//, "", pod); sub(/\/.*/, "", pod)
        if (index($0, "expunge deferred")) { n++; et[n] = ms(t); ek[n] = k; ekind[n] = "deferred"; next }
        if (index($0, "expunge document")) { if (f("ok") != "true") next; n++; et[n] = ms(t); ek[n] = k; ekind[n] = "removed"; next }
        if (f("documents") - f("messages") != 1) next
        r++; rt[r] = ms(t); rs[r] = t; rk[r] = k; rp[r] = pod
      } END {
        for (i = 1; i <= r; i++) {
          best = -1; bd = 0; bk = ""
          for (j = 1; j <= n; j++) {
            if (ek[j] != rk[i]) continue
            d = et[j] - rt[i]; a = d < 0 ? -d : d
            if (best < 0 || a < best) { best = a; bd = d; bk = ekind[j] }
          }
          if (best < 0) print rs[i], rp[i], rk[i], "none", "none"
          else print rs[i], rp[i], rk[i], sprintf("%d", bd < 0 ? bd - 0.5 : bd + 0.5), bk
        }
        if (!r) print "none"
      }' | sort
}

# survival_follow_summary sums the lines of survival_reconcile_follow by the
# distance to the nearest notice: count within_100ms within_1s within_10s
# farther none; "none" when there was no reconcile.
survival_follow_summary() {
  awk '$1 == "none" && NF == 1 { next }
    { c++ }
    $(NF - 1) == "none" { z++; next }
    { d = $(NF - 1); if (d < 0) d = -d
      if (d <= 100) a++; else if (d <= 1000) b++; else if (d <= 10000) e++; else g++ }
    END { if (!c) { print "none"; exit } print c, a + 0, b + 0, e + 0, g + 0, z + 0 }' "$1"
}

# survival_giving_up counts the searches that stopped waiting for the index in
# backend logs from the load start ($1, UTC), per reason with its first and last
# time; "none" when there are none.
survival_giving_up() {
  local from=$1; shift
  { cat "$@" 2>/dev/null || true; } | { grep -F '"search: fts catch-up giving up"' || true; } | awk '!seen[$0]++' |
    sed -n 's/.*"time":"\([^"]*\)".*"reason":"\([^"]*\)".*/\1 \2/p' |
    awk -v from="${from:0:19}" '{
      t = substr($1, 1, 19); if (t < from) next
      r = $0; sub(/^[^ ]* /, "", r)
      if (!(r in n) || t < f[r]) f[r] = t
      if (t > l[r]) l[r] = t
      n[r]++; c++
    } END { for (r in n) print n[r], f[r] "Z", l[r] "Z", r; if (!c) print "none" }' | sort -k4
}

# survival_move moves domain $2 off pod $3 to another live backend through
# director $1, and prints the address it moved to, or why it did not.
survival_move() {
  local to reply
  to=$(kube get pods -l app.kubernetes.io/component=backend -o wide --no-headers | awk -v p="$3" '$1 != p && $6 ~ /^[0-9]/ { print $6; exit }')
  [ -n "$to" ] || { echo "no other backend than $3"; return 1; }
  reply=$(kube exec "$1" -- yarctl -O json director domains move "$2" "$to" 2>&1) || true
  grep -q '"moved": *"true"' <<< "$reply" || { echo "$2 did not move to $to: $(tr '\n' ' ' <<< "$reply")"; return 1; }
  echo "$to"
}

# survival_fts_lost prints what backend logs from the load start ($1, UTC) say
# was lost: the messages yarilo-fts skipped, the passes it gave up (#3133) and
# the messages that got a new UID in their folder (#3153), each as "count first
# last what"; nothing when there is none.
survival_fts_lost() {
  local from=$1; shift
  { cat "$@" 2>/dev/null || true; } | { grep -E '"msg":"(fts: (message skipped, |index job dropped )|maildir: a listed file still has no record under its uid, )' || true; } | awk '!seen[$0]++' |
    awk -v from="${from:0:19}" '
      function field(k,  v) { if (!match($0, "\"" k "\":(\"[^\"]*\"|[0-9]+)")) return ""
        v = substr($0, RSTART + length(k) + 3, RLENGTH - length(k) - 3); gsub(/"/, "", v); return v }
      { t = substr(field("time"), 1, 19); if (t < from) next
        if (index($0, "\"fts: message skipped, ")) {
          what = "messages skipped by indexing"; id = field("user") " " field("folder") " " field("uid")
          if (id in had) next
          had[id] = 1
        } else if (index($0, "\"maildir: ")) what = "messages given a new UID"
        else what = "index passes dropped"
        if (!(what in n) || t < f[what]) f[what] = t
        if (t > l[what]) l[what] = t
        n[what]++ }
      END { for (w in n) print n[w], f[w] "Z", l[w] "Z", w }' | sort -k4
}

# survival_director_pods prints each director pod that is not being deleted:
# name, Ready status, and the start of its container when it runs.
survival_director_pods() {
  kube get pods -l app.kubernetes.io/component=director -o go-template='{{range .items}}{{if not .metadata.deletionTimestamp}}{{.metadata.name}}{{$r := "False"}}{{range .status.conditions}}{{if eq .type "Ready"}}{{$r = .status}}{{end}}{{end}} {{$r}}{{range .status.containerStatuses}}{{if .state.running}} {{.state.running.startedAt}}{{end}}{{end}}{{"\n"}}{{end}}{{end}}'
}

# survival_place prints where director $1 has domain $2 and the users after it,
# as domain=address,user=address,...; "?" when the director gave no answer. Both
# reads are read-only: a user the director does not know stays so.
survival_place() {
  local d=$1 dom=$2 out; shift 2
  # shellcheck disable=SC2016 # expanded by the pod's shell
  out=$(kube exec "$d" -- sh -c 'yarctl -O json director domains list; for u; do echo "user $u"; yarctl -O json director map --user "$u"; done' sh "$@" 2>/dev/null) || true
  awk -v dom="$dom" '
    function val() { v = $0; sub(/^[^:]*: *"/, "", v); sub(/".*/, "", v); return v }
    function host(a) { sub(/:[0-9]+$/, "", a); return a }
    /^ *"domains":/ { ok = 1 }
    /^user / { u = $2; order[++n] = u; next }
    /"backend":/ { b = host(val()); if (u != "") at[u] = b }
    /"domain":/ { name = val() }
    /}/ { if (u == "" && name == dom) at[dom] = b; name = "" }
    END {
      if (!ok) { print "?"; exit }
      r = dom "=" (at[dom] == "" ? "none" : at[dom])
      for (i = 1; i <= n; i++) r = r "," order[i] "=" (at[order[i]] == "" ? "none" : at[order[i]])
      print r
    }' <<< "$out"
}

# survival_director_sample adds one sample to the files in $1: for each Ready
# director "secs name place" in places.txt, and for one not Ready yet "secs name
# logins" in lookups.txt. A director that is not Ready serves no login yet, so its
# places are not compared.
survival_director_sample() {
  local dir=$1 secs=$2 dom=$3 name ready started n pids=(); shift 3
  survival_director_pods > "$dir/director-pods.txt" || return 0
  while read -r name ready started; do
    if [ "$ready" = True ]; then
      { place=$(survival_place "$name" "$dom" "$@"); printf '%s %s %s\n' "$secs" "$name" "$place" >> "$dir/places.txt"; } < /dev/null &
      pids+=("$!")
    elif [ -n "$started" ]; then
      n=$(survival_lookups "$name" < /dev/null)
      # Ready may have come while the number was read: only a pod still not Ready counts.
      [ -z "$n" ] || ! grep -q "^$name False" <<< "$(survival_director_pods < /dev/null)" || printf '%s %s %s\n' "$secs" "$name" "$n" >> "$dir/lookups.txt"
    fi
  done < "$dir/director-pods.txt"
  [ "${#pids[@]}" -eq 0 ] || wait "${pids[@]}"
}

# survival_lookups prints how many logins director $1 has answered, nothing
# when its metrics cannot be read.
survival_lookups() {
  { kubectl --request-timeout=5s get --raw "/api/v1/namespaces/$NS/pods/$1:8080/proxy/metrics" 2>/dev/null || true; } |
    awk '/^yarilo_director_lookup_seconds_count/ { n += $NF } /^yarilo_director_/ { ok = 1 } END { if (ok) print n + 0 }'
}

# survival_busiest prints the director that answered the most logins between
# two files of "name logins", the first one when none answered any.
survival_busiest() {
  awk 'FILENAME == ARGV[1] { b[$1] = $2; next }
    { d = $2 - b[$1]; if (best == "" || d > most) { best = $1; most = d } } END { print best }' "$1" "$2"
}

# survival_places_wrong judges places.txt ($1): deleted at second $2, $3
# directors, $4 the new one. The last answer before the delete that has an
# address for each name is what later ones are held against. Prints "count first
# last what" per fault: samples in which the directors differ, samples with
# another place, no full answer before the delete, no sample of all directors
# after the new one came.
survival_places_wrong() {
  awk -v del="$2" -v want="$3" -v new="$4" '
    function bad(w, s) { if (!(w in n)) { f[w] = s; order[++m] = w } n[w]++; l[w] = s }
    function close_sample() {
      if (cur == "") return
      if (differ) bad("samples in which the directors differ", cur)
      if (moved) bad("samples with a user or domain that moved", cur)
      if (answers == want && has_new) full = 1
      differ = moved = answers = has_new = 0; seen = ""
    }
    $1 != cur { close_sample(); cur = $1 }
    $3 == "?" { next }
    {
      answers++; if ($2 == new) has_new = 1
      if (seen != "" && $3 != seen) differ = 1
      seen = $3
      if (base != "" && $3 != base) moved = 1
      if ($1 < del && $3 !~ /=none/) base = $3
    }
    END {
      close_sample()
      for (i = 1; i <= m; i++) printf "%d %ss %ss %s\n", n[order[i]], f[order[i]], l[order[i]], order[i]
      if (base == "") print "1 - - missing answer of the directors before the delete"
      if (!full) print "1 - - missing sample of all " want " directors after the new one came"
    }' "$1"
}

# survival_director_faults reads the directors log lines from $1 (UTC) for a
# domain $2 that moved and a wait for the join that ran out: "count first last
# what" each, a line in two files once.
survival_director_faults() {
  local from=$1 dom=$2; shift 2
  { cat "$@" 2>/dev/null || true; } | sed 's/^\[[^]]*\] //' |
    { grep -E '"msg":"director: (domain moved, |no seed answered a join in join_ready_wait)' || true; } | awk '!seen[$0]++' |
    awk -v from="${from:0:19}" -v dom="$dom" '
      { match($0, /"time":"[^"]*/); t = substr($0, RSTART + 8, 19); if (t < from) next
        if (index($0, "domain moved, ")) { if (!index($0, "\"domain\":\"" dom "\"")) next; w = "director notices that the domain moved" }
        else w = "waits for the join that ran out"
        if (!(w in n) || t < f[w]) f[w] = t
        if (t > l[w]) l[w] = t
        n[w]++ }
      END { for (w in n) print n[w], f[w] "Z", l[w] "Z", w }' | sort -k4
}

# survival_director_join prints, from a director's log, when its join began,
# when it joined, and the ms between: "none" for what the log does not have.
survival_director_join() {
  awk '
    function ms(t) { return (substr(t, 12, 2) * 3600 + substr(t, 15, 2) * 60 + substr(t, 18, 6)) * 1000 }
    function at() { match($0, /"time":"[^"]*/); return substr($0, RSTART + 8, RLENGTH - 8) }
    /"msg":"director: ring join started"/ && a == "" { a = at() }
    /"msg":"director: joined ring"/ && b == "" { b = at() }
    END {
      if (a != "" && b != "") { d = ms(b) - ms(a); if (d < 0) d += 86400000; d = sprintf("%.0f", d) } else d = "none"
      print (a == "" ? "none" : a), (b == "" ? "none" : b), d
    }' "$1"
}

# survival_sessions_dropped sorts the sessions the IMAP driver lost in a job log
# by what ended them, as "count first last what": broken connections (a resumed
# session that lost its command included), refused logins, commands the server
# refused, and sessions the driver left because its own count did not match.
survival_sessions_dropped() {
  { grep -E '"msg":"imap( idle)?: (session dropped|stream ended)' "$1" || true; } | awk '
    function field(k) { if (!match($0, "\"" k "\":\"")) return ""; v = substr($0, RSTART + RLENGTH); return v }
    {
      t = substr(field("time"), 1, 19)
      c = field("command"); sub(/".*/, "", c)
      e = field("err"); sub(/","at":".*/, "", e)
      if (c == "connect" || c == "LOGIN" || e ~ /imap( idle)?: (login|dial|greeting)/) w = "logins refused"
      else if (e ~ / reports [0-9]+ messages, this client added / || e ~ /EXISTS fell below the count/) w = "sessions left by the client over its own count"
      else if (e ~ /Server restarted/) w = "sessions broken"
      else if (e ~ /(: |: a[0-9]+ )(NO|BAD)( |$)/) w = "commands refused"
      else w = "sessions broken"
      if (!(w in n) || t < f[w]) f[w] = t
      if (t > l[w]) l[w] = t
      n[w]++
    } END { for (w in n) print n[w], f[w] "Z", l[w] "Z", w }' | sort -k4
}

# survival_early_logins prints, from lookups.txt ($1), the samples in which the
# new director $2 had answered a login while it was not Ready.
survival_early_logins() {
  awk -v new="$2" '$2 == new && $3 > 0 { if (!n++) f = $1; l = $1 }
    END { if (n) printf "%d %ss %ss samples with logins answered by the new director before it was Ready\n", n, f, l }' "$1"
}

# survival_login_waits prints, for the logins of users u$2..u$3@$4 in an
# imap-login log whose password was accepted from $5 up to $6 (UTC, empty for no
# end): count, those not sent to a backend, the longest wait in ms, its time and user.
survival_login_waits() {
  awk -v lo="$2" -v hi="$3" -v dom="$4" -v from="${5:0:19}" -v to="${6:0:19}" '
    function field(k) { if (!match($0, "\"" k "\":\"[^\"]*")) return ""; return substr($0, RSTART + length(k) + 4, RLENGTH - length(k) - 4) }
    function ms(t) { return (substr(t, 12, 2) * 3600 + substr(t, 15, 2) * 60 + substr(t, 18, 6)) * 1000 }
    /"msg":"login: auth"/ && /"result":"ok"/ {
      u = field("user"); split(u, p, "@"); num = substr(p[1], 2) + 0
      if (p[2] != dom || num < lo || num > hi) next
      t = field("time"); s = substr(t, 1, 19)
      if (s < from || (to != "" && s >= to)) next
      n++; at[field("sid")] = t; who[field("sid")] = u; next
    }
    /"msg":"login: session routed"/ {
      k = field("sid"); if (!(k in at)) next
      d = ms(field("time")) - ms(at[k]); if (d < 0) d += 86400000
      if (d >= max) { max = d; mt = at[k]; mu = who[k] }
      delete at[k]
    }
    END { left = 0; for (k in at) left++; printf "%d %d %.0f %s %s\n", n, left, max, (mt == "" ? "none" : mt), (mu == "" ? "none" : mu) }' "$1"
}

# survival_lock_holders prints the index lock refusals in backend logs from the
# load start ($1, UTC): EXPUNGE notices refused busy and passes dropped, per
# kind, user, folder and holder, as count first last kind user folder holder
# site from held_for (the last); "none" when there are none (#3092).
survival_lock_holders() {
  local from=$1; shift
  { cat "$@" 2>/dev/null || true; } |
    { grep -E '"msg":"(imap: fts notify failed|fts: index job dropped after repeated lock contention)"' || true; } | awk '!seen[$0]++' |
    awk -v from="${from:0:19}" '
      function f(k) { if (match($0, "\"" k "\":\"[^\"]*\"")) return substr($0, RSTART + length(k) + 4, RLENGTH - length(k) - 5); return "" }
      {
        t = substr(f("time"), 1, 19); if (t < from) next
        if (index($0, "fts notify failed")) {
          e = f("err"); if (!index(e, "resource is busy")) next
          kind = "expunge"; who = "unknown"; site = "unknown"; src = "unknown"; held = "unknown"
          if (match(e, /held by [^ ]+ \(site [^,]+, from [^)]+\) for [^ ]+/)) {
            split(substr(e, RSTART, RLENGTH), w, " ")
            who = w[3]; site = w[5]; sub(/,$/, "", site); src = w[7]; sub(/\)$/, "", src); held = w[9]
          }
        } else {
          kind = "dropped"; who = f("held_by"); site = f("held_site"); src = f("held_from"); held = f("held_for")
        }
        k = kind " " f("user") " " f("folder") " " who " " site " " src
        if (!(k in n) || t < fi[k]) fi[k] = t
        if (t >= la[k]) { la[k] = t; lh[k] = held }
        n[k]++; c++
      } END { for (k in n) print n[k], fi[k] "Z", la[k] "Z", k, lh[k]; if (!c) print "none" }' | sort -k4
}

# survival_search_rows prints the SEARCH row of the rows and its first error.
survival_search_rows() {
  awk '$1 == "first" { if (s) print; next } { s = ($1 == "SEARCH") } s' "$1"
}

# survival_rows prints the job summary's rows: operation, count, errors, max ms,
# and the first error under its row.
survival_rows() {
  awk '/^  "commands": \{/ { in_cmds = 1; next }
       in_cmds && /^  \}/ { in_cmds = 0 }
       in_cmds && /^    "[^"]*": \{/ { op = $0; sub(/^    "/, "", op); sub(/": \{.*/, "", op); fe = "" }
       in_cmds && /^      "count": / { n = $2; sub(/,$/, "", n) }
       in_cmds && /^      "errors": / { e = $2; sub(/,$/, "", e) }
       in_cmds && /^      "firstError": / { fe = $0; sub(/^      "firstError": /, "", fe); sub(/,$/, "", fe) }
       in_cmds && /^      "maxMs": / { m = $2; sub(/,$/, "", m); printf "%-28s %6s %6s %10s\n", op, n, e, m; if (fe != "") printf "%-28s first error %s\n", "", fe }' "$1"
}

# survival_counters prints each series' value before and after; a series not
# there before was 0.
survival_counters() {
  awk 'FILENAME == ARGV[1] { b[$1] = $2; next }
       { print $1, ($1 in b ? b[$1] : 0), $2; seen[$1] = 1; n++ }
       END { for (k in b) if (!(k in seen)) { print k, b[k], "gone"; n++ }; if (!n) print "none" }' "$1" "$2"
}

# survival_resume_window prints login.backend_resume_window from a rendered
# yarilo.yaml on stdin; nothing when the release has no such key.
survival_resume_window() {
  sed -n 's/^ *backend_resume_window: *\([0-9][0-9]*\).*/\1/p' | head -1
}

# survival_resumes prints a login component's resume lines: time, message,
# user, and the reason of a session not resumed or a refusal.
survival_resumes() {
  local l f v out
  { grep -E '"login: (session resumed|session not resumed|resume refused)"' "$1" || true; } | while IFS= read -r l; do
    out=""
    for f in time msg user reason; do
      v=$(sed -n 's/.*"'"$f"'":"\([^"]*\)".*/\1/p' <<< "$l")
      [ -n "$v" ] && out="${out:+$out }${v#login: }"
    done
    printf '%s\n' "$out"
  done
}

# survival_follow follows a job's or a pod's log into a file from its first
# line, a pod's with one stream per container; SURV_FOLLOWER is its pid.
survival_follow() {
  local n=1 args=()
  case "$1" in
    pod/*)
      n=$(kube get "$1" -o jsonpath='{range .spec.initContainers[*]}x{end}{range .spec.containers[*]}x{end}' | wc -c | tr -d ' ')
      [ "${n:-0}" -gt 0 ] || n=1
      args=(--all-containers=true --prefix) ;;
  esac
  kubectl -n "$NS" logs -f "$1" ${args[@]+"${args[@]}"} --tail=-1 --max-log-requests="$n" > "$2" 2>&1 &
  SURV_FOLLOWER=$!
}

# fts_follow_scan follows the log of each running backend container of
# SURV_FOLLOW (yarilo-fts alone by default) that has no follower yet: one file
# per container, pod, uid and restart, each line prefixed as kube logs --prefix
# does. A rotated log file is past kube logs' reach (#3116); a stream taken from
# the container's start keeps every line.
fts_follow_scan() {
  local dir=$1 c out name uid restarts running
  for c in ${SURV_FOLLOW:-yarilo-fts}; do
    while read -r name uid restarts running; do
      [ -n "$name" ] && [ -n "$running" ] || continue
      out="$dir/${c#yarilo-}-$name-${uid:0:8}-$restarts.log"
      [ -e "$out" ] && continue
      kubectl -n "$NS" logs -f "pod/$name" -c "$c" --prefix --tail=-1 > "$out" 2>&1 &
      echo "$!" >> "$dir/followers.pids"
    done < <(kube get pods -l app.kubernetes.io/component=backend -o jsonpath='{range .items[*]}{.metadata.name} {.metadata.uid} {range .status.containerStatuses[?(@.name=="'"$c"'")]}{.restartCount} {.state.running.startedAt}{end}{"\n"}{end}' 2>/dev/null || true)
  done
}

# fts_kept_logs prints each kept file's bytes, lines and the times of its first
# and last line: a stream that broke early shows as a last line before its pod
# ended, one past a rotation as a first line at the container's start.
fts_kept_logs() {
  local f
  for f in "$@"; do
    [ -e "$f" ] || continue
    printf '%s %s %s %s %s\n' "$(basename "$f")" "$(wc -c < "$f" | tr -d ' ')" "$(wc -l < "$f" | tr -d ' ')" \
      "$(head -1 "$f" | sed -n 's/.*"time":"\([^"]*\)".*/\1/p')" "$(tail -1 "$f" | sed -n 's/.*"time":"\([^"]*\)".*/\1/p')"
  done
}

# fts_follow_start scans for new yarilo-fts containers each
# SURV_FTS_FOLLOW_EVERY seconds until fts_follow_stop.
fts_follow_start() {
  local dir=$1
  mkdir -p "$dir"
  rm -f "$dir/stop"
  ( while [ ! -e "$dir/stop" ]; do
    fts_follow_scan "$dir"
    sleep "${SURV_FTS_FOLLOW_EVERY:-5}"
  done ) > /dev/null 2>&1 &
  echo "$!" > "$dir/scan.pid"
}

# fts_follow_stop ends the scan, then gives each follower $2 seconds to end
# with its stream.
fts_follow_stop() {
  local dir=$1 pid
  touch "$dir/stop"
  [ -s "$dir/scan.pid" ] && survival_unfollow "$(cat "$dir/scan.pid")" "${2:-5}"
  [ -s "$dir/followers.pids" ] || return 0
  while read -r pid; do survival_unfollow "$pid" "${2:-5}"; done < "$dir/followers.pids"
}

# survival_unfollow gives a follower $2 seconds to end with its stream, then stops it.
survival_unfollow() {
  local i
  for ((i = 0; i < $2; i++)); do
    kill -0 "$1" 2> /dev/null || break
    sleep 1
  done
  kill "$1" 2> /dev/null || true
  wait "$1" 2> /dev/null || true
}

# survival_whole_log says a job log starts with the driver's start line.
survival_whole_log() {
  head -1 "$1" | grep -q '"loadtest: starting"'
}

# survival_wrong sums the errors of the check rows: the wrong answers.
survival_wrong() {
  awk '$1 != "first" { op = $0; sub(/ +[0-9.]+ +[0-9.]+ +[0-9.]+$/, "", op); if (op ~ / check$/) n += $(NF - 1) } END { print n + 0 }' "$1"
}

# survival_resume_series is the pattern of a protocol's login resume series,
# its implicit-TLS twin (imaps, pop3s) included, for login_counters.
survival_resume_series() {
  printf '^yarilo_login_(sessions_resumed_total|sessions_dropped_total|resume_seconds_(count|sum)|leave_wait_closed_total|resume_skipped_total|sessions_unresumable_total|handshakes_backend_removed_total)\\{[^}]*protocol="%ss?"' "$1"
}
