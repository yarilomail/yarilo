#!/usr/bin/env bash
# The accounts whose mail is on NFS: u1 to u150 of the three test domains
# again, with the same passwords, formats and quotas, in d00004.test (mdbox),
# d00005.test (maildir) and d00006.test (sdbox), their homes under
# /var/mail/nfs. Prints each domain's format, home and number of accounts.
#
# Usage:
#   KUBECONFIG=~/.kube/sbox.yaml bash hack/stand/nfs-accounts.sh add|remove
#
# remove takes the rows away; the mail on the server stays.

set -euo pipefail
ACTION="${1:?add or remove}"
ROOT="${NFS_HOME_ROOT:-/var/mail/nfs}"
PAIRS="${NFS_DOMAINS:-d00001.test:d00004.test d00002.test:d00005.test d00003.test:d00006.test}"

# The password stays in the pod, as in hack/db/seed-sandbox.sh.
mysql_do() {
  kubectl --request-timeout=60s exec -i -n "${DB_NS:-db}" "${DB_POD:-mysql-0}" -- \
    sh -c 'MYSQL_PWD="$MYSQL_PASSWORD" exec mysql -u yarilo yarilo "$@"' mysql "$@"
}

statements() {
  local pair from to
  for pair in $PAIRS; do
    from=${pair%%:*} to=${pair##*:}
    # A domain that is not ours to make or to empty.
    case "$to" in d0000[1-3].test | *[!a-z0-9.]* | "") echo "nfs-accounts: refused domain '$to'" >&2; return 1 ;; esac
    if [ "$ACTION" = remove ]; then
      echo "DELETE FROM mailbox WHERE domain = '$to' AND home LIKE '$ROOT/%'; DELETE FROM domain WHERE domain = '$to';"
      continue
    fi
    cat <<SQL
INSERT INTO domain (domain, transport, customer_id, trial, abuse, active)
SELECT '$to', transport, customer_id, trial, abuse, active FROM domain WHERE domain = '$from'
ON DUPLICATE KEY UPDATE active = 1;
INSERT INTO mailbox (username, password, mbtype, home, maildir, quota_bytes, local_part, domain, active, mpath)
SELECT CONCAT(m.local_part, '@$to'), m.password, m.mbtype, '$ROOT/', m.maildir, m.quota_bytes, m.local_part, '$to', 1,
       CONCAT('$to/', m.local_part, '@$to')
FROM mailbox m WHERE m.domain = '$from' AND m.active = 1 AND m.username REGEXP '^u([1-9]|[1-9][0-9]|1[0-4][0-9]|150)@'
ON DUPLICATE KEY UPDATE password = VALUES(password), mbtype = VALUES(mbtype), home = VALUES(home),
  maildir = VALUES(maildir), quota_bytes = VALUES(quota_bytes), active = 1, mpath = VALUES(mpath);
SQL
  done
}

case "$ACTION" in add | remove) ;; *) echo "nfs-accounts: $ACTION is not add or remove" >&2; exit 2 ;; esac
sql=$(statements)
mysql_do <<< "$sql"
bad=0
for pair in $PAIRS; do
  to=${pair##*:}
  got=$(mysql_do -N -B -e "SELECT CONCAT(mbtype, ' ', home, ' ', COUNT(*)) FROM mailbox WHERE domain = '$to' AND active = 1 GROUP BY mbtype, home")
  echo "$to: ${got:-no accounts}"
  case "$ACTION:$got" in add:*" $ROOT/ 50" | remove:) ;; *) bad=1 ;; esac
done
[ "$bad" = 0 ] || { echo "nfs-accounts: $ACTION did not give what it should" >&2; exit 1; }
