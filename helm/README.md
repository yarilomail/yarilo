# yarilo

The Helm chart of [YariloMail](https://yarilomail.org), a mail server written in
Go that serves IMAP, POP3, Submission, LMTP, ManageSieve and JMAP. One chart
deploys either a standalone stack or a director ring with backends.

## Install

The chart needs cert-manager for TLS and a MySQL or PostgreSQL userdb; the
[installation guide](https://doc.yarilomail.org/latest/installation/) walks
through both. Then:

```sh
helm install yarilo oci://ghcr.io/yarilomail/charts/yarilo \
  --version <version> -n mail --create-namespace -f my-values.yaml
```

Every setting in `values.yaml` is described in the
[documentation](https://doc.yarilomail.org/latest/), which is the reference for
this chart.

## Verify the chart

From 2.4.9 each released chart is signed with a keyless cosign signature issued
to the release workflow of this repository:

```sh
cosign verify ghcr.io/yarilomail/charts/yarilo:<version> \
  --certificate-identity https://github.com/yarilomail/yarilo/.github/workflows/ci.yml@refs/heads/main \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

## License

AGPL-3.0.
