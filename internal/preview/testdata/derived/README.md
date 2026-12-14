# Rows that follow from the part choice

`rfc822-only.eml` holds text only inside an attached `message/rfc822`, beside a
PDF. The part choice finds no text part in it, so the preview is empty and
the cached record is the version byte alone. That choice is the same in the
reference's 2.4.5 and on its development branch, where the later change
766097d3 only affects making the text from a part that was chosen. The row
is derived from that, not taken from a server, which is why it is not in
`../reference/answers.json`.
