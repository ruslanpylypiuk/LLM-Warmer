# Contributing to ModelWarm

Thanks for helping. ModelWarm is a Kubernetes controller, node agent and CSI driver that gets LLM weights onto GPU nodes, and into their RAM, before an inference pod asks for them. Read [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) before a change that crosses components.

## Questions and ideas

Ask questions and float ideas in [Discussions](https://github.com/ruslanpylypiuk/LLM-Warmer/discussions). Open an issue for a bug you can reproduce, or for a feature with a concrete use case. Report security problems privately, as [SECURITY.md](SECURITY.md) describes.

## Making a change

1. Fork the repository and branch from `main`. Name the branch `feat/`, `fix/`, `docs/`, `chore/` or `refactor/` plus a short topic.
2. For a bug, write a test that fails first, then fix it.
3. Run the checks below. CI runs them too, and every one must pass before a merge.
4. Open a pull request against `main`. Its description should cover why the change is needed, what changed, and how you verified it.

Commit subjects follow `type(scope): subject`, for example `fix(placement): a rollout no longer stalls on cordoned nodes`.

## Checks

You need Go (the version in `go.mod`), Helm, and [golangci-lint](https://golangci-lint.run/) v2.16.

```bash
make check      # gofmt, vet, unit tests, generated-file freshness, helm lint
make race       # unit tests under the race detector
make lint       # golangci-lint
make vuln       # govulncheck
make secrets    # gitleaks over the branch's history
```

Go builds and tests 2 packages at a time to keep memory low. With memory to spare, raise it, as CI does: `make check P=8`. `make test COVERPROFILE=cover.out` also writes a coverage profile, which CI uploads to Codecov.

`make crdcheck` and `make e2e` need a cluster in your current kubectl context (kind works). `make e2e` installs nothing itself: it expects the chart installed, and it briefly stops the controller and the agent and drops a node's page cache, so never run it against a cluster others rely on. With the chart's `compileCache.enabled`, it also needs a stand-in engine on the nodes: `hack/e2e/engine/load.sh <kind cluster>` builds it and loads it by tag and by digest, as CI does. A pod can be captured only if its image holds a digest, and `kind load` imports an image under its tag alone, so the script adds the name by digest on each node with `ctr`. The digest changes with each build, and `make e2e` reads it from the node's status.

If you change a type in `api/`, run `make generate manifests` and commit the result.

## Docs

Behaviour changes update [docs/api.md](docs/api.md) or [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) in the same pull request. A number you measured belongs in [docs/baseline.md](docs/baseline.md), with the setup and the number of runs.

## License

By contributing, you agree that your contributions are licensed under the [Apache License 2.0](LICENSE).
