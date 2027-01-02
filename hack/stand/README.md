# Stand measurement tooling

A window is a set of arms run back to back in one slot. `ab-arm.sh` is one arm:
it deploys a tag, restores the same start, runs the three storage types under
imaptest, and records what each run cost.

Windows run on the runner (`sb-run-01`), from a clean checkout, with
`YARILO_ARM_COMMIT` pinned to the commit the tooling was read at. A window that
runs from a laptop measures the same cluster with different tooling, and the
checkout guard then guards nothing.

## The rollout step

Every deploy of a tag goes through `stand_deploy` in `deploy.sh`: the acceptance
run, an arm of a window, the MAILCRYPT window's restore and the re-encryption
scenarios.

- A release left `pending-*` by a cut-off helm stops the step. Clearing it is a
  manual act: delete the pending revision's `sh.helm.release.v1.yarilo.vN`
  Secret, repeat the same upgrade, and say so in the run's row.
- The images the chart renders are pulled first, by a pod per node asking no
  CPU (`prepull.txt`). The node has no room for an old and a new backend pod at
  once; a pull the new pods waited on held `yarilo-backend-1` down for 3.5
  minutes (2026-11-19).
- `backend-downtime.txt` holds the seconds each backend pod was not Ready
  during the upgrade, and `backend-pending.txt` how long each new pod waited
  to be scheduled and to be Ready; both go into the run's row. A StatefulSet
  stops a pod before it starts its successor, so a few seconds a pod are the
  design; time pending is a wait for CPU.
- A backend pod the rollout left on an older revision and not Ready is
  deleted, and the step waits for its replacement: an `OrderedReady`
  StatefulSet never replaces such a pod (#2129). The run's log gets a
  `-- replaced <pod>` line. The step then passes only when the backends and
  every Deployment settle and no pod is stale, even though helm's wait failed.

## A red run

A run that fails is kept as it failed, in this order:

1. The logs of every pod go to the run's output first, previous containers
   included, with `kubectl get pods -o wide` and the namespace's events.
2. Then the failure is reported, from what was kept.
3. Only then may a pod be restarted, the stand redeployed or the run repeated.

A restart before the first step loses the only record of the failure: the
stand's logs are not shipped anywhere else (docs-internal#389).

## The arm

```
KUBECONFIG=~/.kube/sbox.yaml \
  bash hack/stand/ab-arm.sh <arm-label> <image-tag> <out-dir>
```

An arm that fails past its checkout leaves `<out-dir>/snap-<arm>/`: pods and
workloads wide, the namespace events by time, `helm status`, and `describe`,
`logs` and `logs --previous` of every pod that is not ready. It is taken in the
exit trap, before anything else touches the stand; a window script that stops
on a failed arm keeps the stand as the snapshot shows it.

| knob | default | what it changes |
|:---|:---|:---|
| `YARILO_ARM_FILL` | 200 | messages per account before the runs; 0 measures the login path on empty mailboxes |
| `YARILO_ARM_REPEATS` | 1 | runs per type; each run gets its own name, counters, log and profile |
| `YARILO_ARM_KEEP_STORE` | 0 | take the previous arm's mailboxes instead of wiping and filling |
| `YARILO_ARM_TYPES` | `mdbox maildir sdbox` | which storage types the arm wipes, fills and runs |
| `YARILO_ARM_OVERLAY` | - | a second values file from `helm_values/values-sandbox-<name>.yaml` |
| `YARILO_ARM_BLOCKPROFILE` | 0 | the profiling overlay; this makes the arm a latency arm, not a throughput one |
| `YARILO_ARM_CHART` | this checkout | a checkout whose `helm/` and `helm_values/` the arm deploys; checked clean and named in the arm's output as `-- chart:` |
| `YARILO_ARM_CLIENTS` | 50 | imaptest clients, as in `hack/imaptest/job.yaml`; imaptest runs a closed loop, so fewer clients do not by themselves unload the node (docs-internal#421) |
| `YARILO_ARM_IMAPTEST_IMAGE` | job.yaml's | the imaptest image, by digest; `compress-window.sh` sets the 0kaba0hub/imaptest build, whose client keeps its plan while COMPRESS is pending and goes on after a refused one (docs-internal#435, #439) |
| `YARILO_ARM_COMPRESS` | 0 | the percentage of imaptest's plan that sends `COMPRESS DEFLATE`, once a connection; 100 compresses every session |
| `YARILO_ARM_OVERLAY_FILE` | - | the file for the `login-memory` overlay, which the COMPRESS window writes into its own directory; no other overlay reads it |
| `YARILO_ARM_LOGIN_MID` | 0 | also reads the login path's `/metrics` at 30 s and 60 s into the run, as `loginmetrics-<arm>-<type>-mid{30,60}-<pod>.txt`: sessions and memory are gauges, gone by the run's end |
| `YARILO_ARM_LOGIN_SAMPLE` | 0 | also reads the imap-login pods' `/metrics` every that many seconds through the run, for the most one pod held over the whole arm; the COMPRESS window sets 5 |

### What an arm captures

Every run of a type, beside the backend CPU profile from 20 s for 40 s:

- `loginprofile-<arm>-<type>-<pod>-req40s.pprof`: a CPU profile of every
  imap-login, auth and director pod over the same 40 s, and
  `loginmetrics-<arm>-<type>-{before,after}-<pod>.txt`, their `/metrics` either
  side of the run. Read with `wget` inside the pod.

With `YARILO_ARM_BLOCKPROFILE=1` or an overlay named `blockprofile*`, also:

- `block-…` and `loginblock-…`: block profiles of the backend and the login
  path pods from 20 s for 40 s, inside the load.
- `loginmetrics-<arm>-<type>-blk{0,1}-<pod>.txt` at 20 s and 60 s, with the
  times in `blkwin-…`: the logins inside the block window, so blocked time
  reads per login.
- `sched-<arm>-<type>-{20s,60s}.txt`: a one-second `/debug/pprof/trace` of
  every backend pod at 20 s and 60 s, read by `schedwait` into runnable-to-
  running waits (count, p50, p99, max, sum), beside `logins_bracket`, the
  `backend_preamble` logins across the trace. The image does not publish
  `/sched/latencies:seconds`, and this is the same quantity. It is a rough
  figure: one second on one pod, and two seconds of the same arm have differed
  by 1.5×. The tracer is on for those two seconds only. The traces stay as
  `schedtrace-…out`.

`schedwait` must be on the runner's PATH:

```
(cd hack/stand/schedwait && GOOS=linux go build -o ~/bin/schedwait .)
```

### A release's arm

A release window runs the last release as arm A with its own chart and values,
under this tooling: a worktree at the release tag beside the runner's checkout.

```
git -C ~/stand worktree add ~/stand-v2.4.4 v2.4.4
YARILO_ARM_CHART=~/stand-v2.4.4 bash hack/stand/ab-arm.sh A1 2.4.4 <out-dir>
```

### The release window

```
KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/release-window.sh <cut-tag> <last-release> <out-dir>
```

A1 (the last release, its own chart from a `stand-v<last-release>` worktree
beside the checkout) / B (the cut image) / A2 (the last release, same slot as
B), `store-parallel.sh` after each, and the stand goes back to the cut through
`stand_deploy`. Each arm keeps every container's log of every backend pod in
`logs-<arm>/` before the next arm's deploy replaces the pods, whether the arm
passed or not (every running pod of the namespace, not only the backends),
every metrics page of every pod whole in `metrics-<arm>/<pod>-<port>.prom`
(an arm's pods are fresh, so a page read at its end is the arm's total), and
the index files of every account (`yarilo.index`, `.log`,
`.log.2`, no bodies) in `index-<arm>.tgz` before the next arm empties them. Each A arm runs on a store its own release filled: before A1
the window empties every account of the test domains and the public namespace,
which the scenarios write with the cut, and each arm empties the mailbox its
seed fills. No arm runs the last release on a store the cut wrote: the old
release is not meant to read it (#2685); the report says so in one line.
`progress.txt` holds a line a step; a failed arm leaves `snap-<arm>/` and
stops the window.

After `store-parallel.sh`, each arm runs `protocol-mix.sh` (docs-internal#652
§8.3): the mix accounts are emptied, the POP3 accounts (u31-35, u81-85,
u131-135, one range per storage type) get 40 messages each, then 180 s of
full POP3 sessions and 180 s of held ManageSieve clients (u136-140, one client
per account: two clients of one user write under one lock). The rates
go to `mix.txt`: POP3 logins and RETR per second, ManageSieve commands per
second. More clients than accounts, a command error or a wrong answer fails
the arm. Before the stand
goes back to the cut, `mix-compare.txt` gives B against the lower A for each
rate, with FAIL when B is more than 10 % under it. `YARILO_WINDOW_MIX=0`
leaves the mix out.

### Overlays

`YARILO_ARM_OVERLAY=<name>` lays `helm_values/values-sandbox-<name>.yaml` over the
stand's values for one arm; `ab-arm.sh` refuses an overlay carrying keys outside
the ones allowed for it. An overlay is never deployed on its own.

- `no-protocol-rule` (#2227): the stand's `components.auth.passdb` list without
  the per-protocol rule, the two `CASE %s` lines, to price the userdb lookup the
  rule adds to every login. It repeats the whole list because helm replaces
  lists, so keep it in step with `values-sandbox.yaml`: the only difference is
  those two lines.
- `blockprofile-auth248`: the block profile overlay with auth as 2.4.8
  deployed it on the stand, one replica and the in-process cache, so a B arm
  can be read with the 2.4.8 auth topology (docs-internal#421).

## The COMPRESS window

```
screen -dmS compress bash -lc 'cd ~/stand && KUBECONFIG=~/.kube/sbox.yaml \
  bash hack/stand/compress-window.sh <image-tag> <out-dir> > <out-dir>.out 2>&1'
```

`bash -lc`: kubectl and helm live in `~/bin` on the runner, which only a login
shell puts on `PATH`. The window checks every command it calls before its
first step and names the one missing.

Four arms on one image, one storage type (`YARILO_COMPRESS_TYPE`, mdbox):
N without the multiplexed backend stream (the `compress-off` overlay), M with
it and imaptest plain, C with it and imaptest sending `COMPRESS DEFLATE` on
every connection, and Cp, C again with the login pod's memory limit cut so the
guard crosses its line. Cp's limit comes from C: the guard's line
(`YARILO_COMPRESS_SHARE`, 0.8, of a `GOMEMLIMIT` that is 90 % of the
container's limit) is set at `YARILO_COMPRESS_CPRIME_FACTOR` (0.85) of the most
C held on one pod. The window writes it as the `login-memory` overlay into its
own directory (`values-login-memory.yaml`) and hands it to the arm through
`YARILO_ARM_OVERLAY_FILE`. Each arm reads the login metrics at 30 s and 60 s
and the imap-login restart counts before and after; `compress-report.sh`
writes `report.txt`:

- per arm, the imap-login pods' CPU over the run and per login, the guard's
  `NO [LIMIT]` count (`no_limit`), and the compressor's bytes and ratio;
- at 30 s and 60 s, sessions, compressed sessions, the memory the Go runtime
  holds summed and per session, and the most one pod holds of its `GOMEMLIMIT`;
- one compressed session's memory: C less M at the same second, over C's
  compressed sessions, for each second on its own;
- for C and Cp, the restarts the arm added and any container whose last end
  was not a plain exit, and the sessions that went on uncompressed;
- the room the guard's line leaves under the container's limit, in MiB and in
  compressed sessions at that second's figure, on C's limit and on Cp's.

With `YARILO_ARM_LOGIN_SAMPLE` the report also has, per arm, the sample over
the run where one pod held the most, the sessions and compressed sessions at
it, and the COMPRESS answers, OK and refused.

`YARILO_COMPRESS_ARMS` runs some of the arms (`C Cp`), in the window's order;
`YARILO_COMPRESS_CPRIME_LIMIT_MIB` gives Cp's limit instead of the one derived
from C, which the window still writes beside it. At the end the window writes
the report and puts the stand back on its own values; a failed arm stops it
with a snapshot in `snap-<arm>` and leaves the stand as it is.

Lines with `Error` or `BYE` in an arm's imaptest log go to `errors-<arm>.txt`.

## The MAILCRYPT window

```
KUBECONFIG=~/.kube/sbox.yaml YARILO_ARM_COMMIT=$(git rev-parse HEAD) \
  bash hack/stand/mailcrypt-window.sh <image-tag> <out-dir>
```

A1 B1 A2 B2 A3 in one slot on one image: each change of `storage.mail_crypt.write`
is crossed twice in each direction.

- Every arm mounts the same keys (`mailcrypt-keys` overlay); B arms write age
  (`mailcrypt-write`), and the two overlays differ in `write` alone, which a
  test holds. Each arm wipes and fills, so A2 and A3 read no ciphertext from the
  B arm before them.
- `mailcrypt-keys.sh` makes the one-time hybrid age key under umask 077, never
  printed, into Secret `yarilo-mail-crypt-window`, with the reference-format
  test key of `internal/mailcrypt/refstream/testdata`. The window deletes it
  after putting the stand back on its own values. A row names the key's type
  only.
- `watch-tmp.sh` samples `/tmp` in every pod, one container a pod, every 15 s,
  through all five arms alike; `tmp-peak.txt` is each pod's peak.
- Every arm writes `disk-<arm>.txt` after the fill: per type, the message
  files' bytes and count (maildir `cur/` and `new/`, sdbox `u.*`, mdbox `m.*`,
  no indexes) and the accounts' du. B's bytes less A's over the messages filled
  is what age costs a message.
- `crypt-checks.sh` after each B arm: `yarctl config check` exits 0,
  `mailbox_crypt_sealed_total` grew and `mailbox_crypt_failed_total` is 0, no
  message file of the arm is plaintext, disk = index, RFC822.SIZE is the
  plaintext size, and a reference-format file in a maildir INBOX reads whole
  and in part through FETCH. PASS/FAIL lines in `crypt-<arm>.txt`.

The reference check alone, without a window, on the `mailcrypt-keys` overlay
(reference keys set, nothing written encrypted), with the same one-time Secret
and the same restore:

```
KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/mailcrypt-reference-check.sh <image-tag> <out-dir>
```

Result in `crypt-reference.txt`.

## The re-encryption scenarios

```sh
screen -dmS crypt bash -lc "cd ~/stand && KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/crypt-scenarios.sh <tag> ~/windows/<name>"
```

The six rows of MAILCRYPT §13.12, each a PASS or FAIL line in
`crypt-scenarios.txt` naming the image and the status counts before and after:

| Row | Passes when |
|:---|:---|
| `mixed-<type>` | a folder of plaintext and age mail on each type is rewritten: plain 0, other_key 0, failed 0 |
| `speed` | messages a second for each type and source state (plain to age, the old key to the new, age to plain), nine figures, and status on a user of `CRYPT_BIG` (10000) messages, which says nothing of larger mailboxes (owner, 2026-11-19) |
| `load-<type>` | on each type, a user of imaptest's range is re-encrypted while imaptest runs: running when the job starts and when it ends, or the row fails; a rerun after the load leaves plain 0 and imaptest logged no error |
| `kill` | the backend pod holding a running job is deleted; the rerun finishes, plain 0, failed 0 |
| `rotate` | a new key beside the old (`mailcrypt-keys.sh rotate-add`), `--all`: other_key 0 and reference 0; the old key removed (`rotate-drop`): no_key 0 |
| `plain` | `--all --to plain` leaves no encrypted message |
| `cleanup` | the stand is back on its values and the Secret is gone; a restore or a delete that did not finish, or encrypted mail left, is a FAIL and the run exits 1 |

After each row, and before each deploy and restart, every container's log of
every backend pod goes to `logs/<row or step>/<container>-<pod>.log`: a message
a job failed is named only in backend-api's, a client's error only in its
protocol's, and a restart takes the logs with it.

Before the rows, the run checks the stand live: backend-api answers `crypt
keys`, a hybrid key is the one new mail is sealed to, and a delivery under
`write: age` counts as current.

The keys live in Secret `yarilo-mail-crypt-window` for the run only, made by
`mailcrypt-keys.sh` with `age-keygen` (in `~/bin` on the runner) and never
printed. However the run ends, it removes them only when `status --all` shows
no encrypted message; otherwise the stand stays on its keys with write off
(`values-sandbox-mailcrypt-keys.yaml`), the Secret is kept and a `cleanup` FAIL
names the users holding encrypted mail. The run's own rows go to docs-internal
`stand-runs.md` with the downtime of each deploy.

Each run adds `CRYPT_LOAD_N` (1000) messages to the first user of every
imaptest range and fills its own users: imaptest figures after it are not
comparable with rows before it.


`CRYPT_ONLY=load` runs only the keys, the `load-<type>` rows and the way back
to plaintext, `CRYPT_LOAD_ROUNDS` times over `CRYPT_TYPES` (default all three).
A round past the first is named `load-<type>-r<round>`, with its own
`imaptest-load-<type>-r<round>.log`. It is a reproduction run for a fault seen
once under load (#2700), not the scenario set, and its rows do not stand for one:

```sh
CRYPT_ONLY=load CRYPT_TYPES=maildir CRYPT_LOAD_ROUNDS=5 bash hack/stand/crypt-scenarios.sh <tag> ~/windows/<name>
```

## The acceptance run

```
KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/accept.sh <image-tag> <out-dir>
```

`ACCEPT_VALUES="<file> <file>"` adds values files, in that order, on top of
`values-sandbox.yaml`, for a run that compares one stand setting with another.
The tooling line of the run names them.

`MDBOX_DOMAIN`, `MAILDIR_DOMAIN` and `SDBOX_DOMAIN` (`d00001.test` to
`d00003.test`) are the domains the run loads, `ACCEPT_HOME_ROOT`
(`/var/mail/vhosts`) the directory above them. The rows with an account of
their own stay on `d00001.test`.

`ACCEPT_CHART=<checkout>` deploys that checkout's `helm/` and
`helm_values/` instead of this one's, as `YARILO_ARM_CHART` does for an arm:
an image older than a chart key does not start with the newer chart
(`config: unknown key(s)`). The checkout must be clean. The run prints the
chart's commit and the image tag before the deploy. Without it nothing
changes.

`MX_PROBE_IMAGE` (`alpine:3.25`) is the image of the pod that sends the
letters of the policyd rows to relay-mx. The script does not attach to the
pod: it waits up to `MX_PROBE_WAIT` seconds (120) for the pod to end, reads
the transcript from its log and deletes the pod.

Without `kubectl` in `PATH` the script stops at once with exit 2 and says
so; on the runner `kubectl` is `~/bin/kubectl`, which a non-login ssh shell
does not have in `PATH`.

What a rollout after a merge must pass, judged and written as `PASS`/`FAIL`/`SKIP`
lines in `<out-dir>/verdict.txt`; the script exits 1 when any fails. `SKIP` is a
criterion that cannot run yet, with its reason, counted apart. On the
runner, like a window, and recorded in docs-internal `stand-runs.md` and on the
issue it verifies.

| Criterion | How |
|:---|:---|
| smoketest: `SMOKE_CHECKS` passed, 0 failed, and skipped exactly the oauth2 rows named in `SMOKE_OAUTH2_SKIPS` and the rows the run makes later, named in `SMOKE_LATER_SKIPS`, on mdbox, maildir, sdbox; the verdict reads `70 passed, 0 failed, 4 skipped (oauth2, and the rows run later)`, and any other skip fails however the counts add up | `hack/smoketest/run.sh` per type, without the OAuth2 overlay |
| smoketest rows run after the load: exactly the `SMOKE_LATER_SKIPS` rows ran, by name, and passed; the warden unblock row fails one login on purpose, so it runs after imaptest and the JMAP load, and clears the penalty by a good login when it fails | `hack/smoketest/run.sh` with `-only=warden -warden-unblock` |
| disk = index on maildir and sdbox | file count against `yarctl backend folder info` |
| mail between mailboxes reaches the relay as its sender | from the runner with `curl`: u1→u51, u51→u101, u101→u1 over SMTP 587 and over JMAP (`Email/set` and `EmailSubmission/set` with `"emailId":"#d"` in one request, a Bcc to the third user), each with its own password, then u1→u51 over both logged in as `u1@d00001.test*<submission_relay_master_user>`; every copy must reach INBOX without a Bcc header and is expunged, and relay-mta's `sasl_username` lines since the first send must be exactly the senders, never the master user (#2273). The master password is read from Secret `yarilo-submission-relay` and given to `curl` on stdin, never as an argument; sent messages and replies are in `<out-dir>/cross/` |
| SRS domain is the forwarder's seal domain | relay-postsrsd's `SRS_DOMAIN` equals arc-milter's `SEAL_DOMAIN`: bounces of forwarded mail come back through the one, the forwarded copy is sealed with the other. DKIM does not sign a forward (dkim-milter#42). SKIP while `yarilo-relay` has no relay-fwd-out |
| policyd: a send over the limit of u41@d00001.test is refused | `yarctl policyd reset --send` for u41 (`send_limit` 3), then four messages from u41 to u2 over SMTP 587 with `curl -v`: the first three reach u2's INBOX and are expunged, the fourth gets `450 4.7.1` from relay-mta through submission. Transcripts in `<out-dir>/policyd/` |
| policyd: a message to limit40@d00001.test counts on u40@d00001.test | `reset --receive` for u40, then one letter to `limit40` (an alias of u40) to relay-mx `:10025` with a PROXY header for 203.0.113.7, from a pod with the label `job-name=smoketest`; the receive counter of u40 in `yarctl policyd status -O json` after the letter is the one before plus 1, and the letter reaches u40: INBOX or Junk, because rspamd files a letter from 203.0.113.7 (no reverse DNS) into Junk |
| policyd: a receive over the limit of u40@d00001.test at relay-mx is refused | `reset --receive` for u40 (`receive_limit` 3), then four letters to u40 the same way: the first three get `250` and reach u40 (INBOX or Junk), the fourth gets `450 4.7.1` at RCPT TO |
| policyd: reset frees the mailbox | after `reset --send` u41 sends one message again, after `reset --receive` u40 receives one letter again |
| spam into Junk, clean mail into INBOX | two messages to u2 by LMTP, one carrying `X-Spam: Yes`; waits up to 60 s for the first in Junk and the second in INBOX, then neither may be in the other folder; the stand's `spam-junk` global Sieve script does the filing |
| imaptest 0 errors, 0 stalled lines, per type | `hack/imaptest/job.yaml`, one type at a time |
| an aged sdbox and maildir mailbox survive an open | the run makes the account: `u149@d00003.test` and `u98@d00002.test`, emptied, 30 messages delivered, one open, the message files set two days back (mtime, as the #2172 sweep judged; the stand keeps no old account after a window); 20+ such files, counted right before and after an IMAP SELECT; a preparation that did not take fails the row with its reason |
| a passdb nologin refused as a wrong password | `nologin@d00001.test` (`mailbox.nologin = 1`, set by `hack/db/seed-sandbox.sh`) logs in over IMAP with its password and with a wrong one; both answer the same `NO` (#2229) |
| a per-protocol rule: IMAP refused as a wrong password, POP3 in | `ruleimap@d00001.test` (`mailbox.imap_enabled = 0`; the stand's password query reads one column per login service through `CASE %s`: `imap_enabled`, `pop3_enabled`, `sieve_enabled`, `submission_enabled`, `smtp_enabled` for Postfix, `jmap_enabled`, all 1 by default) answers IMAP with its password exactly as with a wrong one, and logs in over POP3 (#2227) |
| a per-protocol rule: delivery refused as an unknown recipient | `rulelmtp@d00001.test` (`mailbox.lmtp_enabled = 0`; the stand's user query reads it through `CASE %s`) and a nonexistent address in one LMTP transaction: the login proxy takes both RCPTs, the backend answers both after DATA with the same reply but for the address (`550 5.1.1 … No such user here`), so nothing is stored; the probe's own IMAP login succeeds (#2227) |
| no new vanished-and-present uid | QRESYNC on u53–u70@d00002.test before and after (#2176) |
| no pod restarted or replaced | pod uids and restart counts at the start, once every Deployment has rolled out and no pod is terminating, and at the end; Job pods (smoketest, imaptest) left out |
| no `panic`, `stopped-naming`, `reconcile-unfinished`, `append-failed`, `list-rename`, `reactive-heal`, `message-swept` lines | every container's log since the start |
| an explicit domain rebalance, and back | `yarctl director domains move d00001.test <other backend>`, then a login of u1@d00001.test through the login service must be pinned to the new backend at every director; the same move back restores the stand |
| no director panic | every director's log since the start, previous containers included (#2187) |
| list hold p99 under the 10 s wait | `maildir_lock_hold_seconds` from every backend's IMAP and FTS containers at the start and the end, p50/p99 per site from the delta in `<out-dir>/lock-hold.txt` |

Before the run, `smoke_check` (`smoke-sealed.sh`) reads every folder of the smoketest accounts; a FETCH with no tagged answer stops the run. It leaves in `<out-dir>/smoke-evidence/<time>-<user>-<folder>/` the raw answer (`fetch-raw.txt`) with its start and end (`fetch-times.txt`), kubectl's own output, `kubectl get pods -o wide`, the namespace's events, and the last `SMOKE_EVIDENCE_SINCE` (10m) of the logs of every backend, director and imap-login container, and the container before a restart where there was one (docs-internal#389). Run alone, the script keeps them under `/tmp/smoke-evidence.*` and prints where.

At the first `stopped-naming` line for a folder, the user's UID list, its lock file, the folder's index files and a stat of the named record go to `<out-dir>/evidence/<user>.<folder>/` while the run goes on (#2183).

A command that fails ends the run with `accept: line N: <command> exited <rc>` on stderr, never silently.

Every matched line is kept verbatim in `<out-dir>/lines/<name>.txt`, and every
container's log in `<out-dir>/logs/`: a count alone explains nothing once the
pods are replaced (#2183).

The runner's disk is pruned by the `Prune runner disk` job of `ci-develop.yml` after every develop build: images, containers and build cache older than 48 h go, and the build cache is capped at 10 GB. The same job drops Go build cache entries unused for 48 h (`go/pkg/mod` is left alone). That cache is shared with the seconddns runners on the host, so their first build after a prune is a little longer.

## Mail on NFS

Until 2027-01-09 the stand can have a second mail volume, on an NFS server, at
`/var/mail/nfs`. The accounts of `d00004.test` (mdbox), `d00005.test` (maildir)
and `d00006.test` (sdbox) are there; the other domains stay on ext4.

```sh
NFS_SERVER=<ip> NFS_EXPORT=<path> bash hack/stand/nfs-probe.sh ~/windows/<name>   # makes the directory too
kubectl apply -f helm_values/nfs-mail-sandbox.yaml
bash hack/stand/nfs-accounts.sh add
ACCEPT_VALUES=helm_values/values-sandbox-nfs.yaml ACCEPT_HOME_ROOT=/var/mail/nfs \
  MDBOX_DOMAIN=d00004.test MAILDIR_DOMAIN=d00005.test SDBOX_DOMAIN=d00006.test JMAP_MIN_SHARE=0 \
  JMAP_RANGES="d00004.test:21:25 d00005.test:71:75 d00006.test:121:125" \
  JMAP_BASELINE="d00004.test=1 d00005.test=1 d00006.test=1" \
  bash hack/stand/accept.sh <image-tag> ~/windows/<name>
```

`values-sandbox-nfs.yaml` keeps the default lock method, `flock`;
`values-sandbox-nfs-fcntl.yaml` after it is the run with `fcntl`. Both settings
count for the ext4 domains too. Every pod needs the NFS server to start: go back
to `values-sandbox.yaml` alone before the server goes away.

`values-sandbox-nfs-debug.yaml` last puts yarilo-imap, yarilo-lmtp and
yarilo-fts on debug, for a run that looks for a cause. Never an arm of a
comparison. Keep the logs with
`SURV_FOLLOW="yarilo-imap yarilo-lmtp yarilo-fts" bash hack/stand/fts-follow.sh start <dir>`:
on debug the kubelet rotates them away.

`nfs-holders.sh <seconds> <out-file>`, run beside a scenario, names the pod and
container that hold each `.nfsXXXX` file, among all pods that mount the volume.

Both backends run on one node, so the volume is mounted with `nosharecache`:
without it they are one NFS client and nothing stale can show. accept.sh stops
when two backends have one superblock. For the lock service the node stays one
host: a lock lost with a whole client host is not tested here.

The JMAP floor is off: what these runs check is that the mail is right, not how
fast it comes.

### The mail against the disk

```sh
CGO_ENABLED=0 GOOS=linux go build -o ~/bin/storecheck ./hack/stand/storecheck
STORE_CHECK_DIRS="/var/mail/nfs/d00004.test /var/mail/nfs/d00005.test /var/mail/nfs/d00006.test" \
  bash hack/stand/store-check.sh ~/windows/<name>
```

Run it after a scenario, when nothing writes the accounts. It reads only, and
fails on: a message in the index without its file, or a file in no index
(maildir, sdbox); a deleted folder that left its line in `yarilo.folders` or its
index directory; a `.nfsXXXX` file left; UIDs, flags, sizes, GUIDs or folders
that differ between the two backends; a message that is not read whole by IMAP,
or whose size is not the one in the index. Run it on one ext4 domain too: a
fault on both is not one of NFS.

## The FreeBSD acceptance run

The single-host layout is a release target too, and the stand covers k8s only.
Before a release window the `mail/yarilo` port is rebuilt from the develop
under test and judged on the FreeBSD host, as root:

```
go list -m github.com/yarilomail/yarilo/v2@<commit>   # the module version
GOOS=freebsd GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o smoketest ./app/smoketest
bash hack/stand/accept-freebsd.sh <module-version> <smoketest> <out-dir>
```

The smoketest binary is built from the same commit. `<out-dir>` must not exist:
a run never writes over another run's evidence. `ACCEPT_SKIP_BUILD=1` judges the
package already installed, which must be that version. The run config, the rc
file and the paths default to the host's own and are named `ACCEPT_*` in the
script. Same `PASS`/`FAIL`/`SKIP` lines in `<out-dir>/verdict.txt`, exit 1 on any
failure; recorded in docs-internal `stand-runs.md` and on the issue.

| Criterion | How |
|:---|:---|
| clock in sync | chronyd offset (ntpd when chronyd does not run) under `ACCEPT_CLOCK_MAX_MS` (1000) |
| port builds, check-plist clean, only the libxapian stage-qa note, port installs | `make BATCH=yes clean makesum build stage check-plist stage-qa`, then `deinstall install`, with `DISTVERSION` set and the module fetched from the Go proxy |
| installed version | `pkg info` names the module version |
| processes running | `service yarilo status` after a restart on the installed binaries: `ACCEPT_PROCS` (17) |
| smoketest with FTS and without, on mdbox, maildir, sdbox | 0 failed, and skipped exactly the rows the host cannot run (`HOST_SKIPS`), plus the two full-text rows without FTS (`NOFTS_SKIPS`); any other skip fails |
| mail between mailboxes | u1→u51, u51→u101, u101→u1, u1→u101 over SMTP 587, each in INBOX, none keeps its Bcc |
| METADATA round trip | `SETMETADATA` and `GETMETADATA` through yarilo-dict, `DEPTH infinity` included |
| imaptest 0 errors, 0 stalled lines, per type | the host's imaptest on 143, 50 clients, 90 s |
| FTS short tokens | `xtok-T-7` finds -7 and -77, `-1` finds -1, `-77` finds -77 |
| disk = index on maildir and sdbox, every mailbox | one command stream per user, every line CRLF, each under `timeout 30`: STATUS for every mailbox LIST returns, summed, against the message files on disk; raw replies in `<out-dir>/index-raw/` |
| FTS off changes one line | the no-FTS part flips `enabled` inside the `fts:` block only; the config must differ from the start by that line |
| no restart during either part | `yarilo-imap` start time at the start and the end of each part |
| run config restored | the config and rc file from the start are back and every process runs |

## The quick arm

A question about one storage type does not need the other two: a maildir
counter reads zero under mdbox and sdbox, so two thirds of such an arm is paid
for and never read. `YARILO_ARM_TYPES=maildir` with a smaller
`YARILO_ARM_FILL` is the quick arm, and it answers **per-login ratios inside
one type**: stats per login, listings per login, misses per login.

It is **not** a throughput arm and **not** a release check, and its numbers do
not compare with a full arm's: a different fill is a different start. Compare a
quick arm only with another quick arm of the same fill, in the same slot.

Both knobs are printed beside the tag, so a window says what kind of arm it
was. The first-seen count stays the control: 20 accounts log in per run, so a
`first-seen` outside 20-21 is a different start rather than a different image,
and the arm marks it as `first_seen_off=1`.

## Two folders, one account

```
KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/store-parallel.sh <label> <out-dir>
```

Two imaptest halves, one pod, write flags into `PushA` and `PushB` of one
account at once: the profile that shows a per-account lock serialising writes
two folders kept apart (#714). Run it right after an arm, against the image
that arm deployed, and in the same slot as the other arms of the window.

| knob | default | what it changes |
|:---|:---|:---|
| `YARILO_STORE_TYPES` | `mdbox maildir sdbox` | which storage types run |
| `YARILO_STORE_CLIENTS` | 5 | clients per folder |
| `YARILO_STORE_SECS` | 60 | seconds per type |
| `YARILO_STORE_MSGS` | 100 | messages copied from INBOX into each folder |
| `YARILO_STORE_PROFILE` | empty | pprof kinds (`profile`, `block`) taken from every backend pod inside each type's run, from 10 s in for `SECS - 20` s, as `<kind>-store-<label>-<type>-<pod>-req<N>s.pprof`; `block` needs an arm deployed with `YARILO_ARM_BLOCKPROFILE=1` |

Each type prints `store_parallel` (stores per second, from imaptest's totals)
and `store_latency` (count, p50 and p99 bounds of `imap_command_seconds` for
`Store`, and of `yarilo_locks_acquire_wait_seconds` for the `mbox` class, from
the delta across the run). The server's `Store` count must
equal the two halves' total; a gap means the page was read from the wrong pods.

## Push across pods

```
KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/push-latency.sh <label> <out-dir>
```

A JMAP push stream is held open on one backend pod, straight to its JMAP
container over internal mTLS, while mail for the same account is delivered
over LMTP to the pod the director pins it to: the time from each delivery's
`250` to the stream's StateChange naming `Email` is the cross-pod path of push
events. The account is the first candidate the director places, and the stream goes to
a backend pod it is not on.
One run on one image, never alongside a window arm; bash 5, so the runner.

| knob | default | what it changes |
|:---|:---|:---|
| `YARILO_PUSH_TRANSPORT` | `eventsource` | `eventsource`: curl through a port-forward; `websocket`: `yarilo-smoketest -push-listen` run in the JMAP login pod with its internal certificate, enabling push and waiting for the answer to a later request before the first delivery |
| `YARILO_PUSH_PASS` | the sandbox Secret, through `hack/sandbox/creds.sh` | the accounts' password, for the IMAP login that places an account |
| `YARILO_PUSH_POD` | any backend pod the account is not on | the pod holding the stream |
| `YARILO_PUSH_USERS` | `u1`, `u51`, `u101`, `u2`, `u52`, `u102` of the three type domains | candidate accounts, first pinned elsewhere wins; an unplaced one is logged in once over IMAP so the director places it |
| `YARILO_PUSH_COUNT` | 50 | deliveries |
| `YARILO_PUSH_PAUSE` | 2 | seconds between deliveries |
| `YARILO_PUSH_WAIT` | 10 | seconds a delivery's event may take before it counts as lost |

It prints `push_latency` (count, lost, p50, p99 and max in milliseconds). A
lost event fails the run. The stand-runs row takes p99 under 1 s as its bar.

## Backend restart under JMAP push

Each of the four scenarios below follows the job's log from its first line,
and the IMAP, ManageSieve and POP3 runs follow the deleted pod's log with one
stream per container. A job log whose first line is not the driver's
`loadtest: starting` line makes the run not valid: it exits 1 before the report.

```
KUBECONFIG=~/.kube/sbox.yaml SURV_DELETE=force bash hack/stand/survival-jmap.sh ~/windows/<name>
```

The JMAP job of `hack/loadtest/jmap-job.yaml` runs on one store's accounts
with EventSource and WebSocket clients, and the backend pod the director pins
the first account to is deleted `SURV_RESTART_AT` seconds in. It runs on the
image that is deployed: deploy with `stand_deploy` first. One run on one
image; bash 5, so the runner.

| knob | default | what it changes |
|:---|:---|:---|
| `SURV_DELETE` | `graceful` | `graceful`: the pod gets SIGTERM and its grace; `force`: deleted with no grace |
| `SURV_RESTART_AT` | 30 | seconds into the run the pod is deleted |
| `SURV_RANGE` | `d00001.test:21:25` | the store and accounts, as one `JMAP_RANGES` entry of accept.sh |
| `SURV_DURATION` | 90 | seconds of load |
| `SURV_PUSH_EVENTSOURCE`, `SURV_PUSH_WEBSOCKET` | 4, 4 | push streams held for the run |
| `SURV_PUSH_PING` | `10s` | the ping the push clients ask for |
| `SURV_CLIENT_TIMEOUT` | 75 | the load clients' own timeout, seconds; the run refuses a value not above `jmap_login_service.backend_retry_window` read from ConfigMap `yarilo` |

It prints the job's rows (count, errors, max ms; `push <kind> tail` is the
time since each stream's last event when the run ended), jmap-login's
`push_backend_silent_total`, `push_reconnects_total` and
`request_retries_total` before and after, when the new pod was Ready, and the
directors' answers for the account, the request rows' errors on a line of
their own, and each 502 jmap-login gave (its `backend unreachable` lines) with
its time and error. The verdict reads the rows, not the job's status: it exits 1 when
the job hung or ended without a summary, a stream has no tail row, or a tail
row has an error. Request errors do not change the exit status. `push <kind> gap` errors
right after a forced delete are expected: the proxy notices a silent backend
after `push_backend_silence`, longer than two pings.

## Backend restart under IMAP IDLE

```
KUBECONFIG=~/.kube/sbox.yaml SURV_DELETE=force bash hack/stand/survival-imap.sh ~/windows/<name>
```

The IMAP job of `hack/loadtest/imap-job.yaml` runs on one store's accounts:
the command mix and `SURV_IDLE` sessions held in IDLE, all on INBOX, so the
mix's appends and expunges reach the IDLE sessions. The backend pod the
director pins the first account to is deleted `SURV_RESTART_AT` seconds in. It
runs on the image that is deployed: deploy with `stand_deploy` first. One run on
one image; bash 5, so the runner. The IDLE clients need yarilo-loadtest 0.11.0
or later (`-idle`).

`SURV_DELETE=move` deletes no pod: the accounts' domain moves to the other live
backend with `yarctl director domains move`. The old backend then keeps running
with everything it held, which a deleted pod cannot show.

The run fails when yarilo-fts left mail out of the index or a message took a
new UID: `fts-lost.txt` counts the messages it skipped (each once), the index
passes it dropped and the messages given a new UID in their folder (#3153)
since the load start, in the logs of both pods.

| knob | default | what it changes |
|:---|:---|:---|
| `SURV_TARGET` | `backend` | `backend`, or `director`: a director pod is deleted and the backends stay |
| `SURV_DELETE` | `graceful` | `graceful`: the pod gets SIGTERM and its grace; `force`: deleted with no grace |
| `SURV_RESTART_AT` | 30 | seconds into the run the pod is deleted |
| `SURV_RANGE` | `d00001.test:26:30` | the store and accounts, apart from accept.sh's IMAP and JMAP ranges |
| `SURV_CLIENTS` | 8 | mix sessions |
| `SURV_MIX` | `append=20,fetch=30,fetch2=10,store=15,search=5,expunge=5,noop=5,list=5,status=5,select=5,logout=0` | the mix; no LOGOUT, so a session that logs in again is the server's doing. With `SURV_TARGET=director` the default is `logout=2` |
| `SURV_FILL` | 100 | messages each mix session keeps INBOX near |
| `SURV_DURATION` | 180 | seconds of load |
| `SURV_IDLE` | 8 | sessions held in IDLE |
| `SURV_IDLE_REFRESH` | `20s` | how often an IDLE session ends its IDLE with DONE and starts another |
| `SURV_FTS_LOGS` | none | the directory of `fts-follow.sh`: the analyses also read the yarilo-fts logs it kept |
| `SURV_CLIENT_TIMEOUT` | 150 | the load clients' own timeout, seconds; the run refuses a value not above `login.backend_resume_window` read from ConfigMap `yarilo` |

### A director replaced under the load

```
KUBECONFIG=~/.kube/sbox.yaml SURV_TARGET=director SURV_DELETE=force bash hack/stand/survival-imap.sh ~/windows/<name>
```

The director that answered the most logins since the load start is deleted, so
it is one the login pod uses. No backend is touched: no session may break.
Every Ready director is asked where it has the domain and the accounts, then
the script sleeps 1 s (`places.txt`); these reads pin nobody. On the stand the
samples are about 1.5 s apart, with a gap of 3 to 4 s around the delete. A
domain that moves and comes back in that gap is in no sample; the `domain
moved` lines of the directors' logs show it. Until the new director is Ready,
the logins it answered are read instead (`lookups.txt`).

It prints the sessions the clients lost by what ended them, the logins before
and after the delete with the longest wait from the accepted password to the
backend, the new director's start, join and Ready times, and each change in the
directors' answers. Besides the reasons above, the run fails (`faults.txt`) on:

- a broken session, a refused login, or a login that was not sent to a backend;
- directors that differ in one sample, or an address other than before the
  delete; a `domain moved` line of a director for the domain;
- no sample of all directors after the new one came;
- a login the new director answered before it was Ready;
- a new director that did not join, or `no seed answered a join in join_ready_wait`;
- an imap-login log that starts after the delete: the logins cannot be judged.

Commands a live server refused and sessions the client left because its own
message count did not match are printed and do not fail the run.

### The store against its index

`store-check.sh`, after a run has ended and while nothing writes the accounts:
the index of each backend against the message files, the two backends against
each other, and every message read whole by IMAP. A deleted folder that is
still in `yarilo-trash`, because another process holds a file of it open, is
counted on the last line of the scan and is no fault.

```
CGO_ENABLED=0 GOOS=linux go build -o ~/bin/storecheck ./hack/stand/storecheck
STORE_CHECK_DIRS="/var/mail/nfs/d00005.test" \
  bash hack/stand/store-check.sh ~/windows/<name>
```

### yarilo-fts logs of a whole session

```
KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/fts-follow.sh start ~/windows/<name>/fts
# accept.sh, then the scenarios
KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/fts-follow.sh stop ~/windows/<name>/fts
```

`kube logs` serves only a container's current log file. The stand's kubelet
rotates it at 10 MiB; with yarilo-fts on debug, that is every few seconds
(#3116). `fts-follow.sh start` follows the yarilo-fts log of each backend
container from its start, and keeps one file for each pod, uid and restart. It
scans for new containers each `SURV_FTS_FOLLOW_EVERY` seconds (5), so a pod
that a deploy or a delete brings is followed too. Start it before accept.sh and
stop it after the last scenario. Give the directory to survival-imap.sh as
`SURV_FTS_LOGS`. A line that is both in a kept file and in the scenario's own
capture counts once. On debug, a pod's file is about 1 GB for 20 minutes.

It prints the job's rows (count, errors, max ms), then how many mix and IDLE
sessions logged in again, how many IDLE sessions the server ended, the IDLE
counts that fell with no EXPUNGE, and the command errors per row. Then
imap-login's `sessions_resumed_total`, `sessions_dropped_total` per reason, `resume_seconds` count and sum, `leave_wait_closed_total`, `resume_skipped_total` per reason, `sessions_unresumable_total` and `handshakes_backend_removed_total`, for the protocol and its implicit-TLS twin, before and after, its resume log lines (time,
message, account, reason), when the new pod was Ready, and the directors'
answers for the account. For full-text search it prints `fts_index_deferred_total`
and `fts_index_dropped_total` of each backend pod before and after (the deleted
pod counts again from 0 after its restart, so its values just before the delete
are on a line of their own), the `search: fts catch-up giving up` lines of the
deleted pod's log and of the backend pods left from the load start, per reason
with the time of the first and the last line, the index lock refusals from the
load start (EXPUNGE notices refused busy and passes dropped), per user, folder
and the holder the refusal names, with its site, its address and how long it
held the lock at the last refusal, and the SEARCH row with its first error.
Next to the logs above it saves `locks.log`, the yarilo-locks log from the load
start, and `fts-<pod>.log`, the whole yarilo-fts log of each backend pod left. A release with no `login.backend_resume_window` is
measured as it is: the line says the key is absent. The verdict exits 1 when
the job hung, ended without a summary, or fewer IDLE sessions opened than
`SURV_IDLE`; errors and drops are the measurement and do not change it.

## Backend restart under ManageSieve load

```
KUBECONFIG=~/.kube/sbox.yaml SURV_DELETE=force bash hack/stand/survival-managesieve.sh ~/windows/<name>
```

The ManageSieve job of `hack/loadtest/managesieve-job.yaml` runs on one
store's accounts, with STARTTLS on port 4190. Each client keeps its own
scripts and checks what the server returns. The backend pod the director pins
the first account to is deleted `SURV_RESTART_AT` seconds in. It runs on the
image that is deployed. One run on one image; bash 5, so the runner. The
driver needs yarilo-loadtest 0.15.0 or later.

| knob | default | what it changes |
|:---|:---|:---|
| `SURV_DELETE` | `graceful` | `graceful`: the pod gets SIGTERM and its grace; `force`: deleted with no grace |
| `SURV_RESTART_AT` | 30 | seconds into the run the pod is deleted |
| `SURV_RANGE` | `d00003.test:126:130` | the store and accounts, apart from every other stand script's accounts |
| `SURV_CLIENTS` | 8 | sessions |
| `SURV_MIX` | empty | the driver's `-profile`; empty is its default mix |
| `SURV_SCRIPTS` | 2 | scripts each client keeps |
| `SURV_DURATION` | 180 | seconds of load |
| `SURV_CLIENT_TIMEOUT` | 150 | the load clients' own timeout, seconds; the run refuses a value not above `login.backend_resume_window` read from ConfigMap `yarilo` |

It prints the job's rows (count, errors, max ms), then how many sessions
logged in again, the command errors per row, the wrong answers (errors in the
rows `GETSCRIPT check`, `LISTSCRIPTS check` and `TRYLATER check`), and how many
`NO (TRYLATER)` replies the client found done and not done. Then
managesieve-login's `sessions_resumed_total`, `sessions_dropped_total` per reason, `resume_seconds` count and sum, `leave_wait_closed_total`, `resume_skipped_total` per reason, `sessions_unresumable_total` and `handshakes_backend_removed_total`, for the protocol and its implicit-TLS twin, before and after, its resume log
lines, when the new pod was Ready, and the directors' answers for the account.
The verdict exits 1 when the job hung, ended without a summary, fewer logins
succeeded than `SURV_CLIENTS`, or any answer was wrong; command errors and drops
are the measurement and do not change it.

## Backend restart under held POP3 sessions

```
KUBECONFIG=~/.kube/sbox.yaml SURV_DELETE=force bash hack/stand/survival-pop3.sh ~/windows/<name>
```

The accounts of `SURV_RANGE` are emptied and filled with `SURV_FILL` messages
each, so every message starts unread. The POP3 job of
`hack/loadtest/pop3-job.yaml` then holds one session per account
(`-hold`). Each session reads every message twice and compares the two reads,
checks its numbering and STAT, and marks every second message with DELE; after
QUIT, or after a lost session, a new session checks which messages are left.
The backend pod the director pins the first account to is deleted
`SURV_RESTART_AT` seconds in. It runs on the image that is deployed. One run on
one image; bash 5, so the runner. The held sessions need yarilo-loadtest
0.16.0 or later.

| knob | default | what it changes |
|:---|:---|:---|
| `SURV_DELETE` | `graceful` | `graceful`: the pod gets SIGTERM and its grace; `force`: deleted with no grace |
| `SURV_RESTART_AT` | 30 | seconds into the run the pod is deleted |
| `SURV_RANGE` | `d00002.test:76:80` | the store and accounts, apart from every other stand script's accounts; emptied at the start |
| `SURV_FILL` | 40 | messages each account is filled with |
| `SURV_CLIENTS` | 5 | held sessions at a time; not above the accounts, as a held session locks its maildrop |
| `SURV_HOLD` | 60 | seconds one held session lasts |
| `SURV_PACE` | `1s` | the pause between the commands of a held session |
| `SURV_RETR` | 10 | messages one held session retrieves |
| `SURV_DURATION` | 180 | seconds of load |
| `SURV_CLIENT_TIMEOUT` | 150 | the load clients' own timeout, seconds; the run refuses a value not above `login.backend_resume_window` read from ConfigMap `yarilo` |

It prints the job's rows (count, errors, max ms), then the sessions lost, the
command errors per row, and the wrong answers (errors in the rows
`RETR check`, `UIDL check`, `STAT check`, `QUIT check` and `drop check`).
Then per account the messages and read marks IMAP finds (`EXAMINE`,
`SEARCH SEEN`) against what the job's `pop3: held session ended` lines give: a
QUIT removes what its session deleted, a session with no QUIT removes nothing,
and what any session retrieved and no QUIT removed stays read. Then
pop3-login's `sessions_resumed_total`, `sessions_dropped_total` per reason, `resume_seconds` count and sum, `leave_wait_closed_total`, `resume_skipped_total` per reason, `sessions_unresumable_total` and `handshakes_backend_removed_total`, for the protocol and its implicit-TLS twin, before and after, its resume log lines, when the
new pod was Ready, and the directors' answers for the account. The verdict
exits 1 when the job hung, ended without a summary, fewer logins succeeded than
`SURV_CLIENTS`, any answer was wrong, an account does not match, or no account
was checked; command errors and drops are the measurement and do not change it.

## A silent peer and the kernel

```
bash hack/stand/tcp-dead.sh ~/windows/<name>
```

How long the Linux kernel keeps a TCP connection to a peer that went silent,
every packet dropped both ways, as a pod gone without FIN or RST. It builds
`hack/stand/tcpdead` as a static binary and runs it once in a throwaway
`alpine` container of the project's tag, with `NET_ADMIN` and `NET_RAW` only and
the binary mounted read-only. The container has its own network namespace;
the DROP rules go on its `lo`. On the runner, which has docker; not on the stand.

| knob | default | what it changes |
|:---|:---|:---|
| `TCPDEAD_RUN_LIMIT` | `240s` | how long one case waits for the kernel to close |
| `TCPDEAD_TOTAL_LIMIT` | `300s` | how long the whole run may take |
| `TCPDEAD_CHECK_TIMEOUT` | `2s` | after each DROP rule a new connection to the port must time out within this, or the row is a setup failure |
| `TCPDEAD_IMAGE` | the project's `alpine` tag | the container image |

It prints the kernel, `tcp_retries2` and `tcp_keepalive_*`, and one row per
case and socket setup: closed after how long and with which error, or not
closed within the run limit, or `setup failed: …`; any setup failure exits 1.
Only the read deadline of the run limit is "not closed"; any other error,
`ETIMEDOUT` from the kernel included, is a close. Every row also prints how
long it ran. The cases: a request the peer acknowledged and
never answered; a POST with `Expect: 100-continue` on a pooled connection
after the peer went silent; a GET on one; and D, a live peer that keeps the
connection and reads nothing while the client writes past the buffers (no DROP
rule; the row says how much was written and when the last write went through). The setups: Go's default keepalive
(15/15/9, what jmap-login's backend connections have today), keepalive 5/2/3,
`TCP_USER_TIMEOUT` 10 s with Go's keepalive, `TCP_USER_TIMEOUT` 10 s
without keepalive, and `TCP_USER_TIMEOUT` 10 s with keepalive 10/10/9.

## The thread merge

```
KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/thread-merge.sh <out-dir> <merges> \
  u60@d00002.test /var/mail/vhosts/d00002.test/u60@d00002.test/Maildir ...
```

Times the merge of an account's thread log into its base, on the tag the stand
runs. Per account the backend restarts first, so the lmtp container's memory
peak is that account's; `mem.txt` also gives its anon and file bytes, because
the peak counts page cache. The log is filled in batches to 20 KB short of
`threading_tail_size`, the watchers start, and then one delivery goes at a time
with the log's size after each, until one crosses and 30 more after it.

- `thread-merge-watch.sh` runs in each backend pod and reports, in hundredths
  of a second of uptime, the log passing the size and the new base appearing.
  It is copied with `kubectl exec -i` and checked: without `-i` the pod got an
  empty file and the window measured nothing (d2621e).
- A batch must not cross the size itself: the merge then ran before the
  watchers did (d2621f, d2621g).
- `thread-merge-summary.sh <out-dir>` prints per merge its time, the delivery
  that triggered it and the 30 after it, the memory, and the deliveries not
  answered 250. It exits 0 when that count is none, 1 otherwise.

## The same start

Mailbox fill moves throughput further than most things under test, so every arm
starts from the same place: the accounts are emptied, seeded and filled again,
and the start is printed as a number rather than as a step that ran.

## The carried store, and what it is not

`YARILO_ARM_KEEP_STORE=1` answers one question: **what a first listing over
state an older version wrote costs.** It is read as run 1 against run 2 of the
same arm, with `YARILO_ARM_REPEATS=2` - one image, one store, one slot, and only
the cache state differing between the two runs.

It is **not** a throughput comparison with the arm before it. Every arm's own
runs deliver mail, so a carried arm always measures a bigger store: in `win407`
the three arms started from 39874, 45449 and 47521 messages, and reading the
login drop between them as an image difference was wrong -- most of it was size.
A question about two images needs two arms that both wipe and fill.

## Reading a window

Each run prints its own lines: logins and stalls, session spread, what drove the
walks, what each kind of walk cost, the reconcile per login, and the cache
counters. A counter that is collected and never printed is a number nobody
reads, so every metric the arm scrapes has a line.

A line that cannot be read back to its counter is the same waste one step
later: a window report once called a metric missing that was printed under
another name. What the summary fields are made of:

| summary field | metric |
|:--|:--|
| `logins`, `stalls` | the imaptest log, not a metric |
| `sessions (peak)`, `<ip>=<n>` | the session spread samples, not a metric |
| `walks: full` / `partial` / `untokened` | `imap_maildir_sync_total{result="scanned"}`, `{result="scanned-partial"}`, `{result="scanned-untokened"}` |
| `walks: first-seen` | the same counter with `reason="first-seen"` and `result="scanned"`; 20 accounts log in per run, so anything outside 20-21 is a different start |
| `walks: partial_share` / `cold_share` | partial over all walks; first-seen over full walks |
| `walk cost: full_ms` / `partial_ms` | `imap_maildir_sync_seconds_sum` over `_count`, per result |
| `walk cost: partial_empty` `of` | `maildir_partial_pass_empty_total` over the partial walk count |
| `reconcile: scanned` / `partial` / `skipped` | `imap_maildir_sync_total{result=...}`, the same counter summed without the first-seen split |
| `reconcile: folders_opened` | `quota_folders_opened_total` |
| `listing: list_whole` / `list_tail` | `maildir_uidlist_read_total{mode=...}` |
| `listing: dir_name` / `dir_scan` / `dir_remove` | `maildir_dir_read_total{reason=...}` |
| `listing: miss_none` / `miss_stale` | `maildir_listing_miss_total{reason=...}` |
| `listing: retry_path` / `retry_rename` / `retry_open` | `maildir_listing_retry_total{at=...}` |
| `listing: stat_dir` / `stat_list` | `maildir_cache_stat_total{what=...}` |
| `listing: shut_own` / `shut_expunge` / `shut_other` | `maildir_window_closed_total{by=...}` |
| `listing: stamp_hit` / `stamp_miss` | `maildir_uidlist_stamp_hit_total`, `..._miss_total` |
| `listing: stamp_same` | `fileindex_maildir_stamp_unchanged_total` |
| `guid store: rebuilt` / `stale` / `image_built` | `fileindex_guid_store_rebuilt_total`, `..._stale_total`, `fileindex_guid_image_built_total` |
| `cache: crc_mismatch` | `index_cache_record_crc_mismatch_total` |
| `cache: bodies_opened`, `opens_per_login` | `mailbox_message_opened_total` |
| `cache: journal_write_failed` | `fileindex_journal_write_failed_total` |
| `cache: store_write_failed` | `mailbox_write_failed_total` |

The `*_per_login` figures are the field divided by that arm's login count, which
is the only unit that compares two arms of different lengths.

The CPU profile is taken on every arm; the block profile only under the
profiling overlay, because a pod that accounts for every blocking operation is
not the pod the other arm is.

## The OAuth2 provider

`helm_values/keycloak-sandbox.yaml` runs Keycloak for the OAuth2 rows of #2231,
in its own namespace `keycloak`. It keeps no state: realm `yarilo` is imported
from the file on every start, so a realm change is applied by re-applying and
restarting. Its certificate is a leaf issued in `yarilo-sb` by the stand's
internal CA; only the leaf Secret is copied to `keycloak`, never the CA key:

```
kubectl apply -f hack/internal-ca-sandbox.yaml   # once, in yarilo-sb
kubectl apply -f helm_values/keycloak-sandbox.yaml
kubectl -n yarilo-sb wait certificate/keycloak-tls --for=condition=Ready --timeout=120s
kubectl -n yarilo-sb get secret keycloak-tls -o go-template='{"apiVersion":"v1","kind":"Secret","type":"kubernetes.io/tls","metadata":{"name":"keycloak-tls","namespace":"keycloak"},"data":{"tls.crt":"{{index .data "tls.crt"}}","tls.key":"{{index .data "tls.key"}}","ca.crt":"{{index .data "ca.crt"}}"}}' | kubectl apply -f -
kubectl -n keycloak rollout restart deploy/keycloak   # after a realm change or a renewed leaf
```

Issuer: `https://keycloak.keycloak.svc:8443/realms/yarilo`, HTTPS only. A
renewed leaf is copied again the same way.

The OAuth2 entries live in three overlays, one entry each, so a row of the
#2231 matrix is answered by one mode and no other:

| Overlay | Mode | Matrix rows |
|:---|:---|:---|
| `values-sandbox-oauth2-local.yaml` | `local`: JWKS + the HS256 key | 5, 6, 8–14, 16–19, 21–26, 28; the smoketest oauth2 rows |
| `values-sandbox-oauth2-introspection.yaml` | `introspection` (POST), password grant, forced introspection | 1, 15, 20, 27, 29 |
| `values-sandbox-oauth2-discovery.yaml` | `discovery`, JWKS by default | 7 |

Rows 2–4 (introspection by GET or bearer header, tokeninfo) have no live form:
this Keycloak answers its introspection endpoint by POST only and refuses a
token in the userinfo query, so the `httptest` rows in
`internal/auth/oauth2` are where they are checked.

An overlay is laid on top of `values-sandbox.yaml` only inside an OAuth2
window. The chain stops at the first temporary failure and the entries run
before SQL, so with an overlay every PLAIN login of the stand goes to Keycloak
and Keycloak down stops every login: acceptance runs and A/B arms run without
any of them, and `ab-arm.sh` knows none. A window goes overlay by overlay -
deploy it, run that mode's rows, deploy the next - and ends on the base values
with the same `helm upgrade`. Each step is its own `stand-runs.md` row naming
the overlay and the image:

```
helm upgrade yarilo helm -n yarilo-sb -f helm_values/values-sandbox.yaml \
  -f helm_values/values-sandbox-oauth2-<mode>.yaml --set image.tag=<tag>   # one mode
helm upgrade yarilo helm -n yarilo-sb -f helm_values/values-sandbox.yaml \
  --set image.tag=<tag>                                                    # window ends
```

In an OAuth2 window the smoketest runs only its oauth2 rows, under the local
overlay, once per mailbox type, and all three must pass; that run is its own `stand-runs.md` row, naming
the overlay. The token comes from the password grant of `yarilo-test`, over the
internal CA the Job already mounts:

```
for user in u1@d00001.test u51@d00002.test u101@d00003.test; do
  dir=$(mktemp -d); cp hack/smoketest/run.sh "$dir/"
  awk -v u="$user" '{ gsub(/u1@d00001\.test/, u); print }
    /- -imap-pass=/ { print "        - -only=oauth2"
      print "        - -oauth2-token-url=https://keycloak.keycloak.svc:8443/realms/yarilo/protocol/openid-connect/token"
      print "        - -oauth2-ca=/tls/ca.crt" }' hack/smoketest/job.yaml > "$dir/job.yaml"
  bash "$dir/run.sh" <tag>
done
```

## The policy server

The auth policy rows of #2317 run against wforce, deployed into namespace
`wforce` from the `k8s_wforce` chart; its Secret and yarilo's credentials for
it (`yarilo-auth-policy`: the API header and the hash nonce) are made by
`hack/sandbox/secrets.sh`. wforce tarpits past 3 different failed passwords
per IP+login, refuses past 50 per IP with a message for the client, tarpits
past 20 per login from any IP (k8s_wforce 0.1.2), and logs every field of
every request it gets.

`values-sandbox-wforce.yaml` turns the policy on in full: checked before and
after the exchange, reported after it, not log-only, fail-open. Like the OAuth2
overlays it is laid on only for its own rows, since every login of the stand
then waits on wforce; acceptance runs and A/B arms run without it, and
`ab-arm.sh` knows it not:

```
helm upgrade yarilo helm -n yarilo-sb -f helm_values/values-sandbox.yaml \
  -f helm_values/values-sandbox-wforce.yaml --set image.tag=<tag>   # rows on
KUBECONFIG=~/.kube/ihorru-sbox-nc.yaml bash hack/stand/policy-wforce.sh -v
helm upgrade yarilo helm -n yarilo-sb -f helm_values/values-sandbox.yaml \
  --set image.tag=<tag>                                             # rows off
```

`policy-wforce.sh` forwards wforce's API, takes the passwords through
`hack/sandbox/creds.sh` and runs `go test -tags wforce ./internal/auth/policy/`:
the client's decisions and body fields against wforce, then logins through the
stand's IMAP (`YARILO_IMAP_ADDR`, else a forward to `yarilo-imap-login`), each row reading
back from wforce's log what the server sent and checking what it did with the
answer. Needs go and a route to the stand.
