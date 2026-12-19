# Security policy

ModelWarm runs a privileged node agent and handles Hugging Face tokens, so security reports matter.

## Reporting a vulnerability

Report it privately through GitHub: on the repository's **Security** tab, choose **Report a vulnerability**. Do not open a public issue or discussion for it.

Include the version or commit, what an attacker can do, and the steps to reproduce. You will get an acknowledgement within a week. Please wait for a fix to ship before disclosing.

## Supported versions

ModelWarm is pre-1.0. Fixes land on `main` and in the latest release only.

## Scope

In scope: the controller, the node agent and its CSI driver, the admission webhook, the Helm chart's RBAC and admission policy, and token handling.
