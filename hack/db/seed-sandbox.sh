#!/usr/bin/env bash
# Seeds the sandbox matrix, one domain per storage type: u1-50 mdbox, u51-100
# maildir, u101-150 sdbox, plus the over-quota, SCRAM and nologin accounts. It
# owns those rows, and no other one (#1806, #1943).
#
# Usage:
#   KUBECONFIG=~/.kube/ihorru-sbox-nc.yaml bash hack/db/seed-sandbox.sh
#   bash hack/db/seed-sandbox.sh --accounts
#     prints the accounts it owns, one a line, and touches nothing: what a
#     tool walks instead of --all, which the stand cannot enumerate

set -euo pipefail

OVER_USER="${OVER_USER:-over@d00001.test}"
SCRAM_USER="${SCRAM_USER:-scram@d00001.test}"
NOLOGIN_USER="${NOLOGIN_USER:-nologin@d00001.test}"
RULE_IMAP_USER="${RULE_IMAP_USER:-ruleimap@d00001.test}"
RULE_LMTP_USER="${RULE_LMTP_USER:-rulelmtp@d00001.test}"
# One domain per type: under assignment_policy: domain a single domain puts the
# whole stand on one backend (#1943). The probes stay on the first one.
MDBOX_DOMAIN="${MDBOX_DOMAIN:-d00001.test}"
MAILDIR_DOMAIN="${MAILDIR_DOMAIN:-d00002.test}"
SDBOX_DOMAIN="${SDBOX_DOMAIN:-d00003.test}"
# The account numbers of each type, first and last.
MDBOX_RANGE="1 50"
MAILDIR_RANGE="51 100"
SDBOX_RANGE="101 150"

if [ "${1:-}" = "--accounts" ]; then
  # shellcheck disable=SC2086 # each range is two numbers
  for n in $(seq $MDBOX_RANGE); do echo "u$n@$MDBOX_DOMAIN"; done
  # shellcheck disable=SC2086
  for n in $(seq $MAILDIR_RANGE); do echo "u$n@$MAILDIR_DOMAIN"; done
  # shellcheck disable=SC2086
  for n in $(seq $SDBOX_RANGE); do echo "u$n@$SDBOX_DOMAIN"; done
  printf '%s\n' "$OVER_USER" "$SCRAM_USER" "$NOLOGIN_USER" "$RULE_IMAP_USER" "$RULE_LMTP_USER"
  exit 0
fi

DB_NS="${DB_NS:-db}"
DB_POD="${DB_POD:-mysql-0}"
KCFG="${KUBECONFIG:-$HOME/.kube/config}"
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/../sandbox/creds.sh"
DB_PASSWORD="$(sandbox_db_password)"
ACCOUNT_PASSWORD="$(sandbox_password)"

mysql_do() {
  kubectl --kubeconfig="$KCFG" exec -i -n "$DB_NS" "$DB_POD" -- \
    mysql -u yarilo -p"$DB_PASSWORD" yarilo "$@"
}

echo "Generating SHA512-CRYPT hash ..."
PLAIN_HASH=$(kubectl --kubeconfig="$KCFG" exec -n "$DB_NS" "$DB_POD" -- \
  openssl passwd -6 "$ACCOUNT_PASSWORD")

echo "Ensuring quota_clone mapped table (quota) exists ..."
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# The client's side of a delivery stays open until the server closes after
# QUIT (docs-internal#390).
. "$SCRIPT_DIR/../stand/session.sh"
QUOTA_OUT=$(mysql_do < "$SCRIPT_DIR/quota-mapped.sql" 2>&1) || {
  echo "$QUOTA_OUT" >&2
  echo "seed: the quota table step failed" >&2
  exit 1
}
echo "$QUOTA_OUT" | grep -v Warning || true

# domain_row makes sure a domain exists before accounts point at it.
domain_row() {
  cat <<SQL
INSERT INTO domain (domain, transport, customer_id, trial, abuse, active)
VALUES ('$1', 'virtual', '$2', 0, 0, 1)
ON DUPLICATE KEY UPDATE active = 1;
SQL
}

# range <mbtype> <maildir> <from> <to> <domain>
range() {
  cat <<SQL
INSERT INTO mailbox (username, password, mbtype, home, maildir, quota_bytes, local_part, domain, active, mpath)
SELECT CONCAT('u', n, '@$5'), '$PLAIN_HASH', '$1', '/var/mail/vhosts/', '$2', 1073741824,
       CONCAT('u', n), '$5', 1, CONCAT('$5/u', n, '@$5')
FROM (SELECT a.N + b.N*10 + c.N*100 + 1 AS n
      FROM (SELECT 0 AS N UNION SELECT 1 UNION SELECT 2 UNION SELECT 3 UNION SELECT 4
            UNION SELECT 5 UNION SELECT 6 UNION SELECT 7 UNION SELECT 8 UNION SELECT 9) a,
           (SELECT 0 AS N UNION SELECT 1 UNION SELECT 2 UNION SELECT 3 UNION SELECT 4
            UNION SELECT 5 UNION SELECT 6 UNION SELECT 7 UNION SELECT 8 UNION SELECT 9) b,
           (SELECT 0 AS N UNION SELECT 1) c
      HAVING n BETWEEN $3 AND $4) nums
ON DUPLICATE KEY UPDATE
  password = VALUES(password), mbtype = VALUES(mbtype), home = VALUES(home),
  maildir = VALUES(maildir), quota_bytes = VALUES(quota_bytes), local_part = VALUES(local_part),
  domain = VALUES(domain), active = VALUES(active), mpath = VALUES(mpath);
SQL
}

# The accounts the split replaced: left active, the table carries two accounts
# for one number and the matrix counts double (#1943).
retire_old() {
  cat <<SQL
UPDATE mailbox SET active = 0
WHERE domain = '$MDBOX_DOMAIN'
  AND username REGEXP '^u[0-9]+@'
  AND CAST(SUBSTRING_INDEX(SUBSTRING(username, 2), '@', 1) AS UNSIGNED) BETWEEN 51 AND 150;
SQL
}

echo "Seeding mdbox@$MDBOX_DOMAIN, maildir@$MAILDIR_DOMAIN, sdbox@$SDBOX_DOMAIN in $DB_NS/$DB_POD ..."
# Not piped into grep: a failing INSERT there is invisible, which is how the
# previous version emptied the table and reported nothing (#1806).
SEED_OUT=$({
  domain_row "$MDBOX_DOMAIN" cust-00001
  domain_row "$MAILDIR_DOMAIN" cust-00002
  domain_row "$SDBOX_DOMAIN" cust-00003
  # shellcheck disable=SC2086 # each range is two numbers
  range mdbox mdbox $MDBOX_RANGE "$MDBOX_DOMAIN"
  # shellcheck disable=SC2086
  range maildir Maildir $MAILDIR_RANGE "$MAILDIR_DOMAIN"
  # shellcheck disable=SC2086
  range sdbox sdbox $SDBOX_RANGE "$SDBOX_DOMAIN"
  retire_old
} | mysql_do 2>&1) || {
  echo "$SEED_OUT" >&2
  echo "seed: the insert failed; nothing was changed" >&2
  exit 1
}
echo "$SEED_OUT" | grep -v Warning || true

# Assert, do not print: a printed count reads normal when a format is missing
# (#1806), and a query that never ran is no verdict about the matrix (#1817).
echo "Verifying the matrix ..."
RAW=$(mysql_do -N -B -e "
SELECT CONCAT(mbtype, '=', COUNT(*)) FROM mailbox
WHERE active = 1
  AND domain IN ('$MDBOX_DOMAIN', '$MAILDIR_DOMAIN', '$SDBOX_DOMAIN')
  AND username REGEXP '^u[0-9]+@'
  AND CAST(SUBSTRING_INDEX(SUBSTRING(username, 2), '@', 1) AS UNSIGNED) BETWEEN 1 AND 150
GROUP BY mbtype ORDER BY mbtype;" 2>&1) || {
  echo "$RAW" >&2
  echo "seed: the matrix query failed; nothing was verified" >&2
  exit 1
}
GOT=$({ printf '%s' "$RAW" | grep -v Warning || true; } | tr '\n' ' ' | sed 's/ *$//')

WANT="maildir=50 mdbox=50 sdbox=50"
if [ "$GOT" != "$WANT" ]; then
  echo "seed: the matrix is [$GOT], want [$WANT]" >&2
  exit 1
fi
echo "matrix: $GOT"

# Failing here must not read as "no other rows", which is what an empty
# listing looks like.
echo "Rows this script does not own, left alone:"
OTHERS=$(mysql_do -e "
SELECT mbtype, COUNT(*) AS cnt FROM mailbox
WHERE username NOT IN ('$OVER_USER', '$SCRAM_USER')
  AND NOT (domain IN ('$MDBOX_DOMAIN', '$MAILDIR_DOMAIN', '$SDBOX_DOMAIN')
  AND username REGEXP '^u[0-9]+@'
  AND CAST(SUBSTRING_INDEX(SUBSTRING(username, 2), '@', 1) AS UNSIGNED) BETWEEN 1 AND 150)
GROUP BY mbtype;" 2>&1) || {
  echo "$OTHERS" >&2
  echo "seed: could not list the rows it does not own" >&2
  exit 1
}
echo "$OTHERS" | grep -v Warning || true

# Provisioned outside u1-u150 so no imaptest run empties or fills it, which is
# what makes the smoketest OVERQUOTA row repeatable (#1855).
OVER_MBTYPE="${OVER_MBTYPE:-maildir}"
OVER_LIMIT=65536
FILL_BYTES=16384
FILL_TRIES=8
YARILO_NS="${YARILO_NS:-yarilo-sb}"
LMTP_HOST="${LMTP_HOST:-yarilo-lmtp-login}"
LMTP_PORT="${LMTP_PORT:-24}"

kube() { kubectl --kubeconfig="$KCFG" -n "$YARILO_NS" "$@"; }

# A SCRAM-SHA-256 verifier for the sandbox password, so the service has a
# mechanism to announce. The password goes over stdin, not on a command line.
SCRAM_PASSWORD=$(printf '%s\n' "$ACCOUNT_PASSWORD" |
  kube exec -i "${YARCTL_POD:-deploy/yarilo-auth}" -- yarctl auth scram-verifier --iterations 4096 2>/dev/null)
case "$SCRAM_PASSWORD" in
  "{SCRAM-SHA-256}"*) ;;
  *) echo "seed: could not generate the SCRAM verifier" >&2; exit 1 ;;
esac

echo "Seeding $SCRAM_USER (SCRAM-SHA-256 verifier) ..."
SCRAM_OUT=$(mysql_do <<SQL 2>&1
INSERT INTO mailbox (username, password, mbtype, home, maildir, quota_bytes, local_part, domain, active, mpath)
VALUES ('$SCRAM_USER', '$SCRAM_PASSWORD', 'maildir', '/var/mail/vhosts/', 'Maildir', 1073741824,
        'scram', 'd00001.test', 1, 'd00001.test/$SCRAM_USER')
ON DUPLICATE KEY UPDATE
  password = VALUES(password), mbtype = VALUES(mbtype), home = VALUES(home),
  maildir = VALUES(maildir), quota_bytes = VALUES(quota_bytes), local_part = VALUES(local_part),
  domain = VALUES(domain), active = VALUES(active), mpath = VALUES(mpath);
SQL
) || { echo "$SCRAM_OUT" >&2; echo "seed: the scram row failed" >&2; exit 1; }
echo "$SCRAM_OUT" | grep -v Warning || true

echo "Seeding $OVER_USER ($OVER_MBTYPE, limit $OVER_LIMIT bytes) ..."
# The limit is written absolutely, never as an increment: a second run must
# leave the row measuring the same thing.
OVER_OUT=$(mysql_do <<SQL 2>&1
INSERT INTO mailbox (username, password, mbtype, home, maildir, quota_bytes, local_part, domain, active, mpath)
VALUES ('$OVER_USER', '$PLAIN_HASH', '$OVER_MBTYPE', '/var/mail/vhosts/', 'Maildir', $OVER_LIMIT,
        'over', 'd00001.test', 1, 'd00001.test/$OVER_USER')
ON DUPLICATE KEY UPDATE
  password = VALUES(password), mbtype = VALUES(mbtype), home = VALUES(home),
  maildir = VALUES(maildir), quota_bytes = VALUES(quota_bytes), local_part = VALUES(local_part),
  domain = VALUES(domain), active = VALUES(active), mpath = VALUES(mpath);
SQL
) || { echo "$OVER_OUT" >&2; echo "seed: the over-quota row failed" >&2; exit 1; }
echo "$OVER_OUT" | grep -v Warning || true

echo "Seeding $NOLOGIN_USER (nologin) ..."
# The passdb query reads mailbox.nologin; a database made before it lacks the
# column, and MySQL has no ADD COLUMN IF NOT EXISTS.
NOLOGIN_OUT=$(mysql_do <<SQL 2>&1
SET @have := (SELECT COUNT(*) FROM information_schema.COLUMNS
              WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'mailbox' AND COLUMN_NAME = 'nologin');
SET @ddl := IF(@have = 0, 'ALTER TABLE mailbox ADD COLUMN nologin TINYINT(1) NOT NULL DEFAULT 0 AFTER allow_nets', 'DO 0');
PREPARE ddl FROM @ddl;
EXECUTE ddl;
DEALLOCATE PREPARE ddl;
INSERT INTO mailbox (username, password, mbtype, home, maildir, quota_bytes, local_part, domain, active, mpath, nologin)
VALUES ('$NOLOGIN_USER', '$PLAIN_HASH', 'maildir', '/var/mail/vhosts/', 'Maildir', 1073741824,
        'nologin', 'd00001.test', 1, 'd00001.test/$NOLOGIN_USER', 1)
ON DUPLICATE KEY UPDATE
  password = VALUES(password), mbtype = VALUES(mbtype), home = VALUES(home),
  maildir = VALUES(maildir), quota_bytes = VALUES(quota_bytes), local_part = VALUES(local_part),
  domain = VALUES(domain), active = VALUES(active), mpath = VALUES(mpath), nologin = VALUES(nologin);
SQL
) || { echo "$NOLOGIN_OUT" >&2; echo "seed: the nologin row failed" >&2; exit 1; }
echo "$NOLOGIN_OUT" | grep -v Warning || true

echo "Seeding $RULE_IMAP_USER (IMAP off) and $RULE_LMTP_USER (delivery off) ..."
# The stand's queries read mailbox.imap_enabled and lmtp_enabled (#2227); a
# database made before them lacks the columns.
RULE_OUT=$(mysql_do <<SQL 2>&1
SET @have := (SELECT COUNT(*) FROM information_schema.COLUMNS
              WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'mailbox' AND COLUMN_NAME = 'imap_enabled');
SET @ddl := IF(@have = 0, 'ALTER TABLE mailbox ADD COLUMN imap_enabled TINYINT(1) NOT NULL DEFAULT 1 AFTER nologin', 'DO 0');
PREPARE ddl FROM @ddl;
EXECUTE ddl;
DEALLOCATE PREPARE ddl;
SET @have := (SELECT COUNT(*) FROM information_schema.COLUMNS
              WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'mailbox' AND COLUMN_NAME = 'lmtp_enabled');
SET @ddl := IF(@have = 0, 'ALTER TABLE mailbox ADD COLUMN lmtp_enabled TINYINT(1) NOT NULL DEFAULT 1 AFTER imap_enabled', 'DO 0');
PREPARE ddl FROM @ddl;
EXECUTE ddl;
DEALLOCATE PREPARE ddl;
INSERT INTO mailbox (username, password, mbtype, home, maildir, quota_bytes, local_part, domain, active, mpath, imap_enabled, lmtp_enabled)
VALUES ('$RULE_IMAP_USER', '$PLAIN_HASH', 'mdbox', '/var/mail/vhosts/', 'mdbox', 1073741824,
        'ruleimap', 'd00001.test', 1, 'd00001.test/$RULE_IMAP_USER', 0, 1),
       ('$RULE_LMTP_USER', '$PLAIN_HASH', 'mdbox', '/var/mail/vhosts/', 'mdbox', 1073741824,
        'rulelmtp', 'd00001.test', 1, 'd00001.test/$RULE_LMTP_USER', 1, 0)
ON DUPLICATE KEY UPDATE
  password = VALUES(password), mbtype = VALUES(mbtype), home = VALUES(home),
  maildir = VALUES(maildir), quota_bytes = VALUES(quota_bytes), local_part = VALUES(local_part),
  domain = VALUES(domain), active = VALUES(active), mpath = VALUES(mpath),
  imap_enabled = VALUES(imap_enabled), lmtp_enabled = VALUES(lmtp_enabled);
SQL
) || { echo "$RULE_OUT" >&2; echo "seed: the protocol-rule rows failed" >&2; exit 1; }
echo "$RULE_OUT" | grep -v Warning || true

BACKEND_POD=$(kube get pods -l app.kubernetes.io/component=backend -o name 2>/dev/null | head -1 | cut -d/ -f2)
if [ -z "$BACKEND_POD" ]; then
  echo "seed: no backend pod in $YARILO_NS; nothing was filled or verified" >&2
  exit 1
fi

# deliver_filler prints the LMTP transcript of one delivery. The body is lines,
# not one run of bytes: a line over 1000 octets is a protocol error, not a test.
deliver_filler() {
  local lines=$((FILL_BYTES / 64))
  {
    printf 'LHLO seed.invalid\r\nMAIL FROM:<seed@test.invalid>\r\nRCPT TO:<%s>\r\nDATA\r\n' "$OVER_USER"
    printf 'Subject: over-quota filler %s\r\nFrom: <seed@test.invalid>\r\nTo: <%s>\r\n\r\n' "$1" "$OVER_USER"
    awk -v n="$lines" 'BEGIN { for (i = 0; i < n; i++) printf "%s\r\n", "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx" }'
    printf '.\r\nQUIT\r\n'
  } | stand_session "$BACKEND_POD" yarilo-imap "$LMTP_HOST" "$LMTP_PORT" 120 - '' 2>&1
}

# usage_bytes prints the storage usage as a number, or fails with what yarctl
# said: a read swallowed under pipefail kills the seed with no line naming it.
usage_bytes() {
  local out
  out=$(kube exec "$BACKEND_POD" -c yarilo-backend-api -- yarctl -O json backend quota show "$1" 2>&1) || {
    printf '%s\n' "$out" >&2
    return 1
  }
  # storage_value is KiB, as the endpoint reports it.
  printf '%s\n' "$out" | awk -F'[:,]' '/"storage_value"/ { gsub(/[^0-9-]/, "", $2); printf "%d\n", $2 * 1024; exit }'
}

echo "Filling $OVER_USER past $OVER_LIMIT bytes ..."
# Before the first delivery the mailbox does not exist yet, and no usage is not
# a broken read; after one it is, and the loop below says so.
HAVE=$(usage_bytes "$OVER_USER") || HAVE=0
[ -n "$HAVE" ] || HAVE=0
i=0
while [ "$HAVE" -le "$OVER_LIMIT" ] && [ "$i" -lt "$FILL_TRIES" ]; do
  i=$((i + 1))
  TRANSCRIPT=$(deliver_filler "$i") || {
    echo "$TRANSCRIPT" >&2
    echo "seed: the LMTP session to $LMTP_HOST:$LMTP_PORT failed" >&2
    exit 1
  }
  # The reply to the final dot, not any 250 in the session: LHLO, MAIL and RCPT
  # answer 250 too, so a refused delivery passes a transcript-wide match.
  STATUS=$(printf '%s' "$TRANSCRIPT" | grep -E '^[0-9]{3} ' | grep -v '^221 ' | tail -1)
  case "$STATUS" in
    250\ *) ;;
    *)
      echo "$TRANSCRIPT" >&2
      echo "seed: filler delivery $i was answered [$STATUS], want 250" >&2
      exit 1
      ;;
  esac
  HAVE=$(usage_bytes "$OVER_USER") || {
    echo "seed: the usage of $OVER_USER could not be read back after delivery $i" >&2
    exit 1
  }
done

if [ "$HAVE" -le "$OVER_LIMIT" ]; then
  echo "seed: $OVER_USER holds $HAVE bytes, still within the $OVER_LIMIT-byte limit" >&2
  exit 1
fi
echo "over quota: $HAVE bytes against a $OVER_LIMIT-byte limit (+$i delivered now)"

echo "Done."
