#!/usr/bin/env bash
# One protocol conversation from a pod, through nc, for the stand's tools.
#
# A client that closes its side of the connection is taken by the login
# proxies for a client gone: the backend gets 5 s more and is then cut
# (clientGoneGrace, yarilo#1404). `printf … | nc` closes it as soon as the
# conversation is written, so any answer longer than 5 s came back cut
# (docs-internal#390). stand_session keeps its side open until the answer to
# the last command has arrived, or the limit has passed, and only then
# closes it.
#
# Sourced. Usage:
#   stand_session <pod> <container> <host> <port> <limit-seconds> <conversation> [done-regex]
# The conversation is written with printf %b; "-" takes it from stdin as it
# is, bytes unchanged. done-regex is the line that answers the last command,
# matched against the answer as sent, CR included; left out, it is the IMAP
# tagged answer to the last command's tag. An empty one is refused: the nc in
# the image is busybox's, which keeps running after the server closes until
# its own input ends, so a wait for the close lasts the whole limit
# (docs-internal#442). A conversation that ends in QUIT names the answer to it,
# "^221 " for LMTP. The replies go to stdout as the
# server sent them; stderr gets one line, "stand_session: <host>:<port>
# <seconds>s", how long the conversation took from the first byte sent to the
# last read.
# YARILO_NS names the namespace (yarilo-sb), KCFG a kubeconfig when set.

stand_session() {
  local pod=$1 ctr=$2 host=$3 port=$4 limit=$5 conv=$6 done_re dir conn end
  dir=$(mktemp -d)
  if [ "$conv" = - ]; then
    cat >"$dir/conv"
  else
    printf '%b' "$conv" >"$dir/conv"
  fi
  if [ $# -ge 7 ]; then
    done_re=$7
    if [ -z "$done_re" ]; then
      echo "stand_session: an empty done-regex waits out the whole limit; name the answer to the last command" >&2
      rm -rf "$dir"
      return 2
    fi
  else
    # The tag's line ends in CR LF on the wire; the CR is matched as sent.
    done_re="^$(tr -d '\r' <"$dir/conv" | awk 'NF { t = $1 } END { print t }') (OK|NO|BAD)( |"$'\r'"?\$)"
  fi
  local started
  started=$(stand_session_now)
  mkfifo "$dir/to"
  kubectl ${KCFG:+--kubeconfig="$KCFG"} -n "${YARILO_NS:-yarilo-sb}" exec -i "$pod" -c "$ctr" -- nc "$host" "$port" <"$dir/to" >"$dir/out" 2>&1 &
  conn=$!
  # Descriptor 9: a fixed one, as the bash a Mac ships (3.2) allocates
  # none; the stand's LMTP tools hold 3 and 4.
  exec 9>"$dir/to"
  cat "$dir/conv" >&9
  end=$((SECONDS + limit))
  # The answer is kept byte for byte in a file, read for the line that answers
  # the last command; the connection ending first ends the wait too.
  while kill -0 "$conn" 2>/dev/null; do
    # The file itself, not a pipe: grep -q leaves at the match, and under a
    # caller's pipefail the writer of a long answer dying of SIGPIPE read as
    # no match (docs-internal#391).
    if grep -aqE "$done_re" "$dir/out"; then
      break
    fi
    if [ "$SECONDS" -ge "$end" ]; then
      echo "stand_session: no answer to the last command in ${limit}s" >&2
      break
    fi
    sleep 0.1
  done
  # Only now the client's side closes; what the server still sends before it
  # closes is kept within what is left of the limit.
  exec 9>&-
  while kill -0 "$conn" 2>/dev/null && [ "$SECONDS" -lt "$end" ]; do
    sleep 0.1
  done
  kill "$conn" 2>/dev/null || true
  wait "$conn" 2>/dev/null || true
  cat "$dir/out"
  rm -rf "$dir"
  echo "stand_session: $host:$port $(awk -v a="$started" -v b="$(stand_session_now)" 'BEGIN { printf "%.3f", b - a }')s" >&2
}

# stand_session_now is the time in seconds, with a fraction where the shell
# has one (bash 5); the bash a Mac ships counts whole seconds.
stand_session_now() {
  if [ -n "${EPOCHREALTIME:-}" ]; then
    echo "${EPOCHREALTIME/,/.}"
  else
    date +%s
  fi
}
