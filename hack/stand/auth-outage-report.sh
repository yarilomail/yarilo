#!/usr/bin/env bash
# The auth outage run's report (auth-outage.sh), from its directory:
#   - logins per 30 s window from the warm start, per set and result;
#   - per sampler interval, the auth pods' outage answers by result and CPU;
#   - the lines the run is judged by: no cold login other than TEMP during the
#     cut, when the warm set last logged in and first failed after the cut,
#     and how long after the policy came out every login succeeded again.
#
# Usage: bash hack/stand/auth-outage-report.sh <out-dir>

set -u
W="${1:?output directory}"
EVERY="${YARILO_OUTAGE_EVERY:-30}"
[ -s "$W/marks.txt" ] || { echo "auth-outage-report: no marks.txt in $W" >&2; exit 1; }
read -r T0 T_CUT T_BACK < "$W/marks.txt"
cat "$W"/prober-*.txt 2>/dev/null | awk 'NF == 4 && $1 ~ /^[0-9]+$/' | sort -n -k1,1 > "$W/logins.txt"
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
echo "== auth pods per sampler interval (seconds from the cut): outage answers by result, CPU cores per pod"
if [ -s "$W/samples.txt" ]; then
  awk -v cut="$T_CUT" '
    function series(s) { return s }
    {
      t = $1; pod = $2; s = $3; v = $4
      if (!(t in seen)) { seen[t] = 1; times[++nt] = t }
      val[t, pod, s] = v; pods[pod] = 1
      if (s ~ /^yarilo_auth_cache_outage_answers_total/) {
        match(s, /result="[^"]*"/); res = substr(s, RSTART + 8, RLENGTH - 9)
        match(s, /kind="[^"]*"/); kind = substr(s, RSTART + 6, RLENGTH - 7)
        key[s] = kind "/" res; keys[kind "/" res] = 1
      }
    }
    END {
      for (i = 2; i <= nt; i++) {
        a = times[i - 1]; b = times[i]; line = ""
        delete d
        for (sk in key) for (pod in pods) {
          if ((b, pod, sk) in val) d[key[sk]] += val[b, pod, sk] - (((a, pod, sk) in val) ? val[a, pod, sk] : 0)
        }
        for (k in keys) if (d[k] != 0) line = line " " k "=" d[k]
        cpu = ""
        for (pod in pods) {
          c = "process_cpu_seconds_total"
          if (((a, pod, c) in val) && ((b, pod, c) in val)) cpu = cpu sprintf(" %s=%.2f", pod, (val[b, pod, c] - val[a, pod, c]) / (b - a))
        }
        printf "%+6d answers:%s | cpu:%s\n", b - cut, (line == "" ? " none" : line), cpu
      }
    }' "$W/samples.txt"
else
  echo "no samples"
fi

echo
echo "== verdict lines"
awk -v cut="$T_CUT" -v back="$T_BACK" '
  $3 == "cold" && $1 >= cut && $1 < back { cold[($4 ~ /^ERR/) ? "ERR" : $4]++ }
  $3 == "warm" && $1 >= cut && $1 < back {
    if ($4 == "OK" && $1 > lastok) lastok = $1
    if ($4 != "OK" && (!firstfail || $1 < firstfail)) firstfail = $1
  }
  $1 >= back { if ($4 != "OK" && $1 > lastbad) lastbad = $1; nback++ }
  END {
    printf "cold logins during the cut: OK %d, TEMP %d, REFUSED %d, ERR %d\n", cold["OK"], cold["TEMP"], cold["REFUSED"], cold["ERR"]
    printf "warm logins during the cut: last OK at %s, first failure at %s (seconds after the cut)\n",
      (lastok ? "+" (lastok - cut) : "none"), (firstfail ? "+" (firstfail - cut) : "none")
    printf "after the policy came out: %d logins, the last that was not OK at %s\n", nback, (lastbad ? "+" (lastbad - back) " s" : "none")
  }' "$W/logins.txt"
