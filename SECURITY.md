# Security policy

ModelWarm runs a privileged node agent and handles Hugging Face tokens, so security reports matter.

## Reporting a vulnerability

Report it privately through GitHub: on the repository's **Security** tab, choose **Report a vulnerability**. Do not open a public issue or discussion for it.

Include the version or commit, what an attacker can do, and the steps to reproduce. You will get an acknowledgement within a week. Please wait for a fix to ship before disclosing.

## Supported versions

ModelWarm is pre-1.0. Fixes land on `main` and in the latest release only.

## Scope

In scope: the controller, the node agent and its CSI driver, the admission webhook, the Helm chart's RBAC and admission policy, and token handling.

## Verifying a release

Releases after v0.1.0 are signed by `.github/workflows/release.yaml` with [artifact attestations](https://docs.github.com/en/actions/security-for-github-actions/using-artifact-attestations). Each image, the chart and each `mwctl` binary has a SLSA build provenance attestation, which names the tag and the commit it was built from. The images and `mwctl` also have an SPDX SBOM attestation, and the SBOM files are assets of the GitHub release. Verify with a current [GitHub CLI](https://cli.github.com/), as older ones have no `gh attestation`, setting `v` to the version:

```bash
v=0.2.1
wf=ruslanpylypiuk/LLM-Warmer/.github/workflows/release.yaml

# Images: provenance for each, and the SBOM, here the agent's. Add --bundle-from-oci to read the attestation from ghcr.io.
gh attestation verify "oci://ghcr.io/ruslanpylypiuk/llm-warmer/controller:$v" --repo ruslanpylypiuk/LLM-Warmer --signer-workflow "$wf" --source-ref "refs/tags/v$v"
gh attestation verify "oci://ghcr.io/ruslanpylypiuk/llm-warmer/agent:$v" --repo ruslanpylypiuk/LLM-Warmer --signer-workflow "$wf" --source-ref "refs/tags/v$v"
gh attestation verify "oci://ghcr.io/ruslanpylypiuk/llm-warmer/agent:$v" --repo ruslanpylypiuk/LLM-Warmer --signer-workflow "$wf" \
  --predicate-type https://spdx.dev/Document/v2.3

# The chart, as helm pull fetches it.
helm pull oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version "$v"
gh attestation verify "modelwarm-$v.tgz" --repo ruslanpylypiuk/LLM-Warmer --signer-workflow "$wf" --source-ref "refs/tags/v$v"

# mwctl, after downloading it from the release.
gh attestation verify mwctl-linux-amd64 --repo ruslanpylypiuk/LLM-Warmer --signer-workflow "$wf" --source-ref "refs/tags/v$v"
```

A verified attestation proves the artifact was built by this repository's release workflow from that tag. A failure means it was not: do not run it.
