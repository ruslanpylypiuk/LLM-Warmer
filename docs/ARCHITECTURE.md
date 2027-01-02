# ModelWarm architecture (v0.1 target)

This document describes the shape of the system. [PLAN.md](PLAN.md) gives the order it is built in. If the two disagree on a type or an owner, this document wins and the plan gets fixed.

## 1. Context

```mermaid
flowchart LR
  user[Platform user] -->|ModelCache, annotated Deployment| api[(kube-apiserver)]
  subgraph cp[modelwarm-system]
    ctrl[modelwarm-controller x2<br/>reconcilers: leader only<br/>webhook + metrics: all replicas]
  end
  subgraph node[Each GPU node]
    agent[modelwarm-agent DaemonSet<br/>fetcher + store + CSI node]
    disk[(local NVMe<br/>/var/lib/modelwarm)]
    pod[inference pod<br/>vLLM, SGLang, ...]
    kubelet[kubelet]
  end
  api <--> ctrl
  api <--> agent
  agent --> disk
  kubelet -->|NodePublishVolume| agent
  pod -.ro bind mount.-> disk
  agent -->|ranged GET, token Secret if gated<br/>default| origin
  agent -.->|ranged GET, node identity<br/>with --mirror-bucket| mirror[(regional mirror, optional<br/>S3, in the nodes' region)]
  ctrl -->|resolve revision, auth check| origin[(Hugging Face Hub)]
  ctrl -.->|one mirror Job per revision<br/>with --mirror-bucket| mirror
  prom[Prometheus] --> ctrl & agent
```

There are two binaries and one CLI. Nothing else runs in the cluster.

| Binary | Runs as | Owns |
|---|---|---|
| `modelwarm-controller` | Deployment, 2 replicas | Revision resolution, authorization, the optional regional mirror (one Job per revision) or the token copies nodes read without it, placement, node labels and taints, pod webhook, cold-start reporting |
| `modelwarm-agent` | DaemonSet on nodes matching any placement (privileged, mount propagation `Bidirectional`, from PR7) | Node store, fetching from the origin or the mirror, verification, CSI node service, warm-on-mount reader pods, inventory status |
| `mwctl` | Laptop or CI | Cold-start tracing, and explaining a slow or stuck start |

## 2. Two shapes considered

**Shape A (chosen): two binaries, push placement.** The controller decides which revisions every node should hold and writes them into `NodeCache.spec`. The agent only carries out its own spec. The fetcher and the CSI server live in one agent process.

**Shape B: four binaries, pull placement.** Separate webhook and controller Deployments. The agent is split into a fetcher container and a CSI container. Each agent watches every `ModelCache` and decides for itself whether its node should hold the model.

Why A wins:
- **One owner per piece of state.** In B, placement is decided by N agents at once. Concurrency limits ("4 nodes at a time") and capacity checks then need distributed coordination. In A, placement is a pure function in one leader.
- **Store lock and mount refcount share one process.** `Remove(rev)` must exclude `NodePublishVolume`. In B, two containers sharing a hostPath need a file lock protocol. In A it is one in-process mutex per revision, and mountinfo stays the recovery source.
- **The webhook reads what the controller already caches.** Pinning a pod to a revision needs the `ModelCache` and `ModelRevision` informers. A separate webhook duplicates those caches and can disagree with the controller for a moment.
- **Watch cost.** In B every agent watches every `ModelCache` (N×M events). In A each agent watches one object.

What A costs: the webhook shares a process with reconcilers, so a crashing reconciler takes the webhook down with it. Mitigation: 2 replicas, the webhook served by every replica (not leader-gated), a PodDisruptionBudget, and `failurePolicy: Fail` scoped by `matchConditions` to annotated pods only.

## 3. State and owners

Each row has exactly one writer. This is the core invariant. Anything that needs to write a row it does not own sends a request through the row's owner.

| State | Lives in | Writer | Readers |
|---|---|---|---|
| Desired model (repo, revision, placement, policy) | `ModelCache.spec` (namespaced) | User | Controller |
| Resolved revision, commit, size, the `Resolved` condition | `ModelCache.status` | Controller: the resolver, by server-side apply as `modelwarm-modelcache` | User, webhook, placement |
| Node counts, `readyAt`, and the `Ready`, `CompileCache` and `Images` conditions | `ModelCache.status` | Controller: placement, by server-side apply as `modelwarm-placement` | User |
| File manifest of one commit | `ModelRevision.spec` (cluster, immutable) | Controller, once | Controller, agent |
| Namespaces proven to have origin access | `ModelRevision.status.authorizedNamespaces` | Controller | Controller → copied into NodeCache.spec |
| Revisions a node should hold, who may mount them, which namespaces keep compile caches of them, whether a mount warms them, where to fetch them from (`source`), and the token Secret of a gated one | `NodeCache.spec` | Controller: placement, by server-side apply. It creates the NodeCache, owned by its Node | That node's agent |
| When placement added each revision to a node | `NodeCache` annotations `placed.modelwarm.io/<revision>` | Controller: placement, in the same apply as `NodeCache.spec` | Controller |
| Images a node should pull ahead, and when placement listed each (`images`, with image warming on) | `NodeCache.spec` | Controller: placement, in the same apply as `revisions` | That node's agent; placement, for the taint |
| Requests to capture a pod's compile cache volume, and the compile cache trees the node keeps (`captures`, `compileCaches`) | `NodeCache.spec` | Controller: the compile reconciler, on the leader, by server-side apply as `modelwarm-compile`. It never creates the NodeCache | That node's agent |
| What is actually on disk, in use, and free bytes, the node's GPU models and driver major version, whether each listed compile cache tree is usable, the answer to each capture request, and each listed image's pull | `NodeCache.status` | That node's agent | Controller |
| Bytes and completion markers | Node disk `/var/lib/modelwarm` | Agent | Agent (`Scan()` on start), pods (read-only) |
| A pod's compile cache volume, what it was mounted for, and the tree it started from | Node disk `/var/lib/modelwarm/scratch/<pod UID>/`: `volume.img`, the record `pod`, and `seed`, the tree's name or empty | Agent, at mount; deleted at unmount, and at start for volumes no pod mounts | The pod (its own volume only), agent |
| Compile cache trees | Node disk `/var/lib/modelwarm/compile/cc-<32 hex>/`: `tree/`, `manifest`, and the completion marker `.complete`, written last | Agent: written when it answers a capture request, deleted on any pass that finds no entry or answer naming it | Agent, which copies one into a new volume |
| Ready labels and the warming taint | `Node` labels and taints | Controller: placement. Labels by server-side apply as `modelwarm-placement`; the taint only removed, by a JSON patch that tests the taint list first | Scheduler, Karpenter |
| Where a revision's verified copy is | `ModelRevision.status.mirror` | Controller | Agents |
| Nodes may fetch a revision from its origin, and the Secret holding its token | `ModelRevision.status.origin` (direct mode only) | Controller | Placement |
| Origin token for one mirror Job | Secret `mw-cred-<revision>` in `modelwarm-system`, deleted when the Job ends | Controller | That Job |
| Origin token for nodes (direct mode) | Secret `mw-cred-<revision>` in the node namespace `modelwarm-system-node`, owned by the `ModelRevision`, updated when its source changes, taken from the next authorized cache when its source is missing, deleted when no authorized cache has a token in its Secret | Controller | Agents, by name |
| A warm in progress | Reader pod `mw-warm-<revision>-<node hash>` in `modelwarm-system-node`, on the agent's node, deleted when it finishes | Agent | Agent |
| A pull in progress | Pull reader `mw-image-<reference hash>-<node hash>` in `modelwarm-system-node`, on the agent's node, deleted once the status says `Present` or `Failed`, or when the image leaves the spec | Agent | Agent |
| Revision a pod uses | The pod's `modelwarm.io` volume, and the label `modelwarm.io/revision` for selecting such pods | Webhook, at admission | CSI driver (the volume), cold-start reporter (the label) |
| A pod's compile cache key | The `compileKey` attribute of the pod's compile cache volume | Webhook, at admission, and again when the API server reinvokes it | CSI driver, to pick a tree; controller, which compares it with its own at capture ([0003](decisions/0003-compile-cache.md)) |
| Whether a pod waits for its capture before it is Ready | The readiness gate `modelwarm.io/compile-cache` in the pod's spec, on a pod with a compile cache volume that can be captured | Webhook, at admission, and again when the API server reinvokes it | Kubelet |
| What became of a pod's compile cache volume | The pod's condition `modelwarm.io/compile-cache`, True with the result as its reason, written once through `pods/status`, also on a pod with the volume and no gate | Controller: the compile reconciler, on the leader | Kubelet, which then sets the pod Ready; cold-start reporter |
| The webhook's certificate and its CA | Secret `modelwarm-webhook` in `modelwarm-system`; the CA also as `caBundle` in the MutatingWebhookConfiguration | Controller: any replica, with conflicts detected | Every controller replica, kube-apiserver |
| Cold-start breakdown, with the compile cache result | Pod annotation `modelwarm.io/coldstart`, written once through `pods/status`, then Prometheus metrics. A pod with a compile cache volume is reported once its result is written | Controller: the leader | User, Grafana |

## 4. Module boundaries

```
internal/source         interface Source { Resolve(ctx, Ref, Cred) (Manifest, error)
                                           Open(ctx, File, Range, Cred) (io.ReadCloser, error) }
  └─ hf/                Hugging Face implementation (later: s3/, oci/, peer/)
internal/manifest       type Manifest { Source Ref; Commit string; Files []File; Digest Digest }
                        type File { Path string; Size int64; Digest Digest }   Digest = {Alg, Hex}
internal/store          type Store; Scan() Inventory; Ensure(ctx, Manifest, Source, Cred, Progress) error
                        Path(rev); Lock(rev); Remove(rev, guard) error; Usage() (cap, free)
internal/controller/placement  Plan(src, nodes, caches, revisions, nodeCaches, now) Changes   (pure; no client calls)
internal/coldstart      Build(Pod, []Event, LogLines) Timeline       (pure)
  └─ collect/           reads a pod's events and engine log from the API server, for mwctl and the controller
internal/explain        Explain(Facts) Explanation   (pure: a pod's timeline or status, events and ModelWarm objects in, findings out)
internal/controller/*   thin reconcilers: read informers → call pure function → apply diff
internal/agent/*        nodecache reconciler (calls store.Ensure), csi server (store.Path under store.Lock, then a mount
                        and the warmer's hold; a compile cache volume in scratch/, no store lock), nvidia (parses /proc/driver/nvidia into NodeCache.status.gpu),
                        compile (the trees: Capture(volume), Copy(tree, volume), Prune(keep), under a lock per tree)
internal/webhook        mutate(Pod, ModelCache, compileCache bool) error (pure) behind the admission handler; Certs, its certificate
api/v1alpha1            CRD types only
```

Rules that keep it this way:
- Only `internal/controller/*`, `internal/agent/*`, `internal/coldstart/collect`, and `cmd/*` import client-go. Everything with logic is a pure function over plain types, so the hard parts are unit-tested without envtest.
- `Digest` is a branded type carrying its algorithm. A sha256 can never be compared with a git sha1 by mistake.
- `source.Source` is the only place that knows any origin's HTTP API. Adding S3 in Phase 3 touches nothing outside `internal/source/s3`.

## 5. Key flows

### 5.1 Prefetch

This is the flow with the mirror on (`--mirror-bucket`). In direct mode, the default since [decision 0002](decisions/0002-origin-direct-by-default.md), there is no Job and no mirror. The controller sets `ModelRevision.status.origin` once a namespace is authorized, after copying the token of a gated repo into a Secret. Placement writes `source: Origin` and that Secret's name into the `NodeCache` entry, and the agent reads the files from Hugging Face with ranged GETs. It asks `/resolve/` once per file, and reads the other ranges from the signed CDN address that the Hub redirects to.

```mermaid
sequenceDiagram
  participant U as User
  participant C as Controller
  participant H as HF Hub
  participant J as Mirror Job
  participant M as Regional mirror (S3)
  participant A as Agent (node N)
  U->>C: create ModelCache (team-a)
  C->>H: resolve revision with team-a token
  H-->>C: commit + file list (sha256 / gitsha1)
  C->>C: create ModelRevision (name = hash), add team-a to authorizedNamespaces
  C->>J: start mirror Job (token copied for this Job only)
  J->>H: download each file once
  J->>M: upload, visible only after its digest matches
  C->>C: ModelRevision.status.mirror = s3://bucket/prefix, Mirrored=True
  C->>C: placement.Plan → wave of maxConcurrentNodes
  C->>A: apply NodeCache(N).spec += rev
  A->>M: ranged GETs with the node's cloud identity, chunked, resumable
  A->>A: verify, rename into blobs/, link revision, write .complete
  A->>C: NodeCache(N).status rev=Ready
  C->>C: label node rev.modelwarm.io/<h>=ready, next wave, ModelCache.status
```

With the mirror on, only the mirror Job talks to the origin and only it ever holds a token. Agents read the mirror with the node's own identity (the instance role, or IRSA on EKS), so a token never reaches a node, and a revision placed on 100 nodes is downloaded from the origin once.

### 5.2 Pod admission and mount

1. The user's Deployment pod carries `modelwarm.io/cache: llama-8b`.
2. The webhook (any replica) looks up the cache and its current revision, and checks the namespace is in `authorizedNamespaces`. It then patches in the CSI volume, the mount, the env, the placement selector as `nodeSelector`, the preferred affinity on the ready label, and the `modelwarm.io/revision` label. With the chart's `compileCache.enabled`, the cache's `compileCache: Capture` and its `CompileCache` condition `True`, which placement sets once the revision's `compileNamespaces` list the namespace, it also gives the engine container a writable compile cache volume at `/var/cache/modelwarm`, sets `VLLM_CACHE_ROOT` and `TRITON_CACHE_DIR` into it, and writes the pod key over that container into the volume's `compileKey` attribute ([decision 0003](decisions/0003-compile-cache.md)). It skips a container that sets either variable itself. The webhook has `reinvocationPolicy: IfNeeded`: a webhook that changes the pod after it makes the API server call it again, and it writes the new key.
3. The scheduler places the pod. Warming taints keep it off cold nodes.
4. The kubelet calls `NodePublishVolume`. The agent checks the pod namespace (`podInfoOnMount`) against `NodeCache.spec`, then checks `.complete`, then bind-mounts read-only and records the mount. A refused namespace that the revision's `ModelRevision` authorizes is told that the revision is not placed on the node, when the spec does not name it. Any other refused namespace gets one `PermissionDenied` message, whatever the revision's state.
5. The engine starts from `$(MODELWARM_MODEL_PATH)` with `HF_HUB_OFFLINE=1`.

### 5.3 New node (autoscaling)

Karpenter creates a GPU node with the `modelwarm.io/warming:NoSchedule` startup taint. The agent starts and waits for its `NodeCache`, which placement creates when it picks the node (the agent has no create right). The agent then fetches, and the controller removes the taint once every placed revision is Ready. Pending pods then schedule onto a warm node.

Placement does not know a new node's disk until its agent reports it, so it gives the node every revision that matches it. Once the agent reports, a revision it has not started, with no bytes on disk and no fetch, leaves the spec if it does not fit above the disk reserve. The node keeps the ones that fit in name order, so the taint goes once those are Ready, and the cache of each one that left counts the node in `status.nodes.noRoom` until it has room. A revision with bytes on disk never leaves for room.

The agent DaemonSet tolerates `modelwarm.io/warming`, so it runs on a node that is still warming. A cache targets a node when its revision is resolved and fetchable (mirrored, or with its origin access in place in direct mode), its selector matches the node, and the node holds the revision already or has room for it beyond the disk reserve. Placement adds a revision only to a node whose kubelet is Ready and that is not cordoned, so a node that joins before its kubelet is Ready waits for it, with its taint. The taint goes once every cache targeting the node is Ready there, which includes caches still waiting for their wave to reach the node. A node no cache targets loses the taint at once, and so does a node whose only caches are still resolving or mirroring: the taint holds pods off a node that is about to warm, never off one with nothing to warm. A new node whose agent never reports keeps the taint. After 5 minutes placement stops counting it, so its caches can be `Ready` without it, but each of them counts it in `status.nodes.silent`, and their `Ready` message says how many nodes are not counted.

With image warming on (chart `imageWarm.enabled`, off by default), placement also lists the images of the caches that target the node, in the same apply that adds their revisions, so the kubelet pulls the engine image while the agent fetches the model. The kubelet would otherwise pull it only after it mounted the model, and a pull after the fetch pushes the weights out of the page cache. The agent pulls each image through a pull reader, a pod that mounts the image as an `image` volume and runs nothing from it. The taint then also waits while an image is `Pulling`, or has no status and was listed less than 5 minutes ago. A `Failed` image lets it go, and its retries say `Failed` until one succeeds, so a pull that cannot succeed delays the node by the pull deadline at most, 15 minutes by default.

**What was tested with an autoscaler (24 Dec 2026).** [hack/autoscale/run.sh](../hack/autoscale/run.sh) runs this flow with Karpenter v1.15.3 and its KWOK provider on kind. Karpenter, the scheduler, the webhook and the controller are real. The nodes have no kubelet and no agent, and the script writes each `NodeCache` status in the agent's place. Measured there:

- The webhook's `nodeSelector` makes Karpenter pick the NodePool that sets the label. Karpenter drops the preferred ready label as a soft constraint in the same pass.
- Karpenter swaps its `karpenter.sh/unregistered` taint for the warming taint in one write, so no node was seen without one of them before placement removed the warming taint. No pod was bound to a node before that.
- The pod waits while the node warms. Karpenter makes no second node, and marks the NodeClaim `Initialized` only once the taint is gone. With no controller running the taint stays.
- A node whose fetch fails, or whose agent never reports, keeps the taint. Karpenter does not replace it, delete it, or consolidate it when empty. A run kept one for 16 minutes. Karpenter has no initialization timeout (read). Past the 5 minutes after which placement stops counting a silent node, its cache was `Ready` while the node kept its taint and the pod waited. Such a node now counts in the cache's `status.nodes.silent`, and the `Ready` message says so. A second 16-minute run and the kind e2e check that.
- A node that reports no room for the revision loses the taint, and the pod binds there without the model.
- An empty warm node is consolidated, and its `NodeCache` is deleted with it. With `rollout.maxConcurrentNodes` below the number of new nodes, they warm in waves, each keeping its taint until its turn ends.

Not tested: a real kubelet registering with the taint, the agent fetching on a new node, a GPU, a cloud provider, and Cluster Autoscaler, which the [quickstart](quickstart.md#13-nodes-from-an-autoscaler) covers from its docs and source only.

## 6. Failure modes

| Failure | Effect | Recovery |
|---|---|---|
| Agent crash mid-download | Partial chunks in `tmp/` | Restart, `Scan()`, resume completed chunks only |
| Revision leaves the spec mid-fetch | The fetch is cancelled | Once the fetch returns, the revision and the partial downloads no wanted revision needs are deleted |
| Agent crash with pods mounted | Mounts survive (kernel bind mounts) | `inUse` rebuilt from mountinfo |
| Revision leaves the spec while pods mount it, or while a reader warms it | Files stay, the status keeps the revision with `inUse` | Deleted after the last unmount and the reader's end. New mounts are refused |
| Controller leader loss | Reconciles pause. Webhook keeps serving from the other replica | Lease failover (about 15s) |
| New controller replica starting, as in a rolling upgrade | It is not Ready, so not in the webhook Service, until its informers have synced: a webhook read before then would wait past the admission timeout | `/readyz` checks the cache sync, and answers within 200 ms |
| Controller replica stopping, as in a rolling upgrade | It keeps serving the webhook for 5 s, while the nodes take it out of the webhook Service. Without the delay, 26 of 13,175 pod creations in 16 rollouts on kind failed with `failed calling webhook`, and with it 1 of 13,729 | `preStop` sleep in the chart |
| Both controller replicas down | Annotated pods are rejected (`Fail`). Others are unaffected | PDB, alert on webhook errors |
| Mirror read fails (403, 5xx, missing object) | That revision is `Failed` on the node, with the error as its message | The agent retries with backoff from 10 s up to 5 min. Other revisions keep fetching |
| HF 429 or 5xx, mirror on | The mirror Job fails, nodes wait in `Pending` | A new Job after 10 minutes |
| HF 429 or 5xx, direct mode | That revision is `Failed` on the node, with the error as its message | The agent retries after `Retry-After`, or after a 429 at the end of the quota window in `RateLimit` if that is later, and otherwise with backoff from 10 s up to 5 min. `rollout.maxConcurrentNodes` bounds how many of a cache's nodes read the origin at once: a `Failed` node keeps its slot until some node holds the revision Ready |
| Node `NotReady`, cordoned, or with no running agent | The node gets no new revision, holds no slot in a wave, and leaves the counts of `ModelCache.status.nodes`. A node counts as agentless when its agent has not written any status 5 min after its `NodeCache` was created. A node whose agent has not reported one revision 5 min after placement added it leaves that revision's wave and count, but still gets new revisions. The 5 min for each revision count from when placement added it, so writing the `NodeCache` again for another revision does not bring the node back. A node left out only because its agent has not reported, whose kubelet is Ready and that is not cordoned, counts in `status.nodes.silent` instead, and keeps its warming taint | It keeps what it holds. The rollout goes on to the next nodes, and the cache can be Ready without it, while `status.nodes.silent` and the `Ready` message say how many nodes are not counted. It counts again once it is back. A node whose agent reported the revision before it stopped stays counted, in the phase it last reported |
| Mirror turned on or off | Placement rewrites every entry's `source`. A running fetch whose source changed is cancelled | Revisions nodes hold stay, and Ready ones are not fetched again. New nodes wait until the revision can be read from the new source. With the mirror on, the origin is not read again |
| Agent preempted or evicted | It is the node's CSI plugin, so new pods on the node cannot mount a model, and deleted ones stay `Terminating` until it is back | It runs at `system-node-critical` (`agent.priorityClassName`), so the scheduler preempts other pods for it and the kubelet evicts it last |
| Upgrade that leaves the CRDs older than the binaries, since `helm upgrade` never updates a chart's CRDs | The API server drops the status fields the new agent writes, such as `status.gpu`, and refuses new spec fields such as `compileCache: Capture` | Apply the chart's CRDs before `helm upgrade` ([quickstart](quickstart.md#14-upgrade)). The controller and the agent log each such API server warning once, at ERROR, saying the CRDs are older than the binary |
| Upgrade from a version that kept readers and token copies in `modelwarm-system` | Old readers, owned by old agent pods, and old token copies stay there for a moment | No manual step. The garbage collector deletes the old readers with the agent pods the DaemonSet replaces. The new controller deletes each old token copy when it first reconciles the revision, at start. A new agent that starts a gated fetch before the token is copied into the node namespace fails it and retries with backoff |
| Gated token rotated in direct mode | Nodes read the old copy until the controller updates it | Updated at once when the cache is pointed at another Secret. A Secret changed in place is copied within 10 minutes, on the next resync: nothing watches Secrets, because that needs list on every Secret in the cluster |
| Revision too large to store, with over 400 files or a path over 255 characters | The API server refuses the `ModelRevision`, so the cache stays unbound, `Resolved=False` with reason `Error` and the API server's message | Narrow the files with `include` in a new cache. The bounds keep the largest revision within etcd's 1.5 MiB limit on an object |
| Disk fills: a stale or missing disk report, a `NodeCache` edited by hand, compile cache volumes, or other writers on the disk | The agent keeps a floor of its own, `--disk-floor-percent` of the store's filesystem (chart `agent.diskFloorPercent`, 15% by default). A file takes its space whole when its download starts, since the store preallocates it, so that is where the floor holds: the agent starts a revision's fetch only if the space its unstarted files need fits above the floor, beside what running fetches still need, and the store starts no file that would take the free space below the floor. A fetch that something else crowds out stops when its next file would cross the floor, and the files it is reading stop with it. The revision is `Failed` on the node, with the bytes it needs and the bytes free above the floor. Files started before keep their preallocated space in `tmp/` while the revision stays in the spec. Compile cache volumes are not refused: each is a sparse file that takes disk only as its engine writes, up to `compileCache.volumeBytes`, and refusing one would fail the pod's start over a cache. Where `fallocate` is not supported, a started file takes its space as it is written, so the floor holds only at each file's start | No manual step. The agent checks again every 30 s, and after the backoff of a fetch the store stopped, and starts the fetch once the space is back, resuming the files it started. Placement adds a revision only to a node with room for it beyond `--disk-reserve-percent` of the store's filesystem (chart `placement.diskReservePercent`, 20% by default), so a store that shares the kubelet's filesystem stays clear of the kubelet's eviction thresholds, and the chart keeps the floor below the reserve, so a plan made from the node's own report never meets it. A node keeps what it has started inside the reserve, and a revision it has not started leaves its spec if it does not fit. A node without room for a revision counts in the cache's `status.nodes.noRoom`, which keeps the cache `Ready=False` with `NoRoom`. The space returns when the revision leaves the node. Nothing is evicted to make room ([decision 0005](decisions/0005-rollouts-and-disk-cleanup.md)) |
| Blob corrupted on disk after it was verified | Not detected, and pods read the bad bytes. The agent hashes a blob once, after its download and before it moves it into `blobs/`. After that it trusts the disk: `Scan()` reads only completion markers and file sizes, `Ensure` does nothing for a complete revision, and a fetch keeps a blob already in `blobs/` whose size matches | By hand, on the node: delete the blob, `blobs/<alg>/<first two hex digits>/<hex>`, whose name is its digest, and the `.complete` marker of every revision directory that holds the file. On its next pass, within 30 s, the agent fetches the blob again, verifies it, and links it in place of the bad copy |
| Token revoked, or one wrong 401 or 404 from the origin | Next 24h auth check fails | Namespace removed from `authorizedNamespaces` at once. New mounts are refused and existing ones kept. The files stay on the nodes, and go only if access has not come back 24 hours after the first refusal. A `RateLimited` or `Error` outage before that refusal does not count |
| A cache resolves to a revision already authorized for 128 other namespaces, the most one revision allows | The cache stays unbound, `Resolved=False` with reason `TooManyNamespaces`, so its pods are refused. The controller adds no namespace past the bound, which the API server would refuse. The 128 namespaces keep the revision, on every node | The controller tries again every 10 minutes, and binds the cache once one of those namespaces stops using the revision. The bound keeps the largest `NodeCache`, 64 revisions with 128 namespaces each, within etcd's 1.5 MiB limit on an object |
| Last cache in a namespace deleted, or moved to another revision | The namespace no longer uses the revision | GC removes the namespace from `authorizedNamespaces` at once. New mounts there are refused, though another namespace keeps the revision |
| No controller replica runs while gated pods start | A gated pod whose containers are ready stays not Ready, out of every Service. Its capture request is not written | A controller that comes back opens each gate it finds: past the 30 s after `ContainersReady` at once, with `timeout`; before them with a capture. `compileCache: None` in the namespace keeps new pods from getting the gate |
| Agent down, or slow to answer, on a gated pod's node | The request waits in `NodeCache.spec.captures` | The gate opens 30 s after `ContainersReady` (`compileCache.captureTimeout`), with `timeout`, and the pod starts without a capture. The controller drops the request on its next pass |
| Controller leader change while gates wait | The new leader opens nothing until it holds the lease, about 15 s | It computes the same deadlines, from the `lastTransitionTime` of `ContainersReady`, which the API server holds. A result is written under the pod's `resourceVersion`, so it is written once |
| Controller crash between writing an entry and opening the gate | The entry is listed and the gate still closed | The next pass reads the listed entry and the agent's answer, and opens the gate with `captured`. It drops the request on the pass after |
| A tree goes `Missing`, as after a wiped disk or a new driver major version | The agent reports it in `NodeCache.status.compileCaches` | The controller removes the entry. The next pod of that key starts empty and is captured |
| A node lists 64 compile cache trees, the most a `NodeCache` holds | A new capture of a namespace with no tree on the node is not listed | The pod's result is `refused`, `NodeFull`, and the agent deletes the tree. A namespace that holds trees on the node replaces its oldest, as at its cap of 8, so this needs 8 other namespaces at their cap |
| An image cannot be pulled: a wrong digest, a registry that needs a pull secret, or a registry that is down | The pull reader waits in `ContainerCreating`, and the image is `Pulling`, which keeps the warming taint | The image is `Failed` at the pull deadline (`imageWarm.pullDeadline`, 15 minutes by default), with the reader's waiting reason, and the taint goes. The agent deletes the reader and pulls again after the fetch's backoff, 10 s doubling to 5 minutes. The image stays `Failed` through the retries, which therefore hold no taint, and is `Present` once one succeeds. Pods pull for themselves, as without ModelWarm |
| The kubelet pulls images one at a time (`serializeImagePulls`, its default) | A pull reader whose image waits behind other pulls is `Pulling` while it waits, as the deadline counts from its creation | It may be `Failed` at the deadline with nothing wrong, and is pulled again after the backoff. A deadline that covers the node's pulls in a row avoids it |
| A pod of a pull reader's name that is not this node's reader of the image: made with a stolen agent token, or a hash collision | The reader's create finds it, and the agent's cache never shows it | The agent reads it from the API server, and the start fails with what holds the name: the image is `Failed`, and the agent tries again after the backoff |
| A pull reader stays `Terminating`, as one whose ended container the runtime is slow to clean up | The agent's cache shows it being deleted | Nothing, if its container started: the image is `Present` already. One deleted before that makes the image `Failed` at the pull deadline, as for a reader that waits |
| The cluster has no `image` volumes: the `ImageVolume` feature gate off, or a runtime before containerd 2.1 | The API server refuses the pull reader, or its container never starts | `Failed` at once with the end of the API server's message, or at the pull deadline. Everything else works as without image warming. The chart refuses `imageWarm.enabled` below Kubernetes 1.35, where the gate is off by default |
| Agent restarts during a pull | The pull reader goes on: it has no owner | The new agent finds it by its label and reports it once its container has started, at once if that happened while no agent ran. It keeps `Present` from its own status, so it starts no reader for an image it has. It pulls a `Failed` image again at once, as the backoff was the old agent's, and the image stays `Failed` while it does |
| The kubelet's image garbage collection removes a pulled image | The status still says `Present` | The next pod that needs the image pulls it, as without ModelWarm |
| Agent down while a pull is `Pulling` | The status says `Pulling`, which keeps the taint, as a `Fetching` revision does | The agent reports the pull when it is back. A node whose agent never wrote a status for an image lets the taint go 5 minutes after placement listed it |
| A node lists 8 images, the most a `NodeCache` holds | The images of later caches are not listed there | The cache has `Images=False` with reason `TooManyImages`, and that node pulls the rest only when a pod needs them |

## 7. Observability

Both binaries serve `/metrics` on port 8080 (`--metrics-addr`), over plain HTTP. The chart can add a PodMonitor and a Grafana dashboard (`metrics.podMonitor.enabled`, `metrics.dashboard.enabled`, both off by default).

| Metric | Type | From | Meaning |
|---|---|---|---|
| `modelwarm_coldstart_seconds{namespace,cache}` | histogram | Controller, leader | Pod created to Ready, once per pod |
| `modelwarm_coldstart_phase_seconds{phase,namespace,cache}` | histogram | Controller, leader | The same time by phase. The phases are in [api.md](api.md#how-long-a-pod-took-to-start) |
| `modelwarm_compile_cache_starts_total{namespace,cache,result}` | counter | Controller, leader | Pods with a compile cache volume, by what became of it: `hit`, `stale`, `captured`, `miss`, `refused`, `timeout` or `skipped`. Counted with the cold-start report |
| `modelwarm_cache_nodes{namespace,cache,phase}` | gauge | Controller, every replica | Nodes the cache targets, by `Pending`, `Fetching`, `Ready`, `Failed`. Pending includes nodes waiting for their wave. `NoRoom` is the matching nodes without room for the model, `status.nodes.noRoom`, which the cache does not target. `Silent` is the matching nodes it does not count because their agent has not reported, `status.nodes.silent` |
| `modelwarm_cache_time_to_ready_seconds{namespace,cache}` | gauge | Controller, every replica | Cache created to `status.readyAt`. Absent until then |
| `modelwarm_webhook_requests_total{result}` | counter | Controller, every replica | `allowed`, `denied`, or `error` when a lookup failed |
| `modelwarm_fetch_bytes_total` | counter | Agent | Model bytes read from Hugging Face or the mirror |
| `modelwarm_fetch_duration_seconds{rev}` | gauge | Agent | The last fetch of the revision, in whole seconds. Absent below one |
| `modelwarm_verify_failures_total` | counter | Agent | Fetches that failed because a file did not match its digest |
| `modelwarm_store_free_bytes` | gauge | Agent | Free space of the store's filesystem |
| `modelwarm_mounts{rev}` | gauge | Agent | Pods that mount the revision, the reader warming it included |

- **Replicas.** Only the leader has the cold-start histograms. A leader that loses its lease exits, so its series end and the next leader starts from zero: take `increase` or `rate` per pod, then `sum`. The webhook counter adds up over replicas the same way. The two cache gauges are the same on every replica: take `max`, never `sum`.
- **Once per pod.** The annotation is written first and the histograms after it, so a restart or a failover never counts a pod twice. A controller that dies between the two loses that pod's observation, not its annotation.
- **Rare events.** The leader creates every series of a cache at zero, because `increase` cannot see a series' first value. The compile cache series exist for a cache that says `compileCache: Capture`.
- **Cardinality.** About 250 cold-start series per cache, 7 gauges per cache, and 2 gauges per revision on a node. `fetch_duration` is a gauge because a histogram per revision and node would hold one observation in 18 buckets. Gauges are read from the informer cache at scrape time, and the histograms drop a deleted cache, so nothing outlives its object.
- **No mount phase.** Kubernetes records when a pod was scheduled and when its container started, but not when its volumes were mounted. The time a pod waits for its model is inside `pod-setup`.

## 8. Security

- **Cold-start reporting.** The controller may watch every pod, though its cache holds only those with the label `modelwarm.io/revision`, list events, and patch `pods/status`. It writes the annotation through that subresource because `patch` on `pods` would let it change a container's image. `pods/status` still lets it change any pod's labels, annotations and conditions. To split out the engine's phases it may also `get` `pods/log`, and RBAC cannot narrow that to pods that use a model: whoever takes over the controller could read the log of every pod in the cluster. `coldstart.readLogs: false` in the chart removes that right and the read. Breakdowns then have the Kubernetes phases only, and the engine's whole start is in `ready-wait`. Nothing from a log is stored but durations.
- **Metrics.** They need no credentials. Anyone who can reach the pods can read namespace, cache and revision names from them. Use a NetworkPolicy if that matters.
- **Agent RBAC.** It may get, list, and watch `NodeCache`, get `ModelRevision`, update and patch `nodecaches/status`, and create and patch Events in `default` only, where Events about its `NodeCache` go, since a `NodeCache` has no namespace. RBAC cannot narrow the status rights to one `NodeCache`, so the ValidatingAdmissionPolicy `modelwarm-nodecache-status` admits a status write from the agent only to the `NodeCache` named after the node of the pod its token is bound to (`authentication.kubernetes.io/node-name`). Without it, root on one GPU node could mark a revision Ready on another node, which placement would then label and the webhook send pods to, or keep a revision there by raising its `inUse`. The agent may not create, update, patch, or delete a `NodeCache` itself. Its caches hold only its own `NodeCache` (field selector on its name) and the readers on its own node (label and `spec.nodeName` selectors). It reads the `ModelRevision`s its `NodeCache` names by name, and keeps each once it has what its entry needs, so no agent holds or watches every `ModelRevision` in the cluster. It has no Node access. With the mirror on, it has no Secret access either, and reads the mirror with the node's cloud identity. In direct mode, the default, it may `get` Secrets in the node namespace, to read the token copies its `NodeCache` names. It cannot list or watch them, and it has no access to Secrets in other namespaces. Every agent can then read every copied token, which is the tradeoff [decision 0002](decisions/0002-origin-direct-by-default.md) records. Turn the mirror on to keep tokens off nodes.
- **The node namespace.** The agent runs as root on every GPU node, so root on any of them holds its token. A pod may run as any service account of its namespace and mount any Secret there, so the agent's pod and Secret rights are not in `modelwarm-system`, which holds the controller's service account and the webhook's CA key. They are in a namespace the chart creates for them alone, `<release namespace>-node` (`nodeNamespace` renames it). It holds the readers, the token copies nodes read, and the default service account, which has no rights. Only the privileged Pod Security level admits a hostPath, so the namespace enforces `privileged`, and the ValidatingAdmissionPolicy `modelwarm-readers` limits the pods the agent creates there to readers: on the node of the pod its token is bound to (`authentication.kubernetes.io/node-name`), running the agent image's `warm` subcommand with no command, environment or ports, non-root, no privilege escalation, every capability dropped, no host namespaces, no service account token, and only read-only hostPaths under the store's `revisions/`. A stolen agent token then runs nothing the agent could not run on its own node. The agent may also delete pods there, its finished readers, and the policy `modelwarm-reader-deletes` admits a delete from it only of a pod on that same node, so a stolen token cannot stop another node's readers. With image warming on, the policy also admits a pull reader: exactly one volume, an `image` volume whose reference ends in `@sha256:` and 64 hex digits, mounted once, read-only, at `/image`, one container running the agent image with the arguments `warm --image=/image` and no lifecycle hooks, probes or `workingDir`, an `activeDeadlineSeconds`, no `imagePullSecrets`, and a pod `runAsUser` other than 0, with every other rule above. A stolen token can then make its own node pull any image by digest and mount it into an agent-image container that has no capability, which root on that node can do anyway. The chart renders that wider rule only with `imageWarm.enabled`: CEL that names a field an older API server lacks may not compile, and the policy, which fails closed, would stop the weights readers too. The agent's RBAC is the same either way.
- **Reader pods.** A reader runs the agent image as UID 65532 with every capability dropped, a read-only root filesystem, no service account token, and a read-only hostPath of one revision directory. It tolerates every taint, because it must run wherever a pod mounted the model. It has no memory limit, so its namespace must not set a default one through a LimitRange: a limit would cap how much of the model stays in the page cache. Until it finishes, it counts in its revision's `inUse`, so the agent does not delete the revision under it. It counts from the mount that starts it: the CSI driver tells the warmer of the mount under the revision's lock, which `Remove` takes too, and the warmer holds the revision from then until its start ends without a reader or its cache of readers shows the new one. A removal never finds the revision free between the mount and the reader, even when the pod has unmounted already or the cache trails the API server. A reader has no owner: an owner must be in the same namespace. The agent watches every reader on its node, so it deletes the finished ones when it starts and as each finishes, including those an earlier agent started. A reader whose agent is gone ends at its deadline, and uninstalling the chart deletes the namespace with it.
- **Agent privileges.** The agent container is privileged, runs as UID 0, and has a read-only root filesystem. Privileged is the least Kubernetes allows here: the mount needs `CAP_SYS_ADMIN`, the runtime's default seccomp and AppArmor profiles deny mount calls, and the API server accepts `mountPropagation: Bidirectional` (which carries the mount back to the kubelet) only for privileged containers. UID 0 is needed because the kubelet creates the hostPath dirs root-owned. Its hostPaths are the store, its own plugin dir, and the kubelet's `pods/` dir. The node-driver-registrar sidecar is not privileged: UID 0 with every capability dropped, writing only its socket into `plugins_registry/`. The agent's image is `debian:bookworm-slim`, for `mke2fs`, which formats the compile cache volumes. The mounts and loop devices use syscalls, not a `mount` or `losetup` binary. The compile cache needs no more privilege: a privileged container has `/dev/loop-control` and the loop devices the node had when it started, and the agent makes the device node of a newer one in its own `/dev`, with `CAP_MKNOD`, from `/sys/block`.
- **The mount is read-only on the host too.** The agent clones the revision dir as a detached mount, sets it read-only, nosuid and nodev, and only then attaches it at the kubelet's target path (`open_tree`, `mount_setattr`, `move_mount`, Linux 5.12 or later). A bind followed by a remount would leave the copy that propagates to the host writable, because a remount's flags do not propagate. Inside the pod, the runtime mounts the volume again read-only, because the CSI volume says `readOnly: true`. That second mount does not keep nosuid and nodev. The store holds no setuid files or device nodes.
- **Two access checks.** The webhook checks at admission and the CSI driver checks at mount. The CSI check is the one that matters.
- **Webhook certificate.** The controller issues it itself, so there is no cert-manager to install: a 10-year CA and a one-year certificate, renewed 30 days before it ends by the same CA, so a renewal needs no change at the API server. A new CA comes only when the old one would end before the next certificate, or when the Secret is lost or damaged. The `caBundle` then holds the old CA too for an hour, because each replica reads the Secret once a minute and until then serves a certificate the old CA signed. Both keys are in the Secret `modelwarm-webhook`. Anything that may read Secrets in `modelwarm-system`, or create pods there, could pose as the webhook. The agents can do neither.
- **Read-only for pods.** Model files are mounted read-only. Pods never get write access to the store. The webhook refuses a writable `modelwarm.io` volume unless the compile cache is on and a `ModelCache` of the pod's namespace for the volume's revision says `compileCache: Capture` with `CompileCache=True`, and the CSI driver refuses one unless the namespace is in the revision's `compileNamespaces` on that node.
- **Compile cache volumes.** A writable volume is a filesystem of its own ([0003](decisions/0003-compile-cache.md)): ext4 without a journal in a sparse file, `scratch/<pod UID>/volume.img`, of `compileCache.volumeBytes`, through a loop device. The kernel enforces the size, so a full volume fails writes in that pod alone. The agent builds the mount detached, opens its root to every user, and attaches it nosuid and nodev, as it does a revision. As with a revision, the runtime's bind of it into the pod shows only `rw`: the pod's view does not keep nosuid and nodev, while the host's copy does. No other pod mounts the volume. It binds the loop device with `LOOP_CONFIGURE` and the autoclear flag, so the kernel releases the device at the pod's unmount, and at once if the agent dies before it mounts. The kubelet does not count the volume against the pod's `ephemeral-storage`, so each running pod can hold one cap of the node's disk.
- **Compile cache gate.** The controller asks for a capture only for a pod with the gate, and checks the stored pod again first: it must still pass the webhook's capture conditions, its pod key, computed by the controller from the stored spec, must equal its volume's `compileKey`, no container may have restarted, it must have no ephemeral container, and its namespace must still be opted in on the node. Otherwise it opens the gate at once with `refused`, so a hand-written key or a spec changed after admission is never captured. It writes the result as a condition through `pods/status`, the right the cold-start report already uses, under the pod's `resourceVersion`. Whoever may patch a pod's `pods/status` can open its gate first, which only skips that pod's capture. The gate holds a pod out of its Services for at most the timeout after its containers are ready, unless no controller runs.
- **Compile cache trees.** The agent copies a pod's volume into a tree only when a request in its `NodeCache` names the namespace, service account, revision and pod key the kubelet gave at mount. It copies only `vllm/torch_compile_cache`, `vllm/modelinfos` and `triton`, opens every entry without following a symlink, and refuses the volume on a symlink, a device, a socket, a pipe, a setuid or setgid file, or a file or directory that changes during the copy. A tree goes only into a new volume of a pod with the same key on a node whose GPU models and driver major version give the same name, before the volume is attached. A crash leaves no marked tree with missing files: the marker is written last, after every file is synced, and a tree is renamed away before it is deleted.

## 9. Test environment on AWS with L4 GPUs

> **What was actually built (14 Dec 2026).** The testbed is k3s, not EKS. It lives in the shared `ruslan-playground-vms` cluster (a personal AWS playground account, us-east-1a), which ModelWarm shares with LLMChaos. It has a t3.large server and one **g5.2xlarge (A10G 24 GB)** GPU node, both on-demand. There was no g6 (L4) capacity in us-east-1, us-east-2, or us-west-2 on that day. The A10G has the same VRAM and the same CPU, RAM, and NVMe shape, so the sizing below still holds. The ModelWarm node store is `/mnt/nvme/modelwarm` (412 GB NVMe, wiped on every stop). The Karpenter new-node flow cannot be tested on k3s, so PR6's taint test uses a manually started second node.

### What the L4 limits mean

The L4 has 24 GB of memory. On EC2 it comes as the g6 family.

| Instance | vCPU | RAM | Local NVMe | On-demand, us-east-1 (from memory, check the pricing page) |
|---|---|---|---|---|
| g6.xlarge | 4 | 16 GB | 250 GB | about $0.80/h |
| **g6.2xlarge** (recommended) | 8 | 32 GB | 450 GB | about $0.98/h |
| g6.4xlarge | 16 | 64 GB | 600 GB | about $1.32/h |

- 8B in bf16 is about 16 GB, so it fits with a short context (`--max-model-len 8192`). This is the main benchmark model.
- 70B cannot load on an L4. Large-artifact tests (about 140 GB) measure only fetch, verify, and mount, with no GPU load. The 450 GB NVMe on g6.2xlarge holds that plus the 8B model.
- g6.xlarge's 16 GB of RAM is tight for loading 16 GB of weights through the page cache, so it is not recommended.

### What 1 VM vs 2 VMs proves

| Capability | 1 × g6.2xlarge | 2 × g6.2xlarge |
|---|---|---|
| Phase 0 baseline, all three arms | yes | yes |
| PR4 throughput, crash tests on real NVMe | yes | yes |
| Warm vs cold on one node (clear the cache between runs) | yes | yes |
| Placement picks the warm node over the cold one | no | **yes** |
| Scale 1 → 2 replicas with one warm node (the MVP's headline scenario) | no | **yes** |
| Startup taint and Karpenter new-node flow | partly (scale 0 → 1) | **yes** |
| Phase 3 peer transfer | no | **yes** |

The recommendation is to start with one node and let Karpenter add the second only for PR6, PR8, and PR10 runs. Both scale to zero between sessions, so two nodes cost about what one costs.

### Recommended setup: EKS with Karpenter

- **EKS control plane.** About $0.10/h.
- **One system node.** A t3.large or m7i.large, on-demand, for the controller, Prometheus, Grafana, and Karpenter.
- **Karpenter NodePool `gpu`.** It allows g6.2xlarge only, with a limit of `nvidia.com/gpu: 2`. It uses spot first with an on-demand fallback, consolidates when empty after 10 minutes, and carries the startup taint `modelwarm.io/warming`.
- **EC2NodeClass.** It uses the AL2023 NVIDIA AMI with `instanceStorePolicy: RAID0`, so the local NVMe backs both containerd and `/var/lib/modelwarm`. Placement's disk reserve, 20% by default, keeps models from pushing that shared disk past the kubelet's eviction thresholds. Images then live on that NVMe too (the vLLM image is 10 GB packed and 26 GB unpacked), so the gp3 root volume can stay small.
- **NVIDIA device plugin.** Install the device plugin, or the GPU Operator with the driver disabled, because the AMI already has one.
- **Networking.** Add an S3 gateway VPC endpoint, which is free and keeps streamer traffic off NAT. HF downloads go through NAT, at about $0.045/GB processed (from memory). A 16 GB model fetched 20 times costs about $15. A public subnet for GPU nodes avoids that during development.
- **Supporting resources.** ECR repos `modelwarm/controller` and `modelwarm/agent`. An S3 bucket in the same region holding the 8B weights for the streamer arm. Pod Identity for S3 read.
- **IaC.** Terragrunt, matching your other projects, in a new `infra/` folder or a separate repo.

A cheaper alternative is k3s on 1 or 2 plain g6.2xlarge instances. It has no EKS fee and is simpler, but it cannot test the Karpenter new-node flow. It is fine for Phase 0 and PR4, but not for PR6 or PR10.

### Rough cost (from memory, verify)

| Use | Hours | Cost |
|---|---|---|
| Always on: EKS plus system node | 730 h/month | about $135/month |
| GPU, Phase 0 plus Phase 1 benchmarks | about 60 GPU-hours | about $60 on-demand, about $25 on spot |
| Storage, S3 plus ECR | | under $5/month |

Phase 0 needs only the GPU and can run on a k3s VM. The EKS setup can then go up just before PR6.

### What I need from you

1. **AWS account and profile name**, plus the region. us-east-1 or us-west-2 have the best g6 spot availability.
2. **Service Quotas.** "Running On-Demand G and VT instances" of at least 24 vCPU (2 × 8, plus headroom) and "All G and VT Spot Instance Requests" of at least 16. New accounts often start at 0, so request this first.
3. **A Hugging Face token** with the Llama 3.1 license accepted, given through a secret prompt and not chat. Without it, the gated-model tests use only an ungated equivalent (Qwen2.5-7B-Instruct, also about 15 GB).
4. **Your choice:** EKS with Karpenter (recommended, covers everything) or k3s on VMs (cheaper, Phase 0 and PR4 only).
5. **A monthly spending limit**, which goes into an AWS Budget alert in the IaC.
6. **Where the IaC lives**, in this repo under `infra/` or in a separate repo.
