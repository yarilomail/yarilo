# The reference's folder-key vectors

Made by the reference server 2.4.5 on the stand on 2026-12-09, in a pod of
its own image with a config of its own (`conf-*`), the running server not
touched. Every key and password here was made for these vectors in that
session: the global keys (`keys/`), the login and key passwords
(`passwords`, `users`). Nothing here existed before.

- Driver sdbox, attribute dict in the file driver's format
  (`home/<user>/dovecot-attributes`).
- Per curve (prime256v1, secp384r1, secp521r1, X25519, X448): a user whose
  key is under NONE (`u-<curve>-none`), one under PASSWORD with the login
  password (`u-<curve>-password`), and a reader (`r-<curve>`).
- Per user: one message in INBOX and in Work, a second Work key made after
  the first message and one message under it (`msg/` holds the plaintexts).
- `u-<curve>-none` shares `Shared` (one message) with the reader and with
  anyone: a copy wrapped to the reader's user key, and one kept unwrapped.
- Not here: a user key under KEY (wrapped to a global key). The reference
  crashes making one (`conf-*-key`): it looks the encryption key up with no
  key id. See docs-internal for the session report.
