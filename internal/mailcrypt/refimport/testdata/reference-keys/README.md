# The reference's folder-key vectors

Made by the reference server 2.4.5 on the stand on 2026-12-09, in a pod of
its own image, the running server not touched. Every key and password here
was made for these vectors in that session; nothing here existed before.
The session, its configuration and its output: docs-internal#401.

- `home/`: one directory a user, as the reference left it: the sdbox mail
  and index log of each folder, and the user's attribute dict, a file in
  the file dict's format in the user's home.
  - Per curve (prime256v1, secp384r1, secp521r1, X25519, X448): a user
    whose key is under NONE (`u-<curve>-none`), one whose key is under
    PASSWORD with the login password (`u-<curve>-password`), and a reader
    (`r-<curve>`).
  - Per user: one message in INBOX and in Work, a second Work key made
    after the first message, and one message under it.
  - `u-<curve>-none` shares `Shared` (one message) with the reader and with
    anyone: a copy wrapped to the reader's user key, and one kept unwrapped.
- `msg/`: each message as it was handed to the reference.
- `passwords`: the login password of each curve's users, which is the key
  password of the PASSWORD users.

- `mdbox/m-prime256v1-none`: one user's mdbox store, made by the reference
  server 2.4.5 on the stand on 2026-12-10 with docs-internal's
  `tools/reference-store/make-store.sh`, in a pod of its own, the running
  server not touched; its key and the user key (prime256v1, under NONE)
  were made in that session. The home as the reference left it: the dict
  at its root, the mail under `mdbox/` (the map and `storage/m.1`, each
  folder's index log). INBOX with one message, Work with one, a second
  Work key and one message under it. Each body is
  `reference body m-prime256v1-none <folder> <n>`. Read by
  `app/yarilo-migrate` `TestReferenceKeysTakeEachAccountsOwnDriver`: the
  keys imported through the migrator's entry, every message read through
  the mdbox driver.

Read by `internal/mailcrypt/refvectors_test.go`:
`TestTheReferencesVectorsReadInPlace` reads `home/`, `msg/` and
`passwords`; `TestTheReferencesSharedCopiesOpen` reads `home/`.

Not here: a user key under KEY (wrapped to a global key). This reference
version crashes making one; that form rests on the vectors the tests make
themselves (`refstream/refkeytest`).
