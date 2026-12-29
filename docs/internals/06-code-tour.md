# 6. Code tour

At the end of this page you know which package holds what, the one pattern that most of the code follows, which component may write which field of which object, how the tests are layered, and where to start for a given change.

The module is Go. Three binaries are built from `cmd/`. Everything else is under `internal/`, `api/` and `charts/`.

## Package map

| Path | What it holds |
|---|---|
| [api/v1alpha1](../../api/v1alpha1/modelcache_types.go) | The three custom resource types, their validation rules, and the names of the pod annotations, labels and the CSI driver ([pod.go](../../api/v1alpha1/pod.go)) |
| [cmd/controller](../../cmd/controller/main.go) | Wires the reconcilers and the webhook into one manager. Also the `mirror` subcommand that a mirror Job runs |
| [cmd/agent](../../cmd/agent/main.go) | Wires the store, the CSI server, the warmer and the node reconciler. Also the `warm` subcommand that a reader pod runs |
| [cmd/mwctl](../../cmd/mwctl/main.go) | The command-line tool. It has the commands `coldstart`, `explain` and `version` |
| [internal/controller/modelcache](../../internal/controller/modelcache/decide.go) | The resolver and the revision garbage collector |
| [internal/controller/mirror](../../internal/controller/mirror/decide.go) | Origin access for direct mode, and the mirror Jobs |
| [internal/controller/placement](../../internal/controller/placement/plan.go) | Which node holds which revision, ready labels, the warming taint, cache status |
| [internal/controller/compile](../../internal/controller/compile/decide.go) | Capture requests, compile cache entries, the readiness gate |
| [internal/controller/coldstart](../../internal/controller/coldstart/reconciler.go) | Writes the cold-start report on Ready pods |
| [internal/webhook](../../internal/webhook/pod.go) | The pod mutation, and the webhook's own certificate ([certs.go](../../internal/webhook/certs.go)) |
| [internal/agent/nodecache](../../internal/agent/nodecache/decide.go) | The agent's reconciler: fetch, retry, remove, report, disk probe |
| [internal/agent/csi](../../internal/agent/csi/server.go) | The CSI node plugin: mounts, authorization, compile volumes, capture |
| [internal/agent/warm](../../internal/agent/warm/warm.go) | Reader pods |
| [internal/agent/compile](../../internal/agent/compile/compile.go) | The compile cache trees on disk |
| [internal/agent/nvidia](../../internal/agent/nvidia/nvidia.go) | Reads GPU models and the driver version |
| [internal/store](../../internal/store/store.go) | The node store |
| [internal/manifest](../../internal/manifest/manifest.go) | Manifests, checksums and revision names as types |
| [internal/source](../../internal/source/source.go) | The `Source` interface, with the packages `hf`, `s3` and `dir` behind it |
| [internal/compilekey](../../internal/compilekey/key.go) | The pod key, the tree name, and the rules for a capturable pod |
| [internal/coldstart](../../internal/coldstart/timeline.go) | The timeline arithmetic and the engine log parsers. `collect` reads events and logs |
| [internal/explain](../../internal/explain/rules.go) | The rules of `mwctl explain`: what is known about a pod in, findings ordered by the time they cost out |
| [charts/modelwarm](../../charts/modelwarm/values.yaml) | The Helm chart: generated CRDs, RBAC, admission policies, the DaemonSet and the Deployment |
| `hack/` | Check scripts and test fixtures: `crdcheck`, `chartcheck`, `e2e`, and the scripts behind the baseline |

Two rules of dependency keep this readable. The store, the manifest package and the sources know nothing about Kubernetes. Outside tests, the controller's packages never import the agent's, and the agent's never import the controller's. What both need is in `api/v1alpha1`, `internal/manifest` and `internal/compilekey`.

## The pattern of a pure decision and a thin reconciler

Most of the logic sits in functions that take plain values and return a plan. They call no API and read no clock. The time is an argument.

| Function | Input | Output |
|---|---|---|
| `decide` in [modelcache](../../internal/controller/modelcache/decide.go) | The cache, the resolve result or error, the revision | The revision to create, namespaces to authorize or remove, the status |
| `decide` in [mirror](../../internal/controller/mirror/decide.go) | The revision, its Job, the cache that lends a token | A Job to create, Secrets to copy or delete, the revision status |
| `Plan` in [placement](../../internal/controller/placement/plan.go) | Every node, cache, revision and `NodeCache` | `NodeCache` specs, labels, taints to remove, cache statuses |
| `decide` in [compile](../../internal/controller/compile/decide.go) | One node's `NodeCache` and its pods with a compile volume | The capture requests, the entries, the results to record |
| `decide` in [agent/nodecache](../../internal/agent/nodecache/decide.go) | The spec, what is on disk, running fetches, mounts, free space | Fetches to start or cancel, revisions to remove, the status |
| `mutate` in [webhook](../../internal/webhook/pod.go) | A pod and a cache | The changed pod, or an error |
| `Build` in [coldstart](../../internal/coldstart/timeline.go) | Timestamps from the pod, events and logs | A timeline |
| `Explain` in [explain](../../internal/explain/explain.go) | A pod, its events and timeline, its `ModelCache` and its node's `NodeCache` | Findings, the bottleneck first |

The file next to each one, usually `reconciler.go`, does three things. It reads the objects into the input struct. It calls the function. It carries out the plan in a fixed order. The order is chosen so that a crash between two writes leaves a state the next pass reads back correctly. For example, the resolver removes an authorization before it writes a failed status, and adds one only after the status is written.

This split is why most tests need no cluster. To understand a behaviour, read the decision function and its test first.

## Who writes which field

Several components write to the same objects. Server-side apply keeps them from overwriting each other. With server-side apply, a writer sends only the fields it has an opinion about, under a name called a field manager. The API server records which manager owns which field and merges the writes.

| Object and fields | Writer | How |
|---|---|---|
| `ModelCache` status: `observedGeneration`, `resolvedRevision`, `commit`, `totalBytes`, condition `Resolved` | Resolver | Apply as `modelwarm-modelcache` |
| `ModelCache` status: `nodes`, `readyAt`, conditions `Ready` and `CompileCache` | Placement | Apply as `modelwarm-placement` |
| `ModelRevision` spec | Resolver | Created once, then immutable |
| `ModelRevision` status: `authorizedNamespaces` | Resolver and the garbage collector | Patch that fails if the object changed since it was read |
| `ModelRevision` status: `origin`, `mirror`, condition `Mirrored` | Mirror reconciler | Merge patch |
| `NodeCache` spec: `revisions` | Placement | Apply as `modelwarm-placement` |
| `NodeCache` spec: `captures`, `compileCaches` | Compile reconciler | Apply as `modelwarm-compile` |
| `NodeCache` status | The agent on that node | Merge patch |
| Node labels `rev.modelwarm.io/<revision>` | Placement | Apply as `modelwarm-placement` |
| Node taint `modelwarm.io/warming` | Placement, removal only | JSON patch that fails if the taint list changed |
| Pod annotation `modelwarm.io/coldstart` | Cold-start reconciler | Patch through `pods/status` |
| Pod condition `modelwarm.io/compile-cache` | Compile reconciler | Patch through `pods/status` |

The API server enforces part of this table. The chart installs admission policies, in [agent.yaml](../../charts/modelwarm/templates/agent.yaml) and [node-namespace.yaml](../../charts/modelwarm/templates/node-namespace.yaml). One lets an agent write only the status of its own node's `NodeCache`. Two more apply in the node namespace. An agent may create only reader pods there, on its own node, and may delete only pods on its own node. [Architecture, section 8](../ARCHITECTURE.md#8-security) describes the security model.

When you add a status field, decide which writer owns it and add it to that writer's apply. A field with two owners flips between their values.

## How the tests are layered

| Layer | What it covers | Where | How to run |
|---|---|---|---|
| Unit tests of the decision functions | Every branch of the logic, as table tests | `decide_test.go`, `plan_test.go`, `key_test.go`, `timeline_test.go` | `make test` |
| Reconciler tests | The order of writes and the handling of API errors, against controller-runtime's fake client | `reconciler_test.go` in each package | `make test` |
| Store and CSI tests | Real files in a temporary directory, fake mounts | `internal/store`, `internal/agent/csi` | `make test` |
| Crash tests | A child process is killed at random points, and the disk is checked each time | [store](../../internal/store/crash_test.go), [compile trees](../../internal/agent/compile/crash_test.go) | `make test` |
| Race detector | Data races in the same tests | All packages | `make race` |
| CRD rule tests | The validation rules in the generated CRDs, run in the test process | [crd_test.go](../../internal/controller/compile/crd_test.go) and the tests in `api/v1alpha1` | `make test` |
| CRD check on an API server | Valid and invalid manifests applied to a real cluster | [hack/crdcheck](../../hack/crdcheck/run.sh) | `make crdcheck` |
| Chart check | The chart rendered with Helm, then RBAC and policies checked | [chart_test.go](../../hack/chartcheck/chart_test.go) | `make test`, with Helm installed |
| End to end | The installed chart on a kind cluster, with a tiny model and a stand-in engine | [hack/e2e](../../hack/e2e/run.sh) | `make e2e` |

The repository has no envtest suite. Behaviour that needs a real API server is checked by `crdcheck` and the end-to-end run.

`make check` runs the formatter check, `go vet`, the tests, the Helm lint, and a check that generated files are current. CI adds the race detector, the linter, a vulnerability scan, a secret scan, `crdcheck` and the end-to-end run. [CONTRIBUTING.md](../../CONTRIBUTING.md) has the workflow.

## To change X, start at Y

| To change | Start at | Also touch |
|---|---|---|
| A field of an API object | The `_types.go` file in [api/v1alpha1](../../api/v1alpha1/nodecache_types.go) | Run `make generate manifests`. Update [the API reference](../api.md) and the manifests in `hack/crdcheck` |
| How a branch is resolved, or the access check | [hf.go](../../internal/source/hf/hf.go) | The resolver's [decide.go](../../internal/controller/modelcache/decide.go) for the reasons and retries |
| Which nodes get a revision, the waves, labels or the taint | [plan.go](../../internal/controller/placement/plan.go) | `plan_test.go` |
| What the webhook adds or refuses | [pod.go](../../internal/webhook/pod.go) | The pod key in `internal/compilekey`, because the key covers what the webhook adds |
| How files are fetched and verified | [ensure.go](../../internal/store/ensure.go) | The crash test must still see every state |
| When the agent starts, retries or removes a fetch | [decide.go](../../internal/agent/nodecache/decide.go) | [fetcher.go](../../internal/agent/nodecache/fetcher.go) for the goroutines |
| The mount, or authorization at mount | [server.go](../../internal/agent/csi/server.go) | [mounter_linux.go](../../internal/agent/csi/mounter_linux.go) for the system calls |
| The reader pod | [warm.go](../../internal/agent/warm/warm.go) | The admission policies in the chart, which pin the reader's shape |
| A new place to fetch from | The `Source` interface in [source.go](../../internal/source/source.go) | A new package beside `hf` and `s3` |
| The mirror Job or the token copy | [decide.go](../../internal/controller/mirror/decide.go), [job.go](../../internal/controller/mirror/job.go), [copy.go](../../internal/controller/mirror/copy.go) | The chart's [mirror.yaml](../../charts/modelwarm/templates/mirror.yaml) |
| What the compile key covers | [key.go](../../internal/compilekey/key.go) | Raise the `schema` constant so that no new key equals an old one |
| Capture rules or results | [decide.go](../../internal/controller/compile/decide.go) | [compile.go](../../internal/agent/compile/compile.go) for what the agent refuses on disk |
| A cold-start phase, or support for another engine's logs | [engine.go](../../internal/coldstart/engine.go) | [timeline.go](../../internal/coldstart/timeline.go) |
| What `mwctl explain` says about a phase or a wait | [rules.go](../../internal/explain/rules.go) | The thresholds in [explain.go](../../internal/explain/explain.go), each from the [baseline](../baseline.md) |
| RBAC, flags or chart values | [charts/modelwarm/templates](../../charts/modelwarm/templates/controller.yaml) | [chart_test.go](../../hack/chartcheck/chart_test.go) |

## Where the design is argued

The reasons behind the larger choices are in the decision records.

- [Decision 0001](../decisions/0001-warm-the-start-path.md) is why ModelWarm warms the page cache on a local disk.
- [Decision 0002](../decisions/0002-origin-direct-by-default.md) is why nodes fetch from the origin by default.
- [Decision 0003](../decisions/0003-compile-cache.md) is the compile cache design.
- [The architecture reference](../ARCHITECTURE.md) has the failure table, the metrics and the security model.
- [The plan](../PLAN.md) is the history of what was built in which order.

Image warming, off by default, pulls the engine image onto a node while the node fetches the model ([decision 0004](../decisions/0004-image-warming.md)). Placement lists the images in `NodeCache.spec.images` and holds the warming taint for them, in `internal/controller/placement/plan.go` (`listImages`, `imagesCondition`). The agent's side is `internal/agent/nodecache/images.go`: `decideImages` turns the spec's images and the pull readers on the node into each image's phase, and the reconciler creates and deletes the readers around its status write. The reader itself is `internal/agent/warm/pull.go`, the weights reader's pod with an `image` volume in place of the revision, running `agent warm --image`. The policy that admits it is in `charts/modelwarm/templates/node-namespace.yaml`, rendered only with `imageWarm.enabled`.

This is the last page of the guide. [The docs index](../README.md) lists everything else.
