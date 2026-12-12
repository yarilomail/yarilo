# Sandbox helpers

- `creds.sh`, `secrets.sh`: the stand's test credentials and Secrets.
- `dns-zone.sh`: writes `stand-dns/test.db` from the `dkim` table, one TXT per row with a public key, plus SOA and NS. No A or MX for the stand's own domains: mail to them goes by the relays' transport maps. The exception is `ext.test`, the mail trap: an MX on `mx.ext.test`, the trap's fixed Service address, and SPF for the pod network.
- `mailtrap.yaml`, `mailtrap-apply.sh <tag>`: the mail trap, a mail system outside the stand for `ext.test` (`yarilo-smoketest -mailtrap-*` on the yarilo image, namespace `ext-trap`). It keeps every message for `ext.test` with its envelope sender, sends as an `ext.test` author, and verifies DKIM against the stand's DNS. `hack/stand/dkim-three.sh` drives it.
- `dns-apply.sh`: installs `stand-dns` (CoreDNS serving `test.` from that file) and adds a `test:53` forward block to the cluster CoreDNS, so rspamd and every pod resolve the DKIM records. It can be run again.

A new or removed `dkim` row: run `dns-zone.sh`, commit `test.db`, run `dns-apply.sh`.

Re-enabling the microk8s `dns` addon rewrites the cluster Corefile; run `dns-apply.sh` again afterwards.
