#!/usr/bin/env bash
# Signs a pushed chart by digest with a keyless cosign signature, then verifies
# it against this repository's workflow, so a signature from anyone else fails.
# Usage: sign-chart.sh <registry/repository> <version> <workflow file>
set -euo pipefail

chart=$1 version=$2 workflow=$3
identity="${GITHUB_SERVER_URL}/${GITHUB_REPOSITORY}/.github/workflows/${workflow}@${GITHUB_REF}"
issuer=https://token.actions.githubusercontent.com
digest=$(oras resolve "${chart}:${version}")

verify() {
	cosign verify "${chart}@${digest}" \
		--certificate-identity "$identity" --certificate-oidc-issuer "$issuer" >/dev/null
}

# A re-run of the job finds the chart already signed and does not sign it twice.
if verify 2>/dev/null; then
	echo "${chart}:${version} (${digest}) is already signed by ${identity}"
	exit 0
fi
cosign sign --yes "${chart}@${digest}"
verify
echo "${chart}:${version} (${digest}) signed and verified for ${identity}"
