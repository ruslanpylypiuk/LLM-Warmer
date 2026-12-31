# API reference: modelwarm.io/v1alpha1

Three objects. Each section of each object has one writer. The Go types are in `api/v1alpha1`, and the CRDs generated from them are in `charts/modelwarm/crds`. Run `make generate manifests` after changing a type, and `make crdcheck` to test the CRDs against a cluster.

## ModelCache

Namespaced. A tenant's request to keep one model warm on a set of nodes. The user writes `spec` and the controller writes `status`. Short name `mc`.

### spec

| Field | Type | Default | Meaning |
|---|---|---|---|
| `source` | object, required | | Where the model comes from. Exactly one member must be set. Today the only member is `huggingFace`. |
| `source.huggingFace.repo` | string, required, immutable | | The repo id, `owner/name`. |
| `source.huggingFace.revision` | string, immutable | `main` | A branch, tag, or commit. |
| `source.huggingFace.include` | []string, at most 64, immutable | all files | Glob patterns of repo paths to fetch. A pattern may not contain a line break. |
| `source.huggingFace.tokenSecretRef` | `{name, key}` | | A Secret in the same namespace that holds a Hugging Face token. It may change, to rotate the token. The controller resolves with it, and copies it for the mirror Job or, without the mirror, for the nodes (see [`status.origin`](#status-1)). |
| `revisionPolicy` | `Pin` | `Pin` | `Pin` resolves the revision to a commit once and keeps it. The API server rejects a change to `repo`, `revision` or `include` on a live cache, since the pinned commit belongs to them ([Changing the source](#changing-the-source)). |
| `placement.nodeSelector` | map, required | | Node labels that pick the nodes to hold the model. An empty map picks every node. A node without room for the revision is skipped and counted in `status.nodes.noRoom` (see [Placement](#placement)). |
| `strategy` | `Prefetch` | `Prefetch` | Files are fetched before any pod asks for them. |
| `rollout.maxConcurrentNodes` | int32, at least 1 | 4 | How many of the cache's nodes may be making progress on its revision at once. The next nodes, in name order, are added as earlier ones stop: see [Waves](#placement) for when a node holds its slot. Without the mirror, each of these nodes downloads from Hugging Face, so this is also what keeps the cache under the Hub's rate limits. The limit holds with the mirror too, where it can be as high as the number of nodes: see [How many nodes fetch at once](quickstart.md#how-many-nodes-fetch-at-once). |
| `integrity.verify` | `Checksum` | `Checksum` | Every fetched file is checked against its manifest digest. |
| `warm` | `None` or `OnMount` | `OnMount` | `OnMount` reads the files into node RAM when a pod mounts the model (see [Warm-on-mount](#warm-on-mount)). `None` leaves them on disk only. Caches that share a revision on a node share its RAM, so the node warms it if any of them asks. |
| `compileCache` | `None` or `Capture` | `None` | `Capture` opts the namespace in to the [compile cache](#compile-cache) for the cache's revision. The namespace stays in while any of its caches of the revision says `Capture`. Once none does, its trees of that revision leave every node. At most 8 namespaces keep compile caches of one revision, the bound of `NodeCache.spec.revisions[].compileNamespaces`. Past 8, the namespaces nodes already list keep their places. The rest follow by the creation of their oldest such cache, then by name. A cache that is left out gets `CompileCache=False`, and its pods get no compile cache volume. |
| `images` | set of at most 2 image references | | The container images of the cache's pods, which each node that holds the model pulls while it fetches the model, so that a new node has them before a pod needs them. Only while the operator has [image warming](#image-warming) on. Each must be pinned by digest: a name, an optional `:tag`, then `@sha256:` and 64 lowercase hex digits, at most 255 characters in all. For example `docker.io/vllm/vllm-openai@sha256:<64 hex>`, `vllm/vllm-openai:v0.11.0@sha256:<64 hex>`, or `registry.example.com:5000/ml/vllm-openai@sha256:<64 hex>`. It may change, to follow the workload's image. |

### Changing the source

`repo`, `revision` and `include` cannot change once the cache exists. A patch of the revision is refused with:

```
The ModelCache "qwen-a8b602d" is invalid: spec.source.huggingFace.revision: Invalid value: "7ae557604adf67be50417f59c2c2f167def9a775": revision is immutable
```

A change of `repo` ends in `repo is immutable`. A change of `include`, as adding or removing it, gets `spec.source.huggingFace: Invalid value: include is immutable`. A new version of a model is a new cache, and the workload moves to it with its own rolling update: [Move to a new model version](quickstart.md#8-move-to-a-new-model-version). Do not delete a cache and create it again under the same name with another source, as a GitOps tool does when told to force a change: pods of one ReplicaSet then mix two revisions.

### status

| Field | Meaning |
|---|---|
| `observedGeneration` | The spec generation this status describes. |
| `resolvedRevision` | The name of the `ModelRevision` the cache uses. |
| `commit` | The source commit the revision was resolved to. |
| `totalBytes` | The size of all files in the revision. |
| `nodes.desired` | The nodes the cache targets that can take the revision: its selector matches them, they hold the revision already or have room for it, their kubelet is `Ready`, they are not cordoned, and their agent reports (see [Which nodes](#placement)). A node that stops being one of these leaves every count, and keeps the revision. |
| `nodes.ready`, `.fetching`, `.failed` | Of the counted nodes whose `NodeCache.spec` lists the revision, how many report that phase. |
| `nodes.noRoom` | The nodes the selector matches that could take a revision but cannot take this one: they do not hold it, and their agent reports less room for it than it needs above the disk reserve, or they already list 64 revisions (see [Which nodes](#placement)). They are not in `desired`. Left out at 0. A pod of the cache can still land on such a node, where it waits in `ContainerCreating`, with an event that says the revision is not placed on the node, until the node has room. |
| `nodes.silent` | The nodes the cache would count but for their agent: the selector matches them, their kubelet is `Ready`, they are not cordoned, and their agent wrote no status within 5 minutes of their `NodeCache`'s creation, or has not reported this revision within 5 minutes of its placement there (see [Nodes that cannot take a revision](#placement)). They are not in `desired`. Left out at 0. Unlike `noRoom`, they do not keep the cache from `Ready`, so one dead agent cannot hold a cache back for good. Such a node keeps its warming taint, if it has one. |
| `readyAt` | When `Ready` first turned `True`: every counted node held the model and no matching node lacked room for it. It stays when `Ready` later turns `False`, as when a node joins. |
| `conditions` | Standard conditions, keyed by `type`. |

Two parts of the controller write this status, each by server-side apply of only its own fields, so neither overwrites the other. The resolver (field manager `modelwarm-modelcache`) owns `observedGeneration`, `resolvedRevision`, `commit`, `totalBytes`, and the `Resolved` condition. Placement (`modelwarm-placement`) owns `nodes`, `readyAt`, and the `Ready`, `CompileCache` and `Images` conditions.

Conditions:

| Type | Meaning |
|---|---|
| `Resolved` | `True` (`Resolved`) once the source resolved to a commit with this namespace's own token. `False` with `Unauthorized`, `NotFound`, `RateLimited`, `TooManyNamespaces` or `Error` otherwise. `TooManyNamespaces` means the revision is already authorized for 128 other namespaces, the most one revision allows: the cache stays without `resolvedRevision`, so its pods are refused, and the controller tries again every 10 minutes, until one of those namespaces stops using the revision. `Error` covers a `ModelRevision` the API server refused to create too, such as one with more files than `spec.files` allows, with the API server's message. On `Unauthorized` and `NotFound` the namespace leaves the revision's `authorizedNamespaces` at once, so new pods and mounts are refused, but the cache keeps `resolvedRevision`, and the nodes keep the files, until the origin has refused for 24 hours. The 24 hours start when the reason turns `Unauthorized` or `NotFound` from any reason but those two, so time spent `False` with another reason before the refusal does not count. `RateLimited` and `Error` keep `resolvedRevision` for good, so a rate limit never pulls a model off its nodes. When the origin asks one resolve to wait, with `Retry-After` or a `RateLimit` window, every cache with the same token waits as long before it asks the origin again, and says `RateLimited` meanwhile. The caches without a token count as one. |
| `Ready` | `True` (`Ready`) when `nodes.ready == nodes.desired > 0` and `nodes.noRoom` is 0. `False` with `Warming` while some counted node is not Ready (a `Failed` one included), `NoRoom` when every counted node is Ready, or none is counted, while some matching node has no room for the revision, `NoNodes` when no node matches that could take a revision, and `Pending` until the cache has a resolved revision that nodes can fetch: one that is mirrored when the controller mirrors, otherwise one whose `status.origin` is set (see [Placement](#placement)). `nodes.silent` changes neither the status nor the reason. While it is above 0, the message ends with how many matching nodes are not counted because their agent has not reported, as in `1 of 1 nodes ready, 0 fetching, 0 failed; 1 matching node is not counted, as its agent has not reported within 5m0s`. |
| `CompileCache` | Only on a cache that says `compileCache: Capture` and has a resolved revision that authorizes its namespace. `True` (`Enabled`) when the namespace is in the revision's `compileNamespaces`. `False` (`TooManyNamespaces`) when 8 other namespaces fill it, until one of them opts out. The webhook adds the compile cache volume only while the condition is `True`, so a pod admitted while it is `False`, or before placement first writes it, starts without one. Placement writes it with `Ready`. |
| `Images` | Only on a cache that lists `images`. `True` (`Enabled`) when every node the cache targets lists its images. `False` with `Disabled` while the operator has [image warming](#image-warming) off, and with `TooManyImages` when a node the cache targets already lists 8 images, with those of earlier caches first: that node lists what fits of this cache's images and pulls the rest only when a pod needs them. It says whether each image is listed, not whether a node has pulled it: that is in `NodeCache.status.images`. Placement writes it with `Ready`. |

`kubectl get mc` shows Revision, Desired, Ready, and Age.

## ModelRevision

Cluster-scoped. One immutable model artifact: a source commit and its file list. The controller creates it once and owns its status. Short name `mrev`.

The name must be a DNS-1123 label (at most 63 characters of `a-z`, `0-9`, and `-`), because it also names a directory in each node store. The whole `spec` is immutable. The API server rejects any update that changes it.

### spec

| Field | Type | Meaning |
|---|---|---|
| `source.huggingFace.repo` | string, required | The repo id, `owner/name`. |
| `source.huggingFace.commit` | string, required | The full 40-character commit hash. |
| `files[]` | list, at most 400, keyed by `path` | The manifest. With `path` at most 255 characters, the largest revision fits in etcd's 1.5 MiB limit on an object. A repo with more files needs `include` on its `ModelCache`. |
| `files[].path` | string, at most 255 characters | Slash-separated, relative to the revision root. |
| `files[].size` | int64, at least 0 | The size in bytes. |
| `files[].digest` | string, required | `sha256:<64 hex>` for LFS files, `gitsha1:<40 hex>` (the git blob id) for the rest. |
| `manifestDigest` | string, required | `sha256:<64 hex>` over the canonical file list. |

The API server checks the shape of each field. It does not check that `manifestDigest` matches `files`, that paths are clean, or that paths are unique as directories. Go code reads a revision through `ModelRevisionSpec.Manifest()`, which runs all of those checks and fails when the digest does not match.

### status

| Field | Meaning |
|---|---|
| `authorizedNamespaces` | A set of at most 128 namespaces that proved origin access with their own token. Only these may use the revision. A cache in one more namespace waits, with `Resolved=False` and reason `TooManyNamespaces`. A namespace stays in it only while some `ModelCache` there, not being deleted, names the revision in `status.resolvedRevision`. Once none does, because the caches were deleted or moved to another revision, the revision's garbage collector removes it. |
| `mirror.uri`, `mirror.verifiedAt` | The in-region copy that agents fetch from, `s3://<bucket>/<prefix>`, and when the mirror Job that verified it finished. |
| `origin.credentialsSecret` | Set only when the controller does not mirror. `origin` appears once nodes may fetch the revision from its origin, and names the Secret in the node namespace that holds the token for a gated repo. It is empty for a public repo. It goes away while caches name a token but none of those Secrets holds it, so placement waits. |
| `conditions` | Standard conditions, keyed by `type`. |

Conditions:

| Type | Meaning |
|---|---|
| `Mirrored` | `Unknown` (reason `Mirroring`) while a mirror Job runs, `True` (`Mirrored`) once every file is in the mirror, `False` (`Failed`) after a Job failed. A failed Job is kept for 10 minutes for its logs, then replaced. |

The controller sets `mirror` only when it runs with `--mirror-bucket`. It starts a mirror Job once some namespace is in `authorizedNamespaces`. The Job copies each file to `<prefix>/blobs/<alg>/<hex>` in the bucket, for example `modelwarm/blobs/sha256/88c1…`. Two revisions that share a file share its object. The Job hashes each file as it uploads it and only commits the object if the digest matches, so an object that exists holds verified bytes. For a gated repo, the Job reads a token copied from a `ModelCache` in an authorized namespace into a Secret in the controller's namespace, and that copy is deleted when the Job ends. The token is taken as for the nodes, below, and while caches name a token but none can be read, no Job starts.

Without `--mirror-bucket`, nodes fetch from the origin ([decision 0002](decisions/0002-origin-direct-by-default.md)), and the controller sets `origin` instead, once some namespace is in `authorizedNamespaces`. For a gated repo, it first copies the token of one `ModelCache` in an authorized namespace into the Secret `mw-cred-<revision>`, key `token`, in the node namespace (`--node-namespace`, the chart's `<release namespace>-node`), owned by the revision. Agents may read Secrets there, and nowhere else. A copy in the namespace its mode does not use, left by a mode switch or by a version that kept the nodes' copies in its own namespace, is deleted in the controller's first pass over the revision after it starts. A mode switch restarts the controller, and it writes no copy there while it runs. It compares the copy with its source each time it reconciles the revision, and updates it when the token changed. It reconciles the revision at least every 10 minutes while nodes use a token copy, and at once when a cache of the repo that names a token is created or deleted, changes its spec, resolves to another revision, or is refused by the origin or let in again. The token comes from a cache whose last resolve the origin did not refuse and that is not being deleted, preferring one resolved to the revision, then by namespace and name. When that cache's Secret, or its key, is missing, the next cache's token is copied. The copy is deleted when no authorized cache names a token, when the revision is mirrored, and with the revision. It is also deleted, and `origin` cleared, while caches name a token but none of those Secrets holds it: the controller logs that and retries.

## NodeCache

Cluster-scoped, named after its node. The controller writes `spec`: placement (field manager `modelwarm-placement`) the revisions the node should hold, and the compile reconciler (`modelwarm-compile`) `captures` and `compileCaches`. Only that node's agent writes `status`. Short name `nc`.

Placement creates a node's NodeCache when it first places a revision there, with an ownerReference to the Node, so the NodeCache goes when the node does. Once nothing is placed on the node it keeps the NodeCache with an empty list, so the agent deletes the files.

Placement also keeps one annotation per revision in the spec, `placed.modelwarm.io/<revision>`: when it added the revision, in RFC 3339. It applies the annotations with the revisions, so an annotation goes when its revision does. A revision listed without one, as by a version before the annotations, gets the time of the first plan that reads it.

### spec

| Field | Type | Meaning |
|---|---|---|
| `revisions[]` | list, at most 64, keyed by `name` | The revisions this node should hold. |
| `revisions[].name` | DNS-1123 label, required | A `ModelRevision` name. |
| `revisions[].authorizedNamespaces` | set of at most 128 namespace names | The namespaces whose pods may mount the revision: the revision's `status.authorizedNamespaces`. The CSI driver checks it at mount time. With 64 revisions, the bound keeps the largest NodeCache within etcd's 1.5 MiB limit on an object. |
| `revisions[].warm` | `None` or `OnMount`, default `OnMount` | `OnMount` when any `ModelCache` that placed the revision on this node has `warm: OnMount`. The agent reads it on every mount. |
| `revisions[].source` | `Origin` or `Mirror`, default `Origin` | Where the agent fetches the revision. Placement writes `Mirror` when the controller runs with `--mirror-bucket`, and `Origin` otherwise. A `Mirror` entry is never read from the origin: until the revision is mirrored it waits as `Pending`. When an entry's source changes, a running fetch of it is cancelled, and the next fetch reads the rest from the new source. |
| `revisions[].credentialsSecret` | Secret name | For an `Origin` entry of a gated repo, the Secret in the node namespace (the agent's `--namespace`) that holds the token, key `token`: the revision's `status.origin.credentialsSecret`. The agent reads it each time it starts a fetch. Empty for a public repo and for `Mirror` entries. |
| `revisions[].compileNamespaces` | set of at most 8 namespace names, each also in `authorizedNamespaces` | The namespaces whose `ModelCache` of this revision says `compileCache: Capture`, chosen as [`compileCache`](#spec) says when more opt in. Only their pods may mount a writable compile cache volume for the revision on this node. Placement writes it. |
| `captures[]` | list, at most 16, keyed by `podUID` | One request per pod that waits at its compile cache readiness gate on this node: store the pod's volume as a tree. A request never changes. |
| `captures[].podUID` | lowercase UUID, required | The pod whose volume to store. |
| `captures[].namespace`, `.serviceAccount`, `.revision`, `.podKey` | required | The pod's key, as the controller read it from the stored pod: its namespace, its service account, the `ModelRevision` its model volume names, and `sha256:<64 hex>` over its engine container's spec. The agent refuses the request unless these are what the kubelet gave it when it mounted the volume. |
| `compileCaches[]` | list, at most 64, keyed by `name` | The entries: the trees this node may copy into a pod's volume. At most 8 per namespace, and at most one per namespace, service account, revision and pod key. An entry never changes. A new capture is a new entry. |
| `compileCaches[].name` | `cc-<32 hex>`, required | The tree's name, a hash of its key, the node's GPU models and driver major version, and its manifest digest. |
| `compileCaches[].namespace`, `.serviceAccount`, `.revision`, `.podKey` | required | The key of the pod it was captured from, as in `captures[]`. The agent copies the tree only into a pod with the same key on a node whose GPU models and driver give the same name. |
| `compileCaches[].manifestDigest` | `sha256:<64 hex>`, required | The digest of the tree's canonical file list. |
| `compileCaches[].files`, `.bytes` | 1 to 4096 files, at least 1 byte, required | The tree's size. |
| `compileCaches[].capturedFrom` | `{pod, at}`, required | The pod the tree was captured from, in the entry's namespace, and when the entry was listed. A ninth tree of a namespace, or a new tree on a node that lists 64, replaces the namespace's entry with the oldest `at`. |
| `images[]` | list, at most 8, keyed by `ref` | The container images the agent pulls ahead: those of the caches that target the node, the earliest cache first, each once, up to 8. Placement writes it only with [image warming](#image-warming) on, and removes it when the operator turns it off. |
| `images[].ref` | image reference, required | Pinned by digest, as in `ModelCache.spec.images`. |
| `images[].placedAt` | time, required | When placement listed the image on this node. It stays while the image stays listed. Placement keeps the node's warming taint for an image the agent has not reported until 5 minutes after it. |

### status

The agent writes status at most once every 5 seconds while any fetch runs. Otherwise it writes on every change, and reads free space and `residentBytes` every 30 seconds. A small change of only those two, under 1% of the disk or the revision and under 1 GiB, is written once 10 minutes have passed since the last write. The agent does not create its `NodeCache`. Until the object exists, the agent leaves the disk alone.

| Field | Meaning |
|---|---|
| `capacityBytes`, `freeBytes` | The size and free space of the store's filesystem. `freeBytes` can be up to 1% of the disk, and at most 1 GiB, out of date for 10 minutes. |
| `reservedBytes` | Space that partial downloads hold beyond their fetched chunks. The agent preallocates each file when it starts fetching it, so `freeBytes` already excludes this space. |
| `io.diskReadBps` | Sustained read throughput of the store's disk, in bytes per second. After it starts, the agent reads a 1 GiB probe file in the store root (`.probe`, written once and kept) with `O_DIRECT`, as 4 sequential streams of 1 MiB reads, and starts no fetch meanwhile. It re-reads the file for 8 seconds and reports the last pass, because some disks read faster for a short while after being idle. A restart keeps the number already here and skips the probe, unless the store root has no `.probe`, as on a new disk. The agent removes a partial `.probe` and writes none while the filesystem has less than 2 GiB free, so the probe never fills the disk. Absent on systems without `O_DIRECT`, and after a start that found less than 2 GiB free. |
| `io.mirrorReadBps` | Read throughput from the mirror, in bytes per second. The agent reads up to 512 MiB of the largest file of any mirrored revision in its spec, as `--workers` concurrent ranged reads. It does this once per start, before its first fetch. Absent when no `Mirror` entry's revision is mirrored, as in direct mode. |
| `io.measuredAt` | When the last of the two was measured. |
| `revisions[]` | One entry per `spec.revisions[]`, in spec order. A revision that leaves the spec loses its entry, and its files are deleted, unless a pod still mounts it. Then it keeps an entry after the spec's, with `inUse` and the message `not in spec; kept until no pod mounts it`, and its files are deleted after the last pod unmounts it. No new pod can mount it. |
| `revisions[].phase` | `Pending`: the `ModelRevision` does not exist, or the entry's source is `Mirror` and the revision is not mirrored yet (see `message`). The agent checks again at least every 30 seconds. `Fetching`: the agent is reading from the mirror or the origin, as the entry's `source` says. `Ready`: every file is on disk and verified. `Failed`: the last attempt failed. The agent retries after the delay the origin asked for, and otherwise after 10 s, doubling up to 5 minutes. The delay is in `Retry-After`, or after a 429 in Hugging Face's `RateLimit`, whichever is longer. A `ModelRevision` whose manifest is invalid fails and is never fetched. A revision is also `Failed`, with a message that starts `waiting for disk space`, while the files it has not started would take the store's free space below the agent's floor, `--disk-floor-percent` of `capacityBytes` (chart `agent.diskFloorPercent`, 15% by default), beside what running fetches still need. Its fetch does not start, and starts on its own once a pass, at least every 30 seconds, finds the room. A running fetch that something else crowds out stops before its next file, with a message that starts `store: below the disk floor`, and retries after its backoff. |
| `revisions[].bytes` | How much of the revision is on disk, including fetched chunks of files not yet verified. |
| `revisions[].residentBytes` | For a `Ready` revision, how much of it is in the node's page cache, counted page by page with `mincore`. Read every 30 seconds, and as soon as a warm finishes. A small change can take 10 minutes to show, as above. |
| `revisions[].verifiedAt` | When the store marked the revision complete, after verifying every file. |
| `revisions[].fetchSeconds` | How long the last fetch took. After an agent restart, this covers only the resumed part. |
| `revisions[].inUse` | How many pods mount the revision, counting the reader that warms it, from the mount that starts it until it ends. The agent reads the mounts from the node's mount table and the readers from its watch on them, on every pass, so it survives an agent restart. |
| `revisions[].message` | A human-readable reason for `Pending` and `Failed`. |
| `gpu` | The node's part of a compile cache's key. The agent reads it from `/proc/driver/nvidia` on every pass, so a driver reloaded under a running agent shows within 30 seconds. Absent on a node without an NVIDIA driver, and on one whose files do not read or break the bounds below. The agent then logs why, and writes the rest of the status. |
| `gpu.models` | The sorted set of the node's GPU model names, at most 8 of 96 printable ASCII characters, from the `Model` line of each `/proc/driver/nvidia/gpus/*/information`. A node with eight A10Gs reports one model. MIG instances are not listed there, so a node in MIG mode reports the model of its physical GPUs. |
| `gpu.driverMajor` | The NVIDIA driver's major version, from the `NVRM version` line of `/proc/driver/nvidia/version`: `570` for driver 570.86.15. No leading zero. |
| `compileCaches[]` | One entry per `spec.compileCaches[]`, keyed by `name`. |
| `compileCaches[].phase` | `Ready`: the tree is on disk with its completion marker and the entry's manifest digest, and its name is the one this node computes for it. `Missing` otherwise, as after a wiped disk or a new driver major version. While `/proc/driver/nvidia` does not read, the agent keeps each entry's last phase. |
| `compileCaches[].bytes` | The size of a `Ready` tree's files. |
| `captures[]` | The answer to each `spec.captures[]` request, keyed by `podUID`. An answer never changes. |
| `captures[].phase` | `Done`: the agent stored the tree, or checked the volume of a pod that started from one. `Refused`: the request or the volume broke a capture rule. `Failed`: an error on the node, such as a GPU that does not read or a seed tree that is gone. |
| `captures[].seed` | The tree the agent copied into the pod's volume at mount. Absent when the pod started empty. |
| `captures[].newFiles` | For `Done`: the non-empty files, other than `*.lock`, in the volume's captured subtrees that the seed did not hold. Every file for a pod that started empty. For a seeded pod, none is a hit and any is stale. |
| `captures[].name`, `.manifestDigest`, `.files`, `.bytes` | Set together, exactly when the answer is `Done` for a pod that started empty: the tree the agent stored. |
| `captures[].message` | Why a `Refused` or `Failed` capture was not done, at most 256 characters. Set exactly on those answers. |
| `images[]` | One entry per `spec.images[]`, keyed by `ref`: the agent's pull of that image, through a reader pod that mounts the image as a volume, so that the kubelet pulls it with the node's credentials. The agent keeps `Present` from its own status across restarts, as the node's disk does not show a pull. |
| `images[].phase` | `Pulling`: the agent created the reader, its container has not started, and no reader of the image has failed. `Present`: a reader's container started, which the kubelet does only once it has pulled the image. How the reader ends after that does not matter. `Failed`: a reader ended before its container started, or its container had not started within the pull deadline, or the API server refused it. The agent retries after a backoff, and the image stays `Failed` through the retries until one starts. |
| `images[].pullSeconds` | How long the pull took, from the agent creating the reader until its container started. Only on `Present`. |
| `images[].message` | Why the image is not `Present`, at most 128 characters. Required on `Failed`. |
| `conditions` | Standard conditions, keyed by `type`. |

The bounds keep the largest NodeCache within etcd's 1.5 MiB limit on an object: 64 revisions with 128 authorized and 8 compile namespaces each and their `placed.modelwarm.io` annotations, 16 capture requests and answers, 64 compile cache entries with their status, and 8 images with their pulls take 1,441,569 bytes with their managedFields. That leaves 128 KiB for the rest of the agent's status, and 223 bytes spare (`go test -run TestLargestNodeCacheFitsInEtcd -v ./api/v1alpha1/` logs the numbers).

### Compile cache

[Decision 0003](decisions/0003-compile-cache.md) designs the compile cache, with the chart's `compileCache.enabled`. The agent reports `status.gpu`, placement writes `compileNamespaces`, and the compile reconciler writes `captures` and `compileCaches`, by server-side apply as `modelwarm-compile`. A namespace opts in with `ModelCache.spec.compileCache: Capture`. Each of its engine pods then gets a private writable volume, seeded with a tree that an earlier pod of the same namespace, service account and key left on that node. Before the pod takes traffic, the controller asks the node's agent, in `spec.captures`, to store the volume as a tree, and lists the tree in `spec.compileCaches` once the agent answers in `status.captures`. A tree never leaves its node, its namespace or its service account.

The volume is a filesystem of the pod's own: ext4 without a journal, in a sparse file of `compileCache.volumeBytes` (1 GiB by default) in the node store, mounted read-write, with its root writable by every user, since the driver changes no owner (`fsGroupPolicy: None`). The kernel enforces the size, so a write past it fails in that pod alone, and the file takes only the disk the engine writes. The agent attaches it nosuid and nodev on the host, but the runtime's bind of it into the pod shows only `rw`, as for a model volume. No other pod mounts it, and the agent deletes it when the pod's volume is unmounted. The driver mounts it only for a pod whose namespace is in the revision's `compileNamespaces` on its node, checked at each mount. A pod admitted before its namespace opted out therefore waits in `ContainerCreating`, with the event `namespace <ns> has not opted in to the compile cache of revision <rev> on node <node>`. Delete it, and its controller creates one without the volume.

#### The gate and the controller

The webhook adds the readiness gate `modelwarm.io/compile-cache` to a pod with the volume that can be captured: its engine container's image holds a digest, it has a `readinessProbe`, no other container mounts the volume, and the pod sets neither `shareProcessNamespace` nor `hostPID`. When the API server reinvokes the webhook and that no longer holds, the webhook removes the gate again. A pod with the gate is not Ready until the controller sets the condition of that type True, which it does once for each pod with the volume, with the result as the condition's reason and why as its message:

- **With an answer.** Once `ContainersReady` is True, the controller writes a request with the pod's UID, namespace, service account, revision, and the pod key it computes from the stored pod. It records the result once the agent answers, and, for a capture, once the tree is in `compileCaches`. A later pass drops the request. A node has at most 16 requests; the next pods wait for a slot.
- **After the timeout.** 30 s after the `lastTransitionTime` of `ContainersReady` (`compileCache.captureTimeout`), with `timeout`, also while the controller cannot write the node's NodeCache.
- **At once,** with `refused`, when a container has restarted, the controller's pod key differs from the volume's `compileKey`, the pod has an ephemeral container, or the stored pod no longer passes the conditions above.
- **At `ContainersReady`, or at once after its request,** with `refused` and `NotOptedIn`, when its namespace is not in the revision's `compileNamespaces` on the node, as on a node without a NodeCache. Placement can list the namespace on a node after the pod is bound there, and the volume mounts once it does.
- **A pod with the volume and no gate** gets the condition too, at `ContainersReady`, with `skipped` and the condition it failed. It has no effect on its Ready.

The controller removes an entry when its namespace leaves the revision's `compileNamespaces` on the node, when the agent reports its tree `Missing`, when a pod that started from it wrote new files, and when a ninth tree of its namespace, or a new tree on a node that lists 64, is listed, which removes the namespace's entry with the oldest `capturedFrom.at`. It never removes another namespace's entry for it, nor one it listed in the same pass: that capture waits for the next pass. A capture of a namespace with no entry on a full node is not listed, and its result is `refused` with `NodeFull`. A capture whose tree is listed and reported `Missing` gets `refused` with `TreeMissing`. It removes only entries it wrote. Only the leader writes requests, entries and results.

#### The compile cache result

| Result | Meaning |
|---|---|
| `hit` | The pod started from a tree and wrote no new file. |
| `stale` | The pod started from a tree and wrote new files. The entry is removed, and the agent deletes the tree. |
| `captured` | The pod started empty, and its tree is now listed. |
| `miss` | The pod started empty, and another pod's tree of the same scope and key was listed first. |
| `refused` | The controller or the agent refused, or the agent's capture failed, with the reason. |
| `timeout` | No answer came within the timeout. |
| `skipped` | The pod could not be captured, with the reason. It had no gate. |

The result is the condition's reason, capitalized (`Captured`), and `compileCache` in the pod's [cold-start report](#how-long-a-pod-took-to-start). The report of a pod with the volume waits for it.

The API server checks the shapes and these rules: `compileNamespaces` is a subset of `authorizedNamespaces`; a namespace holds at most 8 entries on a node; one entry per namespace, service account, revision and pod key; entries, requests and answers never change; an answer's fields match its phase; and `gpu.models` is sorted. It does not check that a name is the hash it claims to be.

To answer a request, the agent finds the pod's volume in its scratch dir and refuses the request unless its namespace, service account, revision and pod key are the ones the kubelet gave at mount. For a pod that started empty it copies the volume's `vllm/torch_compile_cache`, `vllm/modelinfos` and `triton` into `/var/lib/modelwarm/compile/<name>/`, opening each entry without following a symlink. It refuses a symlink, a device, a socket, a pipe, a setuid or setgid file, a file or directory that changes during the copy, more than 4096 files or 4096 directories, a path longer than 1024 bytes, files whose sizes add up to more than the volume holds, and a volume with no non-empty file other than `*.lock` in those subtrees. It writes the completion marker last, after every file is synced, so a crash leaves no marked tree with missing files. Capturing the same files twice keeps one tree. On every pass it deletes the trees that no entry or answer names, and whatever a crash left half written.

When it creates a pod's volume, the agent copies in the entry with the pod's namespace, service account, revision and pod key, if this node gives the entry's name and the tree is `Ready`, before the volume is attached. It records the tree's name in `scratch/<pod UID>/seed`, empty when the pod starts empty. A tree that fails to copy loses its completion marker, so that mount fails once and the kubelet's retry starts empty.

### Image warming

[Decision 0004](decisions/0004-image-warming.md) designs it. It is built and off by default ([measured on a GPU](baseline.md#the-image-pull-on-a-new-node-arm-p-23-dec) on 23 Dec). The chart's `imageWarm.enabled` turns it on, which needs Kubernetes 1.35 or later, where `image` volumes are on by default, and containerd 2.1 or later on the nodes. The chart refuses to render it on an older cluster.

- **Placement lists the images.** For each node, it lists in `NodeCache.spec.images` the images of the caches whose revision the node holds or fetches, the earliest cache first, each once, up to 8. That is the reconcile that adds the revision, so the pull and the fetch start together. Each row keeps the time placement first listed it, in `placedAt`.
- **The agent pulls each through a reader pod.** The pod, `mw-image-<12 hex of the reference>-<8 hex of the node name>`, runs in the node namespace on the agent's node, as the weights reader does. It mounts the image read-only as an `image` volume with `pullPolicy: IfNotPresent`, so the kubelet pulls it with the node's credentials before the container starts. Its container is the agent image's `warm --image=/image`, which checks that the volume's root is a directory and exits: nothing from the image runs. An image the node has already costs one short pod. The image is `Pulling` until the reader's container starts, then `Present` with `pullSeconds`, and the agent deletes the reader without waiting for it to end. A reader that fails, is evicted or passes its deadline after its start leaves the image `Present`. The reader's own `activeDeadlineSeconds` is the pull deadline and a minute more, so that the kubelet ends a reader whose agent is gone, and the agent, which fails the pull at the deadline, still sees why it waited. A pod of the reader's name that is not this node's reader of the image, as one made with a stolen agent token, fails the start.
- **A pull that fails, or takes too long, is `Failed`.** A reader that ends before its container starts, one the API server refuses, and one whose container has not started within the pull deadline (the agent's `--image-pull-deadline`, at least 1 s, and the chart's `imageWarm.pullDeadline`, 15 minutes by default) give `Failed` with a message, and the agent deletes the reader. A reader deleted before its container started that stays `Terminating` fails at the deadline too. The deadline counts from the reader's creation. The kubelet pulls one image at a time unless its `serializeImagePulls` is false, so an image queued behind other pulls, such as the engine image of a pod, can time out with nothing wrong: set the deadline to cover the node's pulls in a row.
- **Retries say `Failed`.** The agent pulls a `Failed` image again after the fetch's backoff, 10 s doubling to 5 minutes. From a reader's first failure on, the image stays `Failed`, with the last failure's message, while the retries run, and is `Present` once one starts. So each image holds the warming taint for one pull deadline at most. A create the API server refuses may be a passing error: the image is `Failed`, and the create that works after it is `Pulling`, as long as no reader of the image has failed. The backoff lives in the agent's memory, so an agent that restarts pulls a `Failed` image again at once, and the image stays `Failed` while it does.
- **The warming taint waits for the pulls.** Placement keeps a node's [warming taint](#the-warming-taint) while an image it lists there is `Pulling`, or has no status and was listed less than 5 minutes ago. A `Present` or `Failed` image does not hold it. A row without `placedAt`, as an API server whose CRD lacks the field stores it, gets the time placement next reconciles the node.
- **The node's credentials only.** The reader has no pull secret, so a node pulls what its kubelet can pull without one: a public image, or one its credential provider or the runtime's registry configuration covers. A pod still pulls for itself an image the node could not.
- **ModelWarm never deletes an image.** The kubelet's image garbage collection owns the node's images. An image collected later is still `Present` in the status, and the next pod pulls it as it would without ModelWarm.
- **Turning it off.** With `imageWarm.enabled` off, placement lists no image, the agent deletes its pull readers, and each cache that lists images has `Images=False` with reason `Disabled`. The reader policy is then as it is without the feature, because CEL that names a field an older API server lacks may not compile, and the policy would fail closed. Turn it off before you roll back to a release whose agent does not pull images: that agent does not know pull readers, so the ones that ended would stay in the node namespace.

When a pull ends, the agent records an Event on the node's `NodeCache`, in the `default` namespace, with the reader pod as its related object, so that the Events of two pulls are not folded into one:

| Reason | Type | Example |
|---|---|---|
| `ImagePulled` | Normal | `Image docker.io/vllm/vllm-openai@sha256:<64 hex> is on the node, 251s after its pull reader was created` |
| `ImagePullFailed` | Warning | `Image docker.io/vllm/vllm-openai@sha256:<64 hex>: not Present 15m0s after the reader was created: ErrImagePull: rpc error: code = NotFound desc = failed to pull and unpack i…` |

The decision also described reading image files into RAM at mount. The GPU probe dropped that part, so its fields are not in the API.

The API server checks the shapes and these rules: an image is pinned by digest; a cache lists at most 2 images and a node at most 8, each once; only a `Present` image has `pullSeconds`; and a `Failed` image has a message. It does not check that a digest exists, or that a node can pull the image.

## Using a model in a pod

A pod, usually through its Deployment's template, names a `ModelCache` in its own namespace:

| Annotation | Meaning |
|---|---|
| `modelwarm.io/cache` | The `ModelCache` to use. |
| `modelwarm.io/mount-path` | Optional. Where the model is mounted, an absolute path. Default `/models/<cache>`. |

When the pod is created, the webhook:

- adds the model volume, with the revision the cache is resolved to at that moment, and mounts it read-only in every container. Init containers do not get it;
- sets `MODELWARM_MODEL_PATH` to the mount path, and `HF_HUB_OFFLINE=1` unless the container sets that variable itself. The engine's arguments must point at the path, for example `--model $(MODELWARM_MODEL_PATH)`. The webhook does not change arguments;
- adds the cache's `placement.nodeSelector` to the pod's, so the pod runs only where the model is placed, and a preferred `nodeAffinity` for nodes whose label says the model is ready. It adds no tolerations: a tainted GPU node needs the pod's own;
- removes `modelwarm.io/coldstart`, which a pod copied from a running one would bring along;
- sets the label `modelwarm.io/revision`, so `kubectl get pods -l modelwarm.io/revision=<revision>` lists a revision's pods;
- with the compile cache on and the namespace opted in, adds a private writable [compile cache](#compile-cache) volume to the engine container at `/var/cache/modelwarm`, the variables that point the engine's compile caches into it, and the readiness gate `modelwarm.io/compile-cache` if the pod can be captured.

When no node is ready, the pod starts anyway and waits in `ContainerCreating` until the model is on its node. If the cache is placed on no node the pod fits on, or its node has no room for the model, it waits until that changes, with an event that says the revision is not placed on its node: look at the cache's `status.nodes`.

The pod is refused, with the reason in the event of its ReplicaSet or Job, when:

- the namespace has no such `ModelCache`, or the cache has no resolved revision yet. A ReplicaSet or Job tries again by itself, so a cache and a Deployment can be applied together;
- the pod's `nodeSelector` contradicts the cache's, the mount path is taken or not absolute, or the pod has another volume named `modelwarm-model` or `modelwarm-compile-cache`;
- it has a `modelwarm.io` volume, written by hand, of a revision its namespace may not use;
- it has a `modelwarm.io` volume without `readOnly: true`, and the compile cache is off in the cluster or the namespace has no `ModelCache` of that revision with `compileCache: Capture` and `CompileCache=True`;
- it has the readiness gate `modelwarm.io/compile-cache` without the label `modelwarm.io/revision`, by which the controller finds the pods whose gates it opens;
- it has a `modelwarm.io` volume whose `revision` attribute is not a valid revision name, or one without `readOnly: true` whose `compileKey` attribute is missing or not `sha256:<64 lowercase hex>`, or two without `readOnly: true`, counting the one the webhook adds. The agent would refuse to mount them, and the pod would wait in `ContainerCreating` for good;
- no controller replica answers. Pods that use no model never reach the webhook.

The source of a `ModelCache` cannot change, so a new version of a model is a new cache, and pointing the annotation at it rolls the workload: [Move to a new model version](quickstart.md#8-move-to-a-new-model-version).

### How long a pod took to start

When a pod with a model is first Ready, the controller writes the annotation `modelwarm.io/coldstart` on it, once, and adds the same numbers to its [metrics](ARCHITECTURE.md#7-observability). For example:

```json
{"totalSeconds":104,"phaseSeconds":{"scheduling":0,"image-pull":0,"init":0,"pod-setup":2,"runtime-import":24.7,"weight-load":1.8,"compile":22.3,"engine-init":23.5,"engine-other":28.3,"ready-wait":1.4}}
```

| Field | Meaning |
|---|---|
| `totalSeconds` | From the pod's creation to its `Ready` condition. |
| `phaseSeconds` | The same time, split. `scheduling`: until a node was picked. `image-pull`. `init`: init containers. `pod-setup`: the rest until the engine's container started, which includes waiting for the model to be on the node and mounting it. `runtime-import`, `model-download`, `weight-load`, `compile`, `engine-init` and `engine-other`: from the engine's log. `ready-wait`: the rest until Ready. |
| `notes` | What limits the breakdown, for example that the log could not be read. |
| `skipped` | Alone, instead of the fields above: why the pod was not measured. |
| `compileCache` | For a pod with a compile cache volume, with the fields above or with `skipped`: `result`, what became of the volume, and `message`, why. [The results](#the-compile-cache-result). |

- **Engine phases** need a known engine, today vLLM, recognized by `vllm` in the image name. Without them, or with the chart's `coldstart.readLogs: false`, the engine's whole start is in `ready-wait`. The controller reads the first 10 MiB of the log, for at most 15 seconds, and does not try again. A log with none of the engine's markers, as after a change of its log format, gives only `runtime-import` and a note, and the metrics count no other engine phase for that pod.
- **Skipped pods.** A pod with a container that restarted, and one first seen more than an hour after its engine started, as when the controller was away. Kubernetes keeps only the last start of a container and the last change to Ready, so their numbers would be wrong.
- **Precision.** Kubernetes timestamps have 1 second resolution. Image pull and engine phases are finer. An engine log line from the second the pod became Ready counts, and its phase ends at Ready.

`mwctl coldstart pod/<name>` prints the same breakdown for any pod, with where each number comes from. For a pod whose container restarted, it breaks down the container's last run and notes the restart. `mwctl explain pod/<name>` says which phase cost the most, why as far as the pod, its events and the ModelWarm objects show, and what to change, and for a pod that is not Ready, what it waits on ([quickstart](quickstart.md#7-read-the-cold-start-report)).

## Mounting a revision by hand

The webhook writes this volume. The agent is also the node's CSI plugin, driver `modelwarm.io`. A pod mounts a revision as an inline ephemeral volume:

```yaml
volumes:
  - name: model
    csi: {driver: modelwarm.io, readOnly: true, volumeAttributes: {revision: hf-a77369b4fff58a82}}
```

The volume is a read-only view of the revision's directory, the files at their manifest paths. The pod needs no privilege, and Pod Security `restricted` allows the volume. The agent refuses the mount, and the pod waits in `ContainerCreating` with a `FailedMount` event, when:

| Code | Why |
|---|---|
| `InvalidArgument` | `readOnly` is not `true`, the volume is a block volume, or `revision` is not a valid revision name. |
| `PermissionDenied` | The pod's namespace is not in `authorizedNamespaces` of that revision in this node's `NodeCache.spec`, unless the spec does not name the revision and its `ModelRevision` authorizes the namespace (see `FailedPrecondition`). The message is the same whether the revision exists, is on the node or is another namespace's. This is checked first, and again after waiting for a fetch, so access taken away meanwhile still refuses the mount. |
| `FailedPrecondition` | The revision is not in this node's spec, and its `ModelRevision` authorizes the pod's namespace: `revision <rev> is not placed on node <node>: see the ModelCache's status`. Placement has not given the node the revision yet, for example because the node has no room for it (`status.nodes.noRoom`) or the cache's wave (`rollout.maxConcurrentNodes`) has not reached the node. Or the revision is in the spec but not complete on this node yet, and its files are not being fetched at this moment. The kubelet retries. |
| `DeadlineExceeded` | The revision is being fetched, and the kubelet stopped waiting (after 2 minutes). It calls again, with a pause that grows to about 2 minutes. A pod whose call is waiting when the fetch ends starts at once; one that is in a pause starts after it. |

For example: `MountVolume.SetUp failed for volume "model" : rpc error: code = PermissionDenied desc = namespace mw-test-b may not mount revision hf-a77369b4fff58a82 on node ip-10-92-1-208`. A namespace that may use the revision, on a node that does not hold it, gets `rpc error: code = FailedPrecondition desc = revision hf-a77369b4fff58a82 is not placed on node ip-10-92-1-208: see the ModelCache's status`.

### Warm-on-mount

When a mount succeeds and the revision's `NodeCache.spec` entry says `warm: OnMount`, the agent reads the revision into the node's page cache, so the engine loads its weights from RAM. Mounting does not wait for this: the pod starts at once, and the warm races the engine's own start (about 55 s of imports and setup for vLLM before it reads weights). The agent starts no warm when less than 5% of the revision is out of the page cache, or when a warm of it already runs on the node.

The agent does not read the files itself. Linux charges page cache to the cgroup that first reads a file, and the agent has a memory limit. It creates a reader pod instead:

- named `mw-warm-<revision>-<8 hex of the node name>`, in the node namespace (the agent's `--namespace`, the chart's `<release namespace>-node`), on the agent's node (`nodeName`), with no owner;
- running the agent image's `warm` subcommand over a read-only hostPath of the revision directory, one file at a time in name order, which is the order engines load shards in;
- with no memory limit (it requests 100m CPU and 32Mi), tolerating every taint, `restartPolicy: Never`, and an `activeDeadlineSeconds` of one hour.

The ValidatingAdmissionPolicy `modelwarm-readers` refuses any other pod the agent's service account creates there ([ARCHITECTURE](ARCHITECTURE.md#8-security)).

When the reader has finished, the agent deletes it, refreshes `residentBytes`, and records an Event on the node's `NodeCache` (in the `default` namespace, as for any cluster-scoped object):

| Reason | Type | Example |
|---|---|---|
| `Warmed` | Normal | `Read 15.24 GB of revision hf-c30245698e321974 into the page cache in 45.0s, 46s after the mount; 15.24 GB of 15.24 GB resident` |
| `WarmFailed` | Warning | `Revision hf-c30245698e321974: DeadlineExceeded` |

The agent logs `warm started`, `warm skipped` (with the reason), and `warm finished` or `warm failed` with the same numbers. The chart turns warming on: the agent runs with `--warm-image` (its own image) and `--store-host-dir` (the store's path on the node).

## Placement

The controller decides which nodes hold which revision, from the objects above.

- **Which caches.** A cache is placed once its `resolvedRevision` exists and nodes can fetch it: when the controller mirrors, once it is mirrored (`ModelRevision.status.mirror`); otherwise once `ModelRevision.status.origin` is set. Until then, the nodes whose spec lists the revision keep it, and the cache is `Pending` with those nodes in its counts. So turning the mirror on or off deletes nothing nodes hold.
- **Which nodes.** It targets every node its `placement.nodeSelector` matches that holds the revision already or has room for it. Room is `NodeCache.status.freeBytes` plus `reservedBytes`, minus what the revisions in the spec still have to fetch, so a file being fetched is not counted twice, minus the disk reserve: the controller's `--disk-reserve-percent` of `capacityBytes`, 20% by default, which the chart sets from `placement.diskReservePercent`. The reserve keeps a store that shares its filesystem with the kubelet or containerd above the kubelet's eviction thresholds (`nodefs.available` 10% and `imagefs.available` 15% by default), so models do not push the node into `DiskPressure`. A store on a filesystem of its own can use 0. A node keeps a revision it has started even inside the reserve: one with bytes on disk, or that its agent fetches. A node whose agent has not reported its disk counts as having room, so a new node is given every revision that matches it. Once its agent reports the disk, a revision the agent has not started leaves the node's spec if it does not fit: the ones the node keeps go in name order, and each that fits takes its size off the room. The one that leaves counts in `status.nodes.noRoom` and comes back through the wave once the node reports room for it. A revision whose `ModelRevision` is missing stays as it is. The agent fetches only what fits above its own floor, `--disk-floor-percent` (chart `agent.diskFloorPercent`, 15% by default), and reports the rest `Failed` until it fits (see `NodeCache.status.revisions[].phase`). The chart keeps the floor below the reserve, so a revision placed on the room the agent reported always fits above it. A node holds at most 64 revisions, the limit of `NodeCache.spec.revisions`. A node that could take a revision but has no room for this one, or lists 64, counts in `status.nodes.noRoom` and keeps the cache `Ready=False` with `NoRoom` until it has room or leaves the selector. Nothing is evicted to make room.
- **Nodes that cannot take a revision.** A revision is added only to a node whose kubelet is `Ready` and that is not cordoned (`spec.unschedulable`), and not to one whose `NodeCache` has gone 5 minutes since it was created without its agent writing any status. A node that stops being one of these keeps every revision it holds or is fetching, so running pods keep their files, but it leaves `status.nodes` and holds no slot in a wave until it is back. So does a node, for one revision, when its agent has not reported that revision 5 minutes after placement added it to the node's `NodeCache.spec`. The agent reports every revision in the spec within seconds, so its silence means it is not running. The 5 minutes start at the time in the revision's `placed.modelwarm.io/<revision>` annotation. Writing the spec again, as when placement adds another revision, does not restart them, so a node whose agent stopped does not come back into a cache's count or wave. A cache is `Ready` once every node that can take its revision holds it. A node left out only for its agent's silence, whose kubelet is `Ready` and that is not cordoned, counts in `status.nodes.silent` instead, and the `Ready` message names how many there are. It keeps its warming taint, if it has one. It counts again as soon as its agent reports. A node whose agent reported the revision before it stopped stays counted, in the phase it last reported.
- **Waves.** See `rollout.maxConcurrentNodes`. A node holds a slot while it counts in `status.nodes` and its agent is fetching the revision or about to. A `Failed` node holds its slot while no node holds the revision `Ready`, since the failure may then be the source's (a Hub rate limit, a bad token) and the slots keep its load bounded; once some node holds it `Ready`, the failure is the node's own and its slot goes to the next node. A `Failed` node that retries takes its slot back, so a wave may briefly run past the limit. Caches that share a revision share its slots: a node fetching it counts against each of them.
- **Removal.** A revision leaves a node's spec once no cache targeting that node uses it: the cache was deleted, lost its revision, or stopped matching the node. A cache whose `ModelRevision` object is missing, as between its deletion and the controller recreating it, still uses it: the nodes that list it keep their entry for it as it is, no other node gets it, and the cache is `Pending` until the object is back.

### Node labels

`rev.modelwarm.io/<revision>=ready` marks each revision that is `Ready` on a node and still in its spec, for a preferred `nodeAffinity`. A node carries at most 16. Past that, the revisions that became Ready first keep their labels, so a new revision never takes a label away. The controller writes these labels by server-side apply under one field manager and never touches other labels.

### The warming taint

A node may join with the startup taint `modelwarm.io/warming:NoSchedule` (Karpenter `startupTaints`, or a kubelet flag). The controller removes it once every cache targeting the node is Ready there, and, with [image warming](#image-warming) on, no image the node lists is `Pulling` or waiting for its agent's first report, or at once when no cache targets it. A node whose kubelet is not `Ready`, that is cordoned, or whose agent does not report keeps the taint while a cache that matches it has not placed its revision there. The controller never adds it. The agent tolerates it. [Nodes from an autoscaler](quickstart.md#13-nodes-from-an-autoscaler) gives the Karpenter and Cluster Autoscaler settings that add it, and what they do with a node that keeps it.
