# API reference: modelwarm.io/v1alpha1

Three objects. Each section of each object has one writer. The Go types are in `api/v1alpha1`, and the CRDs generated from them are in `charts/modelwarm/crds`. Run `make generate manifests` after changing a type, and `make crdcheck` to test the CRDs against a cluster.

## ModelCache

Namespaced. A tenant's request to keep one model warm on a set of nodes. The user writes `spec` and the controller writes `status`. Short name `mc`.

### spec

| Field | Type | Default | Meaning |
|---|---|---|---|
| `source` | object, required | | Where the model comes from. Exactly one member must be set. Today the only member is `huggingFace`. |
| `source.huggingFace.repo` | string, required | | The repo id, `owner/name`. |
| `source.huggingFace.revision` | string | `main` | A branch, tag, or commit. |
| `source.huggingFace.include` | []string, at most 64 | all files | Glob patterns of repo paths to fetch. |
| `source.huggingFace.tokenSecretRef` | `{name, key}` | | A Secret in the same namespace that holds a Hugging Face token. |
| `revisionPolicy` | `Pin` | `Pin` | `Pin` resolves the revision to a commit once. Changing `source.huggingFace.revision` on a live cache is unsupported in v1alpha1. Create a new cache instead. |
| `placement.nodeSelector` | map, required | | Node labels that pick the nodes to hold the model. An empty map picks every node. |
| `strategy` | `Prefetch` | `Prefetch` | Files are fetched before any pod asks for them. |
| `rollout.maxConcurrentNodes` | int32, at least 1 | 4 | How many nodes fetch this model at the same time. |
| `integrity.verify` | `Checksum` | `Checksum` | Every fetched file is checked against its manifest digest. |
| `warm` | `None` or `OnMount` | `OnMount` | `OnMount` reads the files into node RAM when a pod mounts the model. `None` leaves them on disk only. |

### status

| Field | Meaning |
|---|---|
| `observedGeneration` | The spec generation this status describes. |
| `resolvedRevision` | The name of the `ModelRevision` the cache uses. |
| `commit` | The source commit the revision was resolved to. |
| `totalBytes` | The size of all files in the revision. |
| `nodes.desired`, `.ready`, `.fetching`, `.failed` | Node counts, summed by the controller from `NodeCache` status. |
| `conditions` | Standard conditions, keyed by `type`. |

`kubectl get mc` shows Revision, Desired, Ready, and Age.

## ModelRevision

Cluster-scoped. One immutable model artifact: a source commit and its file list. The controller creates it once and owns its status. Short name `mrev`.

The name must be a DNS-1123 label (at most 63 characters of `a-z`, `0-9`, and `-`), because it also names a directory in each node store. The whole `spec` is immutable. The API server rejects any update that changes it.

### spec

| Field | Type | Meaning |
|---|---|---|
| `source.huggingFace.repo` | string, required | The repo id, `owner/name`. |
| `source.huggingFace.commit` | string, required | The full 40-character commit hash. |
| `files[]` | list, at most 10000, keyed by `path` | The manifest. |
| `files[].path` | string, required | Slash-separated, relative to the revision root. |
| `files[].size` | int64, at least 0 | The size in bytes. |
| `files[].digest` | string, required | `sha256:<64 hex>` for LFS files, `gitsha1:<40 hex>` (the git blob id) for the rest. |
| `manifestDigest` | string, required | `sha256:<64 hex>` over the canonical file list. |

The API server checks the shape of each field. It does not check that `manifestDigest` matches `files`, that paths are clean, or that paths are unique as directories. Go code reads a revision through `ModelRevisionSpec.Manifest()`, which runs all of those checks and fails when the digest does not match.

### status

| Field | Meaning |
|---|---|
| `authorizedNamespaces` | A set of namespaces that proved origin access with their own token. Only these may use the revision. |
| `mirror.uri`, `mirror.verifiedAt` | The in-region copy that agents fetch from, `s3://<bucket>/<prefix>`, and when the mirror Job that verified it finished. |
| `conditions` | Standard conditions, keyed by `type`. |

Conditions:

| Type | Meaning |
|---|---|
| `Mirrored` | `Unknown` (reason `Mirroring`) while a mirror Job runs, `True` (`Mirrored`) once every file is in the mirror, `False` (`Failed`) after a Job failed. A failed Job is kept for 10 minutes for its logs, then replaced. |

The controller sets `mirror` only when it runs with `--mirror-bucket`. It starts a mirror Job once some namespace is in `authorizedNamespaces`. The Job copies each file to `<prefix>/blobs/<alg>/<hex>` in the bucket, for example `modelwarm/blobs/sha256/88c1…`. Two revisions that share a file share its object. The Job hashes each file as it uploads it and only commits the object if the digest matches, so an object that exists holds verified bytes. For a gated repo, the Job reads a token copied from a `ModelCache` in an authorized namespace into a Secret in the controller's namespace, and that copy is deleted when the Job ends.

## NodeCache

Cluster-scoped, named after its node. The controller writes `spec` with the revisions the node should hold. Only that node's agent writes `status`. Short name `nc`.

### spec

| Field | Type | Meaning |
|---|---|---|
| `revisions[]` | list, at most 64, keyed by `name` | The revisions this node should hold. |
| `revisions[].name` | DNS-1123 label, required | A `ModelRevision` name. |
| `revisions[].authorizedNamespaces` | set of strings | The namespaces whose pods may mount the revision. The CSI driver checks it at mount time. |
| `revisions[].credentialsSecret` | string | The controller-mirrored Secret, in the agent's namespace, that holds the fetch credentials. |

### status

| Field | Meaning |
|---|---|
| `capacityBytes`, `freeBytes` | The size and free space of the store's filesystem. |
| `io.diskReadBps`, `io.mirrorReadBps`, `io.measuredAt` | Read throughput from local disk and from the mirror, in bytes per second, measured once when the agent starts. |
| `revisions[].name` | A revision the agent knows about, keyed by name. |
| `revisions[].phase` | `Pending`, `Fetching`, `Ready`, or `Failed`. |
| `revisions[].bytes` | How much of the revision is on disk. |
| `revisions[].residentBytes` | How much of the revision is in the page cache. |
| `revisions[].verifiedAt`, `.fetchSeconds` | When the files were last verified, and how long the fetch took. |
| `revisions[].inUse` | How many pods have the revision mounted. |
| `revisions[].message` | A human-readable reason, mostly for `Failed`. |
| `conditions` | Standard conditions, keyed by `type`. |
