# A folder where a reference server cached the previews

The files of one folder from a reference install (2.4.5, mdbox) on the
sandbox, copied off its volume unchanged, after it cached the preview of the
21 messages in `../reference`. `internal/msgcache/preview_adopted_test.go`
converts the folder with our index code and reads every cached preview back.

| file | what it is |
|---|---|
| `dovecot.index.log` | the folder's index (there is no `dovecot.index` beside it yet) |
| `dovecot.index.cache` | the folder's cache, with a `body.snippet` record for each of the 21 messages: the version byte `1`, then the text |
| `dovecot.map.index`, `dovecot.map.index.log` | the account's map; it also lists the account's other storage files, which are not here |
| `storage/m.4` to `storage/m.12` | the storage files holding the 21 messages, two or three to a file |

## How they were made

```
admin mailbox create -u u2@d00001.test PreviewVectors
admin -o mdbox_rotate_size=1k save -u u2@d00001.test -m PreviewVectors < NN.eml   # 01 to 21, in order
admin -f json fetch -u u2@d00001.test 'uid hdr.subject body.snippet' mailbox PreviewVectors all
```

(where `admin` is the reference server's administration command). The small
rotate size keeps the account's other mail out of the storage files. The
fetched previews were the same as in `../reference/answers.json`. Made on
2026-12-14.
