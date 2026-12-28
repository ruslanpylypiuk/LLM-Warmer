# 2. Life of a model

At the end of this page you can follow a `ModelCache` from `kubectl apply` to `Ready`, name the component that does each step, and say where to look when a cache stalls. The page follows the direct path first, where nodes download from Hugging Face. The mirror comes last, as a variation.

The example is the `qwen` cache in `team-a` from [page 1](01-concepts.md#the-three-objects). It asks for `Qwen/Qwen2.5-7B-Instruct` on every node labelled `nvidia.com/gpu.present=true`.

## The whole path

```mermaid
sequenceDiagram
    participant U as You
    participant A as API server
    participant C as Controller
    participant H as Hugging Face
    participant G as Agent on a node
    U->>A: apply ModelCache qwen
    C->>H: resolve main
    H-->>C: commit and file list
    C->>A: create ModelRevision, authorize team-a
    C->>A: list the revision in the node's NodeCache spec
    G->>H: read every file in ranges
    G->>G: verify each checksum
    G->>A: NodeCache status says Ready
    C->>A: label the node, remove the warming taint
    C->>A: ModelCache status says Ready
```

The controller's arrows belong to three reconcilers: the resolver, the one that sets where nodes fetch from, and placement. None of them calls another. They cooperate only through the objects in the API server.

## Step 1: resolve the branch to a commit

The resolver is the reconciler in [internal/controller/modelcache/reconciler.go](../../internal/controller/modelcache/reconciler.go). It asks the Hugging Face API which commit `main` points to and which files that commit has. It keeps the files that match the `include` patterns. The result is a manifest: each file's path, size and checksum. Large files carry a SHA-256 checksum. Small files carry the SHA-1 that git gives them.

Two details matter here.

- **Access is tested, not assumed.** The Hub answers the listing for a gated repository even when you may not download it. The resolver therefore reads the first byte of the repository's largest file. If the cache names a token in `spec.source.huggingFace.tokenSecretRef`, the resolver reads that one Secret from the cache's own namespace and sends the token only to the Hub's host. The code is in [internal/source/hf/hf.go](../../internal/source/hf/hf.go).
- **The commit is pinned.** The resolver keeps the first commit it resolved. If `main` moves later, the cache stays on its commit. The repository, the revision and the include list of a cache cannot be changed after creation.

## Step 2: create the revision and authorize the namespace

The resolver creates a `ModelRevision` that holds the manifest. Its name is `hf-` followed by 16 hex digits. The digits are a hash of the repository, the commit and the sorted include patterns ([naming.go](../../internal/controller/modelcache/naming.go)). In the baseline run the `qwen` revision was `hf-c30245698e321974`, with 11 files and 15.24 GB. The same three inputs always give the same name, so another cache that asks for the same content finds this revision and shares it.

The resolver then adds `team-a` to the revision's `status.authorizedNamespaces`. This list is the permission to mount. Knowing a revision's name gives nothing. A pod can mount a revision only if its namespace has a `ModelCache` that resolved to it.

Last, the resolver writes the cache's own status: `resolvedRevision`, `commit`, `totalBytes` and the condition `Resolved=True`.

When the Hub refuses, `Resolved` is `False` with the reason `Unauthorized`, `NotFound`, `RateLimited` or `Error`. On `Unauthorized` and `NotFound` the resolver removes the namespace from the list at once, unless another cache in the namespace still holds the revision. It checks each cache again every 24 hours, and every 10 minutes while access is refused. A second reconciler in the same package, [gc.go](../../internal/controller/modelcache/gc.go), deletes a revision that no cache has referenced for one hour.

## Step 3: say where the nodes fetch from

A revision is not placed until the nodes have somewhere to fetch it from. In the default direct mode, the reconciler in [internal/controller/mirror](../../internal/controller/mirror/decide.go) sets `status.origin` on the revision once a namespace is authorized. The package also handles the mirror, which explains its name.

If the cache uses a token, this reconciler copies it into a Secret named `mw-cred-<revision>` in the node namespace, and records that name in `status.origin`. The node namespace is a second namespace that the chart creates next to the release namespace. Agents may read Secrets there and nowhere else, so they never read a Secret in `team-a`. The reconciler compares the copy with the source every 10 minutes.

## Step 4: place the revision on nodes

Placement is one function, `Plan`, in [internal/controller/placement/plan.go](../../internal/controller/placement/plan.go). It takes every node, cache, revision and `NodeCache`, and returns the changes to make. For `qwen` it works as follows.

1. It selects the nodes that match the cache's `nodeSelector`, whose kubelet is Ready, and that are not cordoned.
2. It drops the nodes without room, and counts them in the cache's `status.nodes.noRoom`. Room is the free space the node will have once every revision already listed for it has finished fetching, minus a reserve of 20% of the disk. A node that has not reported its free space yet counts as having room. Once it reports, a revision it was given but has not started leaves it again if it does not fit, the first by name kept. A node holds at most 64 revisions.
3. It gives the revision to at most `rollout.maxConcurrentNodes` nodes at a time. The default is 4. The next nodes follow in name order as earlier ones become Ready. This is a placement wave.

Placement writes its decision into each chosen node's `NodeCache`, as one entry in `spec.revisions`. The entry carries the revision name, the authorized namespaces, whether to warm on mount, the source, and the name of the token Secret if there is one. If the node has no `NodeCache` yet, placement creates it.

A node that fails keeps its place in the wave until some node has made the revision Ready. After that, a failing node no longer holds the others back.

## Step 5: fetch and verify on the node

Each agent watches only the `NodeCache` named after its node. Its reconciler, in [internal/agent/nodecache](../../internal/agent/nodecache/decide.go), sees the new entry, reads the `ModelRevision` for the manifest, and starts a fetch.

The fetch reads every file from the Hub in byte ranges, several ranges at a time. It asks the Hub's `/resolve/` once per file, which counts against the Hub's request quota, and reads the other ranges from the signed CDN address that the Hub redirects to. When a file is complete, the agent hashes it once and compares the result with the checksum in the manifest. A file that does not match is deleted and never becomes visible. When every file has passed, the agent writes a completion marker. [Page 4](04-node-store.md) explains the disk format and why a crash at any point is safe.

While it fetches, the agent writes progress to `NodeCache.status` every 5 seconds: the phase `Fetching` and the bytes so far. At the end it writes the phase `Ready` and the seconds the fetch took. In the baseline a node fetched the 15.24 GB from Hugging Face in 143 s.

A failed fetch is retried after 10 seconds. The wait doubles up to 5 minutes, or follows the `Retry-After` header when the Hub sends one. After a 429 it also lasts until the quota window that the `RateLimit` header gives has ended. The files that already passed stay on disk, so a retry continues where the fetch stopped.

## Step 6: label the node and report Ready

Placement sees the `Ready` phase in the node's status and does three things.

- It labels the node `rev.modelwarm.io/hf-c30245698e321974=ready`. The webhook uses this label to steer pods to nodes that hold the model. A node carries at most 16 of these labels.
- It removes the warming taint, if the node has it and every cache that targets the node is Ready there.
- It writes the cache's status: the node counts `desired`, `ready`, `fetching`, `failed` and, when above 0, `noRoom` and `silent`, the condition `Ready`, and `readyAt`. While nodes fetch, the condition is `False` with the reason `Warming`. Once they are Ready, it stays `False` with `NoRoom` while some matching node has no room for the revision.

The warming taint is `modelwarm.io/warming:NoSchedule`. The controller never adds it. Your node provisioner adds it when a node joins, for example through Karpenter's `startupTaints`. It keeps pods off the node until the models are there. In the two-node measurement, a new node kept the taint for the 140.9 s of its fetch. The second replica was scheduled one second after the taint was removed and was Ready 99 s later. In a run where the node lost the taint before the cache targeted it, the replica landed on the node while it was still fetching and took 548 s. [The baseline](../baseline.md#two-gpu-nodes-20-dec) has both timelines.

## The mirror variation

Direct mode makes every node download from the Hub. With `mirror.bucket` set in the chart, the controller copies each revision once into an S3 bucket, and the nodes read the bucket. [Decision 0002](../decisions/0002-origin-direct-by-default.md) explains why direct is the default. The path changes in three places.

- **Step 3.** The mirror reconciler starts one Job named `mw-mirror-<revision>`. The Job runs the `controller mirror` subcommand ([cmd/controller/mirror.go](../../cmd/controller/mirror.go)). It uploads each distinct file once and makes an object visible only after its checksum matched. When the Job succeeds, the reconciler sets `status.mirror` and the condition `Mirrored=True`. A failed Job is retried after 10 minutes.
- **Step 4.** Placement waits for `status.mirror` instead of `status.origin`. The cache stays `Ready=False` with the reason `Pending` until then. The `NodeCache` entry says `source: Mirror`.
- **Step 5.** The agent reads the bucket with the node's own cloud identity. The token is used only by the Job, and the agents get no right to read Secrets. The agent still verifies every checksum against the manifest.

Turning the mirror on or off deletes nothing from the nodes.

## Where to look when a cache stalls

| Symptom | Look at |
|---|---|
| `Resolved` is `False` | The condition's reason and message on the `ModelCache` |
| `Ready` is `False` with `Pending` | The `ModelRevision`: is the namespace authorized, is `origin` or `mirror` set |
| `Ready` is `False` with `NoNodes` | Node labels against the selector, the nodes' kubelet and cordon, and whether their agent runs |
| `nodes.silent` is above 0 | The agent pod on each matching node whose `NodeCache` has no status, or lacks the revision, then the agent's log |
| `Ready` is `False` with `NoRoom` | `freeBytes` and `capacityBytes` in the `NodeCache` of each matching node whose spec lacks the revision, against the disk reserve |
| `Ready` is `False` with `Warming` for long | `status.revisions[].message` in the node's `NodeCache`, then the agent's log |

[Architecture, section 6](../ARCHITECTURE.md#6-failure-modes) is the full failure table.

Next: [3. Life of a pod](03-life-of-a-pod.md) follows a pod that asks for this model.
