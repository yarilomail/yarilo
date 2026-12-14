# Previews a reference server gave

Each `NN.eml` is a test message. `answers.json` holds the preview a reference
install (2.4.5, the released version, on the sandbox) gave for it. The preview
made here must match it byte for byte, because a cache record written by
either server is served by the other under the same version byte.

| file | what it tests |
|---|---|
| 01 | plain text |
| 02 | plain text with whitespace runs, longer than 200 characters |
| 03 | HTML only: `<title>`, `<style>`, a comment, `<script>`, entities, `&nbsp;`, `<br>`, CDATA, nested tags |
| 04 | HTML with a `<blockquote>` |
| 05 | multipart/alternative, plain first |
| 06 | multipart/alternative, HTML first |
| 07 | quoted lines, then a reply |
| 08 | only quoted lines |
| 09 | Cyrillic |
| 10 | 199 characters, then a 4-byte emoji |
| 11 | base64 |
| 12 | quoted-printable with soft line breaks |
| 13 | an empty body |
| 14 | an attachment only (application/pdf) |
| 15 | multipart/mixed with message/rfc822 first, then text/plain |
| 16 | a UTF-8 BOM |
| 17 | windows-1251, 8bit |
| 18 | blank CRLF lines and leading spaces |
| 19 | HTML with only spaces, an image and `&nbsp;` |
| 20 | text/calendar only |
| 21 | HTML longer than 200 characters |

Row 15 is the case the reference's development branch reworked after 2.4.5.
That change states that the result does not change, and the answer here is
the 2.4.5 one.

## How they were made

```
admin mailbox create -u u2@d00001.test PreviewVectors
admin save -u u2@d00001.test -m PreviewVectors < NN.eml        # 01 to 21, in order
admin -f json fetch -u u2@d00001.test 'uid hdr.subject body.snippet' mailbox PreviewVectors all
```

(where `admin` is the reference server's administration command; the
fetched text is the cached record without its version byte). The run was
done twice on 2026-12-14 and gave the same answers both times.
