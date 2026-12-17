#!/usr/bin/env bash
# The auth outage run's report (auth-outage.sh), from its directory:
#   - logins per 30 s window from the warm start, per set and result;
#   - per sampler interval, the auth pods' outage answers by result, their
#     skipped lookups, their passdb calls by driver and result (ok, fail and
#     next are the database's answers, error is none) and their CPU;
#   - each passdb answer from an expired entry 240 s or more after the cut,
#     with its user, from the auth pods' debug lines;
#   - one prober login's time per set, phase and result;
#   - the lines the run is judged by: warm logins from the cache from the
#     cut to the end of the window, cold logins a temporary failure all
#     through the cut and none longer than 20 s, every login back
#     within a minute of the policy coming out.
#
# Usage: bash hack/stand/auth-outage-report.sh <out-dir>

set -u
W="${1:?output directory}"
EVERY="${YARILO_OUTAGE_EVERY:-30}"
[ -s "$W/marks.txt" ] || { echo "auth-outage-report: no marks.txt in $W" >&2; exit 1; }
read -r T0 T_CUT T_BACK < "$W/marks.txt"
TTL=60
OUTAGE=180
[ -s "$W/window.txt" ] && read -r TTL OUTAGE < "$W/window.txt"
cat "$W"/prober-*.txt 2>/dev/null | awk 'NF >= 4 && $1 ~ /^[0-9]+$/' | sort -n -k1,1 > "$W/logins.txt"
[ -s "$W/logins.txt" ] || { echo "auth-outage-report: no prober lines in $W" >&2; exit 1; }

echo "== logins per ${EVERY} s window (seconds from the warm start; cut at +$((T_CUT - T0)), back at +$((T_BACK - T0)))"
awk -v t0="$T0" -v cut="$T_CUT" -v back="$T_BACK" -v every="$EVERY" '
  { w = int(($1 - t0) / every); r = ($4 ~ /^ERR/) ? "ERR" : $4; n[w, $3, r]++; if (w > last) last = w }
  END {
    printf "%-7s %-6s | %-24s | %-24s\n", "from", "phase", "warm OK/TEMP/REFUSED/ERR", "cold OK/TEMP/REFUSED/ERR"
    for (w = 0; w <= last; w++) {
      s = t0 + w * every
      ph = (s < cut) ? "warm" : (s < back) ? "cut" : "back"
      printf "+%-6d %-6s | %5d %5d %5d %5d     | %5d %5d %5d %5d\n", w * every, ph,
        n[w, "warm", "OK"], n[w, "warm", "TEMP"], n[w, "warm", "REFUSED"], n[w, "warm", "ERR"],
        n[w, "cold", "OK"], n[w, "cold", "TEMP"], n[w, "cold", "REFUSED"], n[w, "cold", "ERR"]
    }
  }' "$W/logins.txt"

echo
echo "== auth pods per sampler interval (seconds from the cut): outage answers by result, skipped lookups, CPU cores per pod"
if [ -s "$W/samples.txt" ]; then
  awk -v cut="$T_CUT" '
    {
      t = $1; pod = $2; s = $3; v = $4
      if (!(t in seen)) { seen[t] = 1; times[++nt] = t }
      val[t, pod, s] = v; pods[pod] = 1
      if (s ~ /^yarilo_auth_cache_outage_answers_total/) {
        match(s, /result="[^"]*"/); res = substr(s, RSTART + 8, RLENGTH - 9)
        match(s, /kind="[^"]*"/); kind = substr(s, RSTART + 6, RLENGTH - 7)
        key[s] = kind "/" res; keys[kind "/" res] = 1
      } else if (s ~ /^yarilo_auth_backend_unreachable_skips_total/) {
        match(s, /kind="[^"]*"/); kind = substr(s, RSTART + 6, RLENGTH - 7)
        skey[s] = kind; skeys[kind] = 1
      } else if (s ~ /^yarilo_auth_passdb_seconds_count/) {
        match(s, /driver="[^"]*"/); drv = substr(s, RSTART + 8, RLENGTH - 9)
        match(s, /result="[^"]*"/); res = substr(s, RSTART + 8, RLENGTH - 9)
        pkey[s] = drv "/" res; pkeys[drv "/" res] = 1
      }
    }
    function delta(sk, pod, a, b) {
      if (!((b, pod, sk) in val)) return 0
      return val[b, pod, sk] - (((a, pod, sk) in val) ? val[a, pod, sk] : 0)
    }
    END {
      for (i = 2; i <= nt; i++) {
        a = times[i - 1]; b = times[i]; line = ""; skips = ""; calls = ""
        delete d; delete sd; delete pd
        for (sk in key) for (pod in pods) d[key[sk]] += delta(sk, pod, a, b)
        for (sk in skey) for (pod in pods) sd[skey[sk]] += delta(sk, pod, a, b)
        for (sk in pkey) for (pod in pods) pd[pkey[sk]] += delta(sk, pod, a, b)
        for (k in keys) if (d[k] != 0) line = line " " k "=" d[k]
        for (k in skeys) if (sd[k] != 0) skips = skips " " k "=" sd[k]
        for (k in pkeys) if (pd[k] != 0) calls = calls " " k "=" pd[k]
        cpu = ""
        for (pod in pods) {
          c = "process_cpu_seconds_total"
          if (((a, pod, c) in val) && ((b, pod, c) in val)) cpu = cpu sprintf(" %s=%.2f", pod, (val[b, pod, c] - val[a, pod, c]) / (b - a))
        }
        printf "%+6d answers:%s | skipped:%s | passdb calls:%s | cpu:%s\n", b - cut, (line == "" ? " none" : line), (skips == "" ? " none" : skips), (calls == "" ? " none" : calls), cpu
      }
    }' "$W/samples.txt"
else
  echo "no samples"
fi

echo
echo "== passdb answers from an expired entry 240 s or more after the cut, from the auth pods' debug lines"
if ls "$W"/expired-answers-*.txt > /dev/null 2>&1; then
  for f in "$W"/expired-answers-*.txt; do
    pod=${f##*/expired-answers-}
    awk -v pod="${pod%.txt}" '{ print $0, pod }' "$f"
  done | sort -n -k1,1 > "$W/expired-answers.txt"
  awk -v cut="$T_CUT" -v back="$T_BACK" -v ttl="$TTL" -v outage="$OUTAGE" '
    $2 == "passdb" && $1 >= cut + ttl + outage && $1 < back { n++; printf "  +%.1f s %s %s %s\n", $1 - cut, $3, $4, $5; per[$3]++ }
    $2 == "passdb" { all++ }
    END {
      printf "passdb answers from an expired entry: %d in all, %d at +%d s or later\n", all, n, ttl + outage
      for (u in per) printf "  per user: %s %d\n", u, per[u]
    }' "$W/expired-answers.txt"
else
  echo "no debug lines collected"
fi

echo
echo "== one prober login's time, ms (phases: warm before the cut; cut; back after the policy came out)"
awk -v cut="$T_CUT" -v back="$T_BACK" 'NF >= 5 {
    ph = ($1 < cut) ? "warm" : ($1 < back) ? "cut" : "back"
    r = ($4 ~ /^ERR/) ? "ERR" : $4
    k = $3 " " ph " " r; n[k]++; sum[k] += $5; if ($5 > max[k]) max[k] = $5; v[k, n[k]] = $5
  }
  END {
    printf "%-5s %-5s %-7s %6s %8s %8s %8s\n", "set", "phase", "result", "n", "mean", "p90", "max"
    split("warm cold", sets, " "); split("warm cut back", phs, " "); split("OK TEMP REFUSED ERR", rs, " ")
    for (i = 1; i <= 2; i++) for (j = 1; j <= 3; j++) for (q = 1; q <= 4; q++) {
      k = sets[i] " " phs[j] " " rs[q]; if (!n[k]) continue
      m = n[k]; for (x = 1; x <= m; x++) a[x] = v[k, x]
      for (x = 2; x <= m; x++) { y = a[x]; z = x - 1; while (z > 0 && a[z] > y) { a[z + 1] = a[z]; z-- } a[z + 1] = y }
      printf "%-5s %-5s %-7s %6d %8d %8d %8d\n", sets[i], phs[j], rs[q], m, sum[k] / m, a[int(0.9 * (m - 1)) + 1], max[k]
    }
  }' "$W/logins.txt"

echo
echo "== verdict lines"
awk -v cut="$T_CUT" -v back="$T_BACK" -v ttl="$TTL" -v outage="$OUTAGE" '
  function r(x) { return (x ~ /^ERR/) ? "ERR" : x }
  $3 == "cold" && $1 >= cut && $1 < back {
    cold[r($4)]++
    if (NF >= 5 && $5 > 20000) coldlong++
    if (NF >= 5 && $5 > coldmax) coldmax = $5
    coldlist = coldlist sprintf("  +%d %s %d ms\n", $1 - cut, $4, $5)
  }
  $3 == "warm" && $1 >= cut && $1 < back {
    if ($4 == "OK") { if ($1 > lastok[$2]) lastok[$2] = $1 }
    else if (!firstbad[$2] || $1 < firstbad[$2]) firstbad[$2] = $1
    if ($4 != "OK" && (!firstfail || $1 < firstfail)) firstfail = $1
  }
  $1 >= back { if ($4 != "OK" && $1 > lastbad) lastbad = $1; nback++ }
  END {
    printf "cold logins during the cut: OK %d, TEMP %d, REFUSED %d, ERR %d (want TEMP only)\n", cold["OK"], cold["TEMP"], cold["REFUSED"], cold["ERR"]
    printf "cold logins longer than 20 s: %d, the longest %d ms (want 0)\n", coldlong, coldmax
    printf "warm logins: each account OK from the cut until its window ended, then not OK; the window ends %d to %d s after the cut\n", outage, ttl + outage
    printf "  (an entry lives %d s from its last passdb answer, %d s more in an outage; a fresh entry answers without the passdb, so the last answer is up to %d s before the cut)\n", ttl, outage, ttl
    for (a in lastok) printf "  %-20s last OK +%d, first not OK %s\n", a, lastok[a] - cut, (firstbad[a] ? "+" (firstbad[a] - cut) : "none")
    for (a in firstbad) if (!(a in lastok)) printf "  %-20s no OK in the cut, first not OK +%d\n", a, firstbad[a] - cut
    printf "after the policy came out: %d logins, the last that was not OK at %s (want within 60 s)\n", nback, (lastbad ? "+" (lastbad - back) " s" : "none")
    printf "\neach cold login during the cut (seconds after the cut, result, time):\n%s", coldlist
  }' "$W/logins.txt"
