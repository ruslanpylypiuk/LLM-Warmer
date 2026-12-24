# ModelWarm documentation

This page is the index of the docs. It lists every document and gives a reading order for three kinds of reader.

The docs come in two kinds. The **internals guide** explains how ModelWarm works and why, from first concepts to the code. Read it front to back. The **reference** pages list every field, limit, flag and failure. Look things up in them. The guide links to the reference wherever a full list exists.

## Reading paths

### You want to serve a model

You write a `ModelCache` and a pod. You want the pod to start fast.

1. [The project README](../README.md) says what ModelWarm does and what was measured.
2. [Quickstart, steps 4 to 7](quickstart.md#4-cache-a-model) cache a model, give a pod the model, and read the cold-start report. [Step 8](quickstart.md#8-move-to-a-new-model-version) moves a workload to a new version of the model, and [step 9](quickstart.md#9-gated-models) covers gated models.
3. [Concepts](internals/01-concepts.md) explains where the time of a start goes and which part ModelWarm removes.
4. [Life of a pod](internals/03-life-of-a-pod.md) explains what the annotation does to your pod and why a pod can be refused.
5. [API reference, using a model in a pod](api.md#using-a-model-in-a-pod) lists every change and refusal.

### You run the cluster

You install the chart, choose the nodes, and get called when a cache does not become Ready.

1. [Quickstart, steps 1 to 3](quickstart.md#1-prerequisites) cover the prerequisites, the node choice and the install. The later steps cover [the mirror](quickstart.md#10-the-s3-mirror-opt-in), [the compile cache](quickstart.md#11-the-compile-cache-opt-in), [image warming](quickstart.md#12-image-warming-opt-in), [nodes from an autoscaler](quickstart.md#13-nodes-from-an-autoscaler), [upgrade](quickstart.md#14-upgrade) and [uninstall](quickstart.md#15-uninstall).
2. [Concepts](internals/01-concepts.md) and [Life of a model](internals/02-life-of-a-model.md) explain what happens after `kubectl apply` and where to look when it stalls.
3. [The node store](internals/04-node-store.md) explains the disk layout, crash recovery, and the two disk limits.
4. [Architecture](ARCHITECTURE.md) has the [failure modes](ARCHITECTURE.md#6-failure-modes), the [metrics](ARCHITECTURE.md#7-observability) and the [security model](ARCHITECTURE.md#8-security).
5. [API reference, placement](api.md#placement) covers the node labels and the warming taint.
6. [Decision 0002](decisions/0002-origin-direct-by-default.md) says when to turn the mirror on.

### You want to change the code

Read the internals guide in order. Each page ends with a link to the next.

1. [Concepts](internals/01-concepts.md)
2. [Life of a model](internals/02-life-of-a-model.md)
3. [Life of a pod](internals/03-life-of-a-pod.md)
4. [The node store](internals/04-node-store.md)
5. [The compile cache](internals/05-compile-cache.md)
6. [Code tour](internals/06-code-tour.md), which ends with a table of where to start for each kind of change

Then read [CONTRIBUTING.md](../CONTRIBUTING.md) for the workflow and the checks, and the decision records for the reasons behind the design.

## All documents

### Internals guide

| Page | What you learn |
|---|---|
| [1. Concepts](internals/01-concepts.md) | Why a start is slow, the page cache, why a reader pod, the three objects, a glossary |
| [2. Life of a model](internals/02-life-of-a-model.md) | From `kubectl apply` of a `ModelCache` to Ready on the nodes, direct and through the mirror |
| [3. Life of a pod](internals/03-life-of-a-pod.md) | The webhook, scheduling, the mount, warming on mount, the cold-start report |
| [4. The node store](internals/04-node-store.md) | The disk layout, verification, crash recovery, locks, the disk floor |
| [5. The compile cache](internals/05-compile-cache.md) | Keys, private volumes, capture, the readiness gate, isolation, cleanup |
| [6. Code tour](internals/06-code-tour.md) | The package map, the decide and plan pattern, field ownership, the test layers |

### Reference

| Document | What is in it |
|---|---|
| [Quickstart](quickstart.md) | From install to a pod that mounts a warm model, a move to a new model version, gated models, the mirror, the compile cache, upgrade, uninstall |
| [API reference](api.md) | Every field of the three custom resources, the pod annotations, placement, labels and the taint |
| [Architecture](ARCHITECTURE.md) | Components, state and owners, key flows, failure modes, observability, security |
| [Baseline](baseline.md) | The cold-start measurements and how to rerun them |

### Decisions and history

| Document | What is in it |
|---|---|
| [Decision 0001](decisions/0001-warm-the-start-path.md) | Why ModelWarm warms the start path on the node |
| [Decision 0002](decisions/0002-origin-direct-by-default.md) | Why nodes fetch from Hugging Face by default, and when the mirror helps |
| [Decision 0003](decisions/0003-compile-cache.md) | The compile cache: a private volume per pod, captured by the agent before the pod takes traffic |
| [Decision 0004](decisions/0004-image-warming.md) | Image warming: an image is pulled when its cache is placed. The pull is built and off by default. On a GPU it made a new node Ready 72 and 101 s sooner, and missed two of its three marks. The GPU probe dropped the second half, reading image files at mount |
| [Decision 0005](decisions/0005-rollouts-and-disk-cleanup.md) | Rollouts and disk cleanup: a new revision is a new ModelCache, nothing is evicted, and a full node refuses the newcomer and says so. Accepted. The rollout, the full-node report and the un-place rule are built and tested on kind |
| [Decision 0006](decisions/0006-peer-fetch.md) | Peer-to-peer fetch between nodes: not built now, and why |
| [Plan](PLAN.md) | The phases and the order in which the parts were built |

## What is built

The weight path is built and measured: prefetch, verification, the read-only mount, warming on mount, and the cold-start report. The compile cache is built and opt-in. On a GPU it met its marks. Image warming is built and off by default: a node pulls the images its caches list while it fetches the model. On a GPU it made a new node Ready sooner and missed two of its three marks ([baseline](baseline.md#the-image-pull-on-a-new-node-arm-p-23-dec)). A move to a new model version, a second cache and the workload's own rolling update, is documented and checked on kind. A node without room for a new revision keeps the cache from `Ready`, with reason `NoRoom`, and a new node given more than its disk holds lets the revisions it has not started go ([decision 0005](decisions/0005-rollouts-and-disk-cleanup.md)).
