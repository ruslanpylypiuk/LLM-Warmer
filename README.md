<div align="center">

<img src="assets/icon.svg" width="150" alt="ModelWarm logo: a brain with a heating radiator inside">

# ModelWarm

**A Kubernetes operator that gets LLM inference pods (vLLM or any engine that reads a file path) to Ready faster, by having the model's weights already on the GPU node, and in its RAM, when the engine asks for them.**

<pre>
✅ Kubernetes-native CRDs         ✅ Any engine, plain file path     ✅ Content-addressed node store
✅ Checksum-verified weights      ✅ Crash-safe, resumable fetches   ✅ Per-namespace access to gated models
✅ Cold-start tracer (mwctl)      ✅ Measured on a real GPU node     ✅ Hugging Face direct, S3 mirror opt-in
</pre>

---

[![CI](https://github.com/ruslanpylypiuk/LLM-Warmer/actions/workflows/ci.yaml/badge.svg)](https://github.com/ruslanpylypiuk/LLM-Warmer/actions/workflows/ci.yaml)
[![Coverage](https://codecov.io/gh/ruslanpylypiuk/LLM-Warmer/graph/badge.svg)](https://codecov.io/gh/ruslanpylypiuk/LLM-Warmer)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/ruslanpylypiuk/LLM-Warmer/badge)](https://scorecard.dev/viewer/?uri=github.com/ruslanpylypiuk/LLM-Warmer)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)
![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)
![Kubernetes](https://img.shields.io/badge/Kubernetes-1.37-326CE5?logo=kubernetes&logoColor=white)
![Status](https://img.shields.io/badge/status-alpha-orange)

<p align="center">
  <a href="#why">Why</a> •
  <a href="#measured-results">Results</a> •
  <a href="#how-it-works">How it works</a> •
  <a href="docs/quickstart.md">Quickstart</a> •
  <a href="#try-what-works-today">Try it</a> •
  <a href="#api">API</a> •
  <a href="#roadmap">Roadmap</a> •
  <a href="docs/ARCHITECTURE.md">Architecture</a>
</p>

&nbsp;

</div>

# Why

A vLLM pod that starts on a fresh GPU node spends two to three minutes before it serves a token. Downloading weights is only part of that. Python imports, reading weights from disk, `torch.compile`, CUDA graph capture and engine init each cost tens of seconds. ModelWarm is not another model cache. It is the orchestration and observability layer around model preparation:

✅ **Decide where models go -** A `ModelCache` names a model and a node selector. ModelWarm pins the revision and places it on matching nodes in waves.</br>
✅ **Warm, not just downloaded -** Weights are fetched and verified on the node's local disk ahead of time, then read into the page cache when a pod mounts them, so the engine loads from RAM.</br>
✅ **Engine-agnostic -** Pods get a read-only directory through a CSI volume. vLLM, SGLang, TGI or anything else that reads files works unchanged.</br>
✅ **Safe sharing -** Two namespaces caching the same commit share one copy on disk, but each namespace must prove access to a gated model with its own token.</br>
✅ **Measured -** Every pod that gets a model is annotated with how long it took to start and where the time went, and Prometheus has the same per model. `mwctl coldstart` does it for any other pod, and `mwctl explain` names what slowed a start, or what a pod still waits on, and what to change.</br>

&nbsp;

# Measured results

vLLM 0.35.0, Qwen2.5-7B-Instruct (15.2 GB), one g5.2xlarge (A10G 24 GB, local NVMe), page cache dropped before each run, median of 3 to 5 runs. Full method and spreads are in [docs/baseline.md](docs/baseline.md).

| Arm | How the weights reach the GPU | Weight load | Pod start to Ready |
|---|---|---:|---:|
| a | Hugging Face download at start | 97 s download | 202 s |
| c | Local NVMe copy, read cold | 45 s | 147 s |
| b | In-region S3 with `runai_streamer` | 14 s | 120 s |
| h | Local NVMe copy, warmed into RAM by a reader pod at pod creation | **1.9 s** | **104 s** |
| i | **ModelWarm**: CSI volume from the node store, warmed on mount by the agent's reader pod | **1.8 s** | **104 s** |
| f | S3 streamer plus a kept `torch.compile` cache | 14 s | 104 s |
| g | Arm f plus the container image's files already in RAM | 14 s | **76 s** |

What this taught us, and what ModelWarm now targets ([decision 0001](docs/decisions/0001-warm-the-start-path.md)):

- On this instance, in-region S3 (1.2 GB/s) beats a cold read from local NVMe (345 MB/s, measured with `fio`). Local disk wins only when the bytes are **already in RAM** before the engine asks, which a warm-on-mount reader pod achieves even from the slow disk. ModelWarm's own warm-on-mount (arm i) matches the hand-built arm h: its reader finishes about 10 s before vLLM reads the first shard. With `warm: None` the same volume takes 147 s, as arm c does.
- The gain from warming depends on the disk. On a g6e.12xlarge, whose NVMe reads at 2.6 GB/s, warming on mount saved 4 s for this model (96 s to 92 s) and 7 s for Qwen2.5-14B (112 s to 105 s). The compile cache saved 12 s more for both ([30 Dec run](docs/baseline.md#a-faster-gpu-node-7b-and-14b-30-dec)).
- After the weights, the biggest wins are the **compile cache** (16 s) and **warm image files** (28 s). Both are on the roadmap directly after the MVP.

&nbsp;

# How it works

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/diagrams/how-it-works-dark.svg">
    <img src="docs/diagrams/how-it-works-light.svg" alt="A ModelCache in namespace team-a goes to the controller, which resolves it on Hugging Face with team-a's token, creates one shared ModelRevision with files and checksums, and writes the desired revisions into a NodeCache per node. The node agent DaemonSet fetches and verifies the files into the node's content-addressed NVMe store. An inference pod mounts them read-only through CSI, and a reader pod warms them into node RAM. Numbered badges mark the five steps below." width="100%">
  </picture>
</p>

<sub>Edit the diagram in <a href="https://excalidraw.com">Excalidraw</a> from <a href="docs/diagrams/how-it-works.excalidraw"><code>docs/diagrams/how-it-works.excalidraw</code></a>, or change the scene in <a href="hack/diagrams/render.mjs"><code>hack/diagrams/render.mjs</code></a> and run <code>npm run render</code> there.</sub>

1. **Resolve.** The controller resolves a `ModelCache` to an exact commit and a file manifest with checksums, using that namespace's own token, and creates a cluster-scoped `ModelRevision`. The same commit and file filter always produce the same revision name, so namespaces share it.
2. **Place.** The controller writes the revision into the `NodeCache` of each matching node, a few nodes at a time, and labels nodes once they are ready.
3. **Fetch.** Each node agent fetches only what is missing, straight from Hugging Face, into a content-addressed store: parallel ranged reads written in place, one sequential checksum pass, then rename. A crash at any point resumes cleanly. The regional mirror is optional. With `--mirror-bucket`, a Job first copies the revision into an in-region bucket once, verifying every checksum, and the agents read that instead, with the node's own cloud identity. The origin is then read once, not once per node, and tokens stay off the nodes ([decision 0002](docs/decisions/0002-origin-direct-by-default.md) says when that pays).
4. **Mount and warm.** A pod gets the revision as a read-only CSI volume. On mount, a short-lived reader pod with no memory limit reads the files into the page cache. A separate pod is needed because Linux charges page cache to the cgroup that reads the file first.
5. **Measure.** Once the pod is Ready, the controller attributes its start to scheduling, image pull, imports, weight load, compile and engine init, in an annotation on the pod and in Prometheus histograms. `mwctl coldstart` prints the same for any pod.

[Read the architecture](docs/ARCHITECTURE.md) • [Read the plan](docs/PLAN.md)

&nbsp;

# Try what works today

**[Quickstart](docs/quickstart.md):** install v0.2.1 from its OCI chart, cache a model, and give a pod a warm copy of it, on GPU nodes or on kind.

ModelWarm is pre-alpha. The pieces below are built and tested, and so are the node agent that fills each node's store from Hugging Face or the regional mirror, the placement controller that rolls a model out to its nodes in waves, labels the nodes that hold it, and lifts their startup taint, the CSI driver that mounts a ready model into a pod read-only, and warm-on-mount, which reads it into the node's RAM while the engine starts. The pod webhook then gives any pod the model from one annotation, and the controller reports how long each of those pods took to start.

**Trace any pod's cold start** (works on any cluster, no install):

```bash
go install github.com/ruslanpylypiuk/LLM-Warmer/cmd/mwctl@latest
mwctl coldstart -n my-namespace pod/my-vllm-pod
mwctl coldstart -n my-namespace -o json pod/my-vllm-pod
mwctl explain -n my-namespace pod/my-vllm-pod    # the bottleneck, why, and what to change
```

**Fetch a model into a node store** with the same library the agent uses:

```bash
go run ./hack/storefetch --repo Qwen/Qwen2.5-0.5B \
  --include '*.json,*.safetensors,*.txt' --root /tmp/mw-store
# a second run reads nothing from the network
```

**Install the CRDs and run the resolver controller** against your current kubeconfig:

```bash
kubectl apply -f charts/modelwarm/crds/
kubectl create namespace modelwarm-system
kubectl create namespace modelwarm-system-node # token copies for nodes, and agents' reader pods
go run ./cmd/controller --namespace=modelwarm-system
```

No bucket and no cloud identity are needed: nodes fetch each revision straight from Hugging Face. To mirror each revision into an in-region S3 bucket instead, add `--mirror-bucket <bucket> --mirror-image <controller image>`. The controller then runs one `controller mirror` Job per revision in its namespace, as the `modelwarm-mirror` service account (`charts/modelwarm/templates/mirror.yaml`), which needs read and write access to the bucket, and nodes read the bucket with their own identity. Turn it on for many nodes, gated models, Hugging Face rate limits, or nodes far from the Hub ([decision 0002](docs/decisions/0002-origin-direct-by-default.md)).

```yaml
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
metadata: {name: qwen, namespace: team-a}
spec:
  source:
    huggingFace:
      repo: Qwen/Qwen2.5-0.5B
      include: ["*.json", "*.safetensors", "*.txt"]
      # tokenSecretRef: {name: hf-token, key: token}   # for gated repos
  placement:
    nodeSelector: {nvidia.com/gpu.present: "true"}
```

```bash
kubectl get modelcache -A
kubectl get modelrevision
```

With the chart from `charts/modelwarm` installed (it needs Kubernetes 1.30 or later, and its namespace must allow privileged pods: the agent mounts models into pods, which needs Linux 5.12 or later on the nodes; it creates a second namespace, `<namespace>-node`, for the agents' reader pods and token copies; without `--set mirror.bucket=...` it needs no bucket), a pod in `team-a` gets the model from one annotation. Point the engine at the path it is given:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata: {name: vllm, namespace: team-a}
spec:
  selector: {matchLabels: {app: vllm}}
  template:
    metadata:
      labels: {app: vllm}
      annotations: {modelwarm.io/cache: qwen}      # the ModelCache above
    spec:
      containers:
        - name: vllm
          image: vllm/vllm-openai:v0.35.0
          args: [--model, $(MODELWARM_MODEL_PATH)] # /models/qwen, read-only
```

The webhook mounts the model, keeps the pod on the cache's nodes, prefers those that already hold it, and sets `HF_HUB_OFFLINE=1`. A pod whose namespace has no such `ModelCache` is refused when it is created. [What it does, field by field](docs/api.md#using-a-model-in-a-pod).

Once the pod is Ready, it says where its start went ([every field](docs/api.md#how-long-a-pod-took-to-start)):

```bash
kubectl get pod -n team-a -l app=vllm -o jsonpath='{.items[0].metadata.annotations.modelwarm\.io/coldstart}'
```

The controller and the agent serve Prometheus metrics on port 8080. With the Prometheus operator and Grafana's dashboard sidecar, add `--set metrics.podMonitor.enabled=true,metrics.dashboard.enabled=true`. Reading engine phases needs the right to read pod logs in the whole cluster. `--set coldstart.readLogs=false` gives it up ([the tradeoff](docs/ARCHITECTURE.md#8-security)).

## Test locally

```bash
make check      # gofmt, vet, unit tests (incl. a 60-kill crash test of the store), generated-file freshness, helm lint
make race       # unit tests under the race detector
make lint       # golangci-lint v2.16 (install it first)
make vuln       # known vulnerabilities our code can reach
make secrets    # leaked credentials and AWS account IDs in the branch's history
make e2e        # one annotation to a mounted model and its cold-start report, on a cluster with the chart installed (stops its controller and agent for a moment)
make crdcheck   # valid and invalid objects against a real API server (uses your kubeconfig)
```

&nbsp;

# API

Three objects, each with one writer per section. Full reference in [docs/api.md](docs/api.md).

| Object | Scope | Spec written by | Status written by |
|---|---|---|---|
| `ModelCache` | Namespaced | User | Controller |
| `ModelRevision` | Cluster, immutable spec | Controller, once | Controller (authorized namespaces, mirror or origin access) |
| `NodeCache` | Cluster, one per node | Controller | That node's agent (bytes, resident bytes, disk speed) |

&nbsp;

# Roadmap

- [x] **Phase 0.** Scaffold, `mwctl coldstart` tracer, GPU baseline (8 arms) and the warm-the-start-path decision
- [x] **Node store.** Content-addressed, crash-safe, resumable store with page-cache warming and residency reporting
- [x] **API types.** `ModelCache`, `ModelRevision`, `NodeCache` with CEL validation
- [x] **Resolver controller.** Pinned revisions, per-namespace authorization, revision GC
- [x] **Regional mirror.** One origin download per revision into in-region object storage
- [x] **Node agent, placement, CSI driver.** Prefetch onto matching nodes in waves, ready labels, read-only mounts checked per namespace
- [x] **Warm-on-mount.** A reader pod reads the mounted revision into page cache: vLLM reaches Ready in 104 s with a 1.8 s weight load
- [x] **Origin-direct fetch.** Nodes fill straight from Hugging Face with no bucket; the regional mirror is opt-in
- [x] **Pod webhook.** One annotation mounts the model and steers the pod to a node that holds it
- [x] **Metrics.** A cold-start breakdown on every pod with a model, Prometheus metrics, and a Grafana dashboard
- [x] **MVP proof.** The annotated vLLM Deployment on a GPU: 104 s to Ready, 15 s faster than S3 streaming. Release workflow and quickstart
- [x] **Compile cache.** Opt-in. Each engine pod gets a private volume, and the agent captures it before the pod takes traffic. vLLM reaches Ready in 78 s, 27 s faster than without it ([1 Jan run](docs/baseline.md#where-engine-other-goes-31-dec))
- [x] **mwctl explain.** Names the phase that cost a start the most, why as far as the cluster shows, and what to change, and for a pod that is not Ready, what it waits on
- [ ] **Image warming.** Opt-in. A node pulls the engine image while it fetches the model, and keeps its warming taint until the pull ends ([decisions/0004](docs/decisions/0004-image-warming.md)). Built and off by default. On a GPU a new node was Ready after 396 and 400 s, against 572 s without it, and one of its three marks is missed ([baseline](docs/baseline.md#the-rerun-with-the-taint-fix-1-jan)). Reading image files into RAM missed its mark in the GPU probe and is not built
- [ ] **Lifecycle and distribution.** Rollouts, disk cleanup, autoscaling with a startup taint, peer-to-peer fetch. Rollouts and disk cleanup are decided in [decisions/0005](docs/decisions/0005-rollouts-and-disk-cleanup.md): a new model version is a second ModelCache and the workload's own rolling update, which the [quickstart](docs/quickstart.md#8-move-to-a-new-model-version) documents and the kind e2e tests. A node without room for a new version says so: the cache stays `Ready=False` with `NoRoom`, and `status.nodes.noRoom` counts such nodes. A new node given more than its disk holds keeps the first revisions by name that fit, and lets the others go until it has room. A pod that lands on a node without its version is told that the version is not placed there. Autoscaling was run with Karpenter and its KWOK provider on kind, with no cloud and no real agent, by [hack/autoscale/run.sh](hack/autoscale/run.sh). The [quickstart](docs/quickstart.md#13-nodes-from-an-autoscaler) gives the NodePool, the Cluster Autoscaler flag and the pitfalls. Peer-to-peer fetch is not built now: [decisions/0006](docs/decisions/0006-peer-fetch.md) shows that letting more nodes fetch at once helps more, and the [quickstart](docs/quickstart.md#how-many-nodes-fetch-at-once) says how

&nbsp;

# Documentation

| Document | What's in it |
|---|---|
| [Docs index](docs/README.md) | Every document, with reading paths for a user, an operator and a contributor |
| [Internals guide](docs/internals/01-concepts.md) | Six pages from the concepts to a code tour, for readers new to CSI and the page cache |
| [Quickstart](docs/quickstart.md) | From install to a pod that mounts a warm model, gated repos, the S3 mirror, uninstall |
| [Architecture](docs/ARCHITECTURE.md) | Components, state ownership, flows, failure modes, GPU testbed |
| [Plan](docs/PLAN.md) | Data shapes, phases, PR landing order and pass marks |
| [Baseline](docs/baseline.md) | The cold-start measurements and how to rerun them |
| [Decision 0001](docs/decisions/0001-warm-the-start-path.md) | Why warm the start path on the node, filled from a regional mirror |
| [Decision 0002](docs/decisions/0002-origin-direct-by-default.md) | Why nodes fetch from Hugging Face by default, and when to turn the mirror on |
| [Decision 0003](docs/decisions/0003-compile-cache.md) | The compile cache: a private volume per pod, captured by the agent before the pod takes traffic |
| [Decision 0004](docs/decisions/0004-image-warming.md) | Image warming: an image is pulled when its cache is placed. The pull is built and off by default. On a GPU it made a new node Ready 176 and 172 s sooner, and missed one of its three marks. The GPU probe dropped the second half, reading image files at mount |
| [Decision 0005](docs/decisions/0005-rollouts-and-disk-cleanup.md) | Rollouts and disk cleanup: a new revision is a new ModelCache, nothing is evicted, and a full node refuses the newcomer and says so. Accepted. The rollout, the full-node report and the un-place rule are built and tested on kind |
| [Decision 0006](docs/decisions/0006-peer-fetch.md) | Peer-to-peer fetch between nodes: not built now, and why |
| [API reference](docs/api.md) | Every field of the three CRDs |

&nbsp;

### How it is built

The code is written with the help of AI coding tools, Claude and Antigravity. A person designs the architecture: every design decision in [docs/decisions](docs/decisions) is the author's. Every change is reviewed by hand, and also by other models acting as judges, before it merges, and has to pass the same CI as any other change.

&nbsp;

### License

ModelWarm is released under the [Apache 2.0](LICENSE) license.
