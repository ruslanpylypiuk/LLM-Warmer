# 0003: The compile cache is a private copy per pod, captured by the agent, scoped to a namespace and service account

Status: proposed, 19 Dec 2026. Builds on [0001](0001-warm-the-start-path.md), which named the compile cache as the next part of the start path to warm. Evidence is in [baseline.md](../baseline.md), in the logs under `hack/baseline/results`, and in the vLLM v0.35.0 and PyTorch 2.14.0 sources listed in [Sources](#sources). Nothing here is built yet. Claims that no GPU run has checked are listed in [Unconfirmed](#unconfirmed).

## The question

A vLLM start on a warm node takes 104 s (arm j). Keeping vLLM's compile cache between starts took 16 s off a start (arm f against arm b). How does ModelWarm keep that cache for a pod it has never seen, without letting one tenant run code in another tenant's pod?

## What vLLM v0.35.0 caches

The baseline ran `vllm/vllm-openai:v0.35.0`, which pins `torch==2.14.0`.

### Directories

| Directory | Content | Who decides the path |
|---|---|---|
| `$VLLM_CACHE_ROOT/torch_compile_cache/<10 hex>/rank_<r>_<dp>/<prefix>/` | `vllm_compile_cache.py` (the index of compiled graphs), `computation_graph.py`, `transformed_code.py`, `cache_key_factors.json` | vLLM. `VLLM_CACHE_ROOT` defaults to `~/.cache/vllm`. |
| `.../<10 hex>/rank_<r>_<dp>/inductor_cache/` | PyTorch Inductor's graph caches and generated code | vLLM sets `TORCHINDUCTOR_CACHE_DIR` to this path itself, and overwrites a value the pod set. |
| `.../<10 hex>/rank_<r>_<dp>/triton_cache/` | Triton kernels that Inductor compiled | vLLM, unless the pod sets `TRITON_CACHE_DIR`. An explicit value is kept. |
| `$VLLM_CACHE_ROOT/torch_compile_cache/torch_aot_compile/<64 hex>/` | `rank_<r>_<dp>/model`, the whole compiled forward function in one file, and its own `inductor_cache/` | vLLM. This is the ahead-of-time path, on by default (`VLLM_USE_AOT_COMPILE`). A model class can opt out. |
| `$TRITON_CACHE_DIR`, by default `~/.triton/cache` | Triton kernels compiled outside the two paths above. The ahead-of-time path does not set this variable. | Triton |

- **CUDA graphs are not cached.** vLLM captures them into GPU memory on every start. The capture takes 8 s with and without a kept cache (`Graph capturing finished in 8 secs` in `b-1.log` and `f-2.log`).
- **Two more caches sit under `VLLM_CACHE_ROOT`.** They are `startup_plan/`, which is opt-in (`VLLM_ENABLE_STARTUP_PLAN`), and the FlashInfer autotune cache. Neither was measured, so the first version does not capture them.

### What vLLM hashes into the directory name

vLLM builds the 10 hex characters from four groups of factors (`backends.py`, `VllmBackend.__call__`):

- **Environment.** Every vLLM environment variable except an ignore list. `VLLM_CACHE_ROOT` is on the ignore list, so moving the cache does not change the hash.
- **Config.** Most config classes include every field that is not on their own ignore list. The load config and the device config add nothing. The hashed fields include the model path string, the model's `config.json` content, `dtype`, `max_model_len`, `revision`, quantization, the tensor and pipeline parallel sizes, the compilation config, and the vLLM version.
- **Code.** The path and the content hash of every Python file that the trace went through.
- **Compiler.** PyTorch's own keys: the GPU device name, the CUDA version torch was built for, the Triton build, the torch version and source hash, and the Inductor and functorch config.

vLLM does not hash the weights, the NVIDIA driver version, `--served-model-name`, or `--gpu-memory-utilization`.

The baseline logs show the model path string at work. The same model, GPU and image gave five hashes for five model paths. Arm d adds `--load-format runai_streamer` to arm c and has arm c's hash, so the path is what differs.

| Arms | Model path | Hash |
|---|---|---|
| a | `Qwen/Qwen2.5-7B-Instruct` | `21edf76296` |
| b, f, g | the streamer's download directory | `6083290990` |
| c, d, e, h | `/models/Qwen2.5-7B-Instruct` | `b838a00d33` |
| i, i0 | `/models` | `559846a4d6` |
| j | `/models/qwen` | `4b32bde3a8` |

So a cache captured through one mount path is useless at another.

### What vLLM does on a mismatch

- **A different factor gives a different directory.** vLLM finds the directory empty, compiles, and writes into it. The start is as slow as today and does not fail.
- **vLLM must be able to write.** It creates its directories with an unguarded `os.makedirs` on every start. On a read-only cache root, a start whose hash is not in the cache fails. This is read from the source, not run.
- **A broken ahead-of-time file is recompiled.** vLLM logs `Compiling model again due to a load failure` and compiles. This covers a corrupt file and a traced source file that changed. With `VLLM_FORCE_AOT_LOAD=1` the same failure stops the engine.
- **An artifact that loads is used without a check.** vLLM turns the guards off (`disable_guard_check`). The key is the only protection against a wrong artifact.
- **Loading runs code.** The ahead-of-time file and each compiled graph are read with `pickle.loads` (`caching.py`), and the cache holds generated Python and compiled GPU kernels. Whoever writes a pod's cache runs code in that pod.

### What the kept cache saved in the baseline

From `b-1.log` (cold) and `f-2.log` (kept), by vLLM's own log lines:

| Step | Cold | Kept | Saved |
|---|---|---|---|
| Dynamo bytecode transform | 13.25 s | 13.34 s | 0 |
| Compiling the graph | 7.98 s | 0.34 s | 7.6 s |
| `torch.compile` and first run, total | 22.21 s | 14.54 s | 7.7 s |
| From there to the end of CUDA graph capture | 13.56 s | 10.72 s | 2.8 s |
| From there to the end of engine init | 7.10 s | 2.41 s | 4.7 s |
| `init engine`, total | 43.00 s | 27.82 s | 15.2 s |

- **The trace is not cached on this model.** Qwen2.5 runs on vLLM's Transformers backend, which turns the ahead-of-time path off (`use_aot_compile=False` in `models/transformers/base.py`). Only the ahead-of-time file skips the 13.3 s trace.
- **7.5 s of the saving is outside the compile phase.** The logs do not say what it is. Kernels compiled on first use are the likely cause (inferred).
- **Arm f kept the right directories.** It mounted `torch_compile_cache` from the node and put `TRITON_CACHE_DIR` inside it, which covers both layouts above.

## Decision

1. **ModelWarm treats the engine's cache as an opaque tree.** It gives the engine one cache root and does not read what is inside. vLLM's own hash decides hit or miss, as it does today.
2. **Every pod gets a private writable copy.** The agent copies the published tree into a directory that only that pod mounts. A pod never writes into anything another pod reads.
3. **The agent captures.** At a pod's first Ready, the controller asks the pod's node agent to store the pod's private copy as an immutable `CompileCache`. The pod runs no ModelWarm code and holds no credentials.
4. **A compile cache never leaves its namespace and service account.** Weights are shared across namespaces. Compiled code is not.
5. **Distribution follows what the cluster has.** Without a mirror bucket, a compile cache stays on the node that captured it. With one, placement sends it to matching nodes with the weights.

## The cache key

### Why vLLM's hash cannot be the key

ModelWarm must pick the tree before the engine starts. vLLM's hash exists only after the engine has traced the model, and the trace takes 13 s. The hash is also a directory name that the pod writes, so ModelWarm could not trust it.

ModelWarm therefore uses two levels. Its own key picks which tree a pod gets. vLLM's hash, inside the tree, makes the exact match. ModelWarm's key can be coarse or wrong without harm while two things hold. The pod can always write, which is decision 2. A tree that did not help is noticed, as [A hit that still compiles](#a-hit-that-still-compiles) describes.

Parsing `--tensor-parallel-size`, `--dtype` or `--max-model-len` in Go would copy vLLM's argument parser and break with each release. ModelWarm hashes the engine container's spec whole instead.

### Fields

The key has a scope, a pod part and a node part. The agent matches all three at mount.

| Field | Where it comes from | If it is wrong or missing |
|---|---|---|
| Namespace (scope) | The kubelet, in the mount call (`podInfoOnMount`). | Another tenant's code runs in the pod. The agent checks it at every mount. |
| Service account (scope) | The kubelet, in the same call. | A pod with a weak identity plants code that a pod with a strong identity in the same namespace runs. |
| Model revision | The pod's model volume, which the webhook pins and the CSI driver authorizes. | No wrong artifact loads, because vLLM hashes the model's config. Without the field, a compile cache outlives its weights and no `ModelCache` owns it. |
| Engine | `coldstart.PickEngine`, which takes the first container whose image name contains `vllm`. The key also holds a schema version. | The engine writes its cache somewhere else. The private copy stays empty and nothing is captured. |
| Image | The engine container's `image` string in the pod spec, at admission. | A tag that moves gives a new vLLM version, new sources, or new torch and Triton builds. vLLM's hash changes, the engine compiles, and the stale tree is replaced. |
| Engine container spec | sha256 of the container's `command`, `args`, `env`, `envFrom` and `workingDir`, as canonical JSON. A variable with `valueFrom` counts by its reference. The webhook computes it at admission. | The hash covers parallel sizes, dtype, max model length and the model path without naming them. A value that changes outside the spec, such as a ConfigMap behind `envFrom`, has the same effect as a moved tag. |
| GPU model | The node. The agent reads `/proc/driver/nvidia/gpus/*/information` and reports `NodeCache.status.gpu`. A node with several models reports the sorted set. | PyTorch keys each kernel on the device name, so a wrong class costs a recompile and never a wrong kernel. Without the field, trees travel to GPUs that cannot use them. |
| Driver version | The node, from `/proc/driver/nvidia/version`. | Neither vLLM nor PyTorch hashes it. The field is a precaution that costs one recompile per key after a driver upgrade. |

- **The image digest is recorded, not keyed.** The kubelet mounts volumes before it pulls the image, so no digest exists at mount for a pod that names a tag. The controller reads `status.containerStatuses[].imageID` once the container runs, and stores it with the capture.
- **CUDA, torch, Triton and vLLM versions are not fields.** The image fixes them, and vLLM and PyTorch hash them.
- **The webhook's key is a lookup hint.** Anyone can write a volume by hand with any key. A wrong key reads only trees of the pod's own scope. Before a capture, the controller computes the key again from the pod object in the API server, and refuses the capture if the two differ.
- **Another webhook can make the two keys differ.** One that changes the engine container after ModelWarm's webhook has that effect. The pod then starts from its tree as usual and is never captured. Its `modelwarm.io/coldstart` annotation says why.

### A hit that still compiles

A field ModelWarm missed, or a value that changed behind a reference, shows up in one way. The pod got a tree, and the engine still wrote compile files. At the pod's first Ready the agent lists the private copy. If it holds a file that the published tree did not, the pod's copy replaces the published tree, because the copy holds both.

- **Only a pod that started from the current tree can replace it.** A pod that started from an older tree, or from nothing, is ignored once a newer tree exists. Two pods with different flags then converge on one tree and do not overwrite each other.
- **A key gets three replacements a day.** After that the cache is marked `Unstable` and keeps its last tree. An engine that writes something new on every start costs three captures, then nothing.

This rule turns a wrong key from a silent slowdown into a counted event.

## Capture

Four designs were compared.

| Design | How it works | Why not |
|---|---|---|
| **1. CSI volume, agent captures (chosen)** | The pod writes into a node directory that the agent owns. The agent stores it at first Ready. | |
| 2. Engine-side upload | A wrapper around the entrypoint, or a `preStop` hook, sends the directory to the bucket. | The pod needs bucket credentials and picks its own key and content. The webhook would have to change the command, which it never does. It needs a bucket, so the default install gets nothing. |
| 3. Sidecar | The webhook adds a container that watches the directory and uploads it. | The same trust as design 2, plus a container in every pod. The agent already sees the directory on the node. |
| 4. Dedicated capture run | ModelWarm starts a copy of the pod that takes no traffic, and captures from it. | It needs a GPU for about 100 s per key, and a copy of the user's pod with its Secrets, quota and labels. It is the design to return to if the capture window below proves too wide. |

Capturing at unmount, when the pod is deleted, is a variant of design 1. It was rejected because the first compile cache would appear only after the first pod dies, and that pod has served traffic for its whole life.

### When a capture counts

The controller asks the pod's node agent to look at the pod when all of these hold:

1. The pod is Ready for the first time, and no container in it has restarted. The cold-start reporter already uses this rule.
2. A `ModelCache` in the pod's namespace with `compileCache: Capture` resolves to the pod's revision.
3. The key computed from the pod object equals the key in the pod's volume.

The agent captures the private copy when all of these hold:

4. The node's `NodeCache.spec` has no compile cache for the pod's scope and key, or the pod started from the one it has and wrote a file that tree lacks.
5. The private copy holds only directories and regular files. One symlink, device, socket or setuid file rejects the whole capture.
6. The private copy holds at least one file, at most 4096 files, and at most 2 GiB.

The controller creates the `CompileCache` from the agent's answer. It drops the answer if a compile cache now exists that the pod did not start from, as when two nodes capture at once.

- **The agent takes two subtrees.** They are `vllm/torch_compile_cache` and `triton`. The table that names them per engine is the same one that names the engine's variables.
- **The agent trusts no path.** The pod is still running and may write during the capture. The agent opens every path without following links. It hashes each file, then copies it into the store, and the store verifies the copy against that hash. A file that the pod changes in between fails the capture.
- **The engine version is recorded, not judged.** The capture stores the image digest. A later pod that started from the tree with another digest either wrote nothing, so vLLM accepted the tree, or wrote something, so the tree is replaced and the new digest stored.

## Trust and security

A compile cache is code. This section states who can make a pod run what.

### Rules

- **Only the controller creates a `CompileCache`.** The kind is cluster-scoped, and its spec is immutable. No user, pod or agent has rights on it. Agents read what they need from their own `NodeCache.spec`.
- **The controller creates one only from a capture it asked for.** It asks only the agent of the node where the API server shows the pod running, for a pod whose namespace, service account and key the controller read from the API server.
- **The scope is part of the name.** A `CompileCache` is named `cc-<16 hex>`, the hash of its namespace, service account, key, node class and manifest digest. Changing any of them gives another object.
- **The agent checks the scope at mount.** It compares the namespace and service account that the kubelet sends with the entry in `NodeCache.spec`. The pod controls neither value. The namespace must also be authorized for the model revision, as for the model volume.
- **Content addressing covers the bytes.** Every file has a sha256 in the manifest, and the object holds the manifest's digest. An agent that fetches a tree verifies each file, as it does for weights. Two namespaces whose trees share a file share its blob, which is safe because equal digests mean equal bytes.
- **No tree is writable by a pod.** A published tree is never mounted. The pod gets a copy made of new files. The agent never hardlinks into a private copy, because a write through a hardlink would change the shared blob.
- **The volume is `nosuid` and `nodev`.** It is not `noexec`, because the engine may load compiled libraries from it.

### What each attacker can do

| Attacker | Result |
|---|---|
| A pod in namespace A, against pods in namespace B | Nothing. No path leads from A's trees to B's pods, even for the same model, image and GPU. |
| A pod, against another service account in its namespace | Nothing, for the same reason. |
| A hand-written volume with a forged key | It reads only its own scope's trees. It cannot capture, because the controller's key does not match. |
| Someone who can create pods in a namespace with a service account | They can publish a tree that later pods of that scope and key load. They could already run any code as that service account, so they gain persistence and nothing else. |
| An engine taken over during its start, before the capture | **The takeover outlives the pod.** The tree carries it to every later pod of that scope and key, and to other nodes when a mirror is on. This is the main cost of the design. |
| A compromised agent or node | It can publish any tree for the scopes whose pods start on it. With a mirror, those trees reach the same scopes on other nodes. It cannot reach a scope that never ran on it. |
| A node identity with write access to the bucket's `compile/` prefix | It can delete or corrupt objects. Fetches then fail verification and pods compile. It cannot change what a digest means, and it cannot write under the weights' prefix. |
| Any node identity that can read the bucket | It can read every tree in the bucket: the model's graph, its config, and the values of the engine's variables. vLLM leaves `VLLM_API_KEY` and the S3 keys out of the factors file it writes. |
| A pod that fills its private copy | It uses the store's disk. The agent measures each private copy every 30 s, reports an Event above 2 GiB, and refuses to capture from it. The agent does not stop the writes. |

### Limits of the capture window

The pod's port can be open for a moment before the capture. The controller reacts to Ready, then the agent copies. A request that reaches the engine in that gap, and takes it over, can write into the capture. The gap is expected to be about a second and is not measured.

A readiness gate would close the gap, because the pod would get traffic only after the capture. It was rejected for now. Every pod would wait for the controller before it is Ready, and a controller outage would hold every start.

### Switches

- **A tenant opts in.** `ModelCache.spec.compileCache` defaults to `None`. Sharing code between pods is a change a namespace owner should choose.
- **An operator can forbid it.** The chart's `compileCache.enabled` turns the feature off for the cluster. `compileCache.distribute: false` keeps every compile cache on the node that captured it.
- **Deleting the object is the remedy.** `kubectl delete compilecache <name>` removes the tree from every node. Each object records the pod, node, image digest and time of its capture.

## Data shapes

### Objects

```yaml
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
spec:
  compileCache: Capture          # None (default) | Capture
status:
  compileCaches: {ready: 1, unstable: 0}
---
apiVersion: modelwarm.io/v1alpha1
kind: CompileCache               # cluster-scoped, created by the controller, spec immutable
metadata: {name: cc-5d0c1e7a9b3f4a21}
spec:
  namespace: team-a
  serviceAccount: default
  revision: hf-c30245698e321974
  engine: vllm
  podKey: sha256:...             # image string and engine container spec
  nodeClass: {gpu: ["NVIDIA A10G"], driver: "570.86.15"}
  manifestDigest: sha256:...     # digest of the canonical file list
  files: 212
  bytes: 48211003
  capturedFrom: {pod: team-a/qwen-7d9f, node: ip-10-0-3-17, imageID: "docker.io/vllm/vllm-openai@sha256:...", at: ...}
status:
  lastUsed: ...                  # written at most once a day
  conditions: [Unstable]
---
apiVersion: modelwarm.io/v1alpha1
kind: NodeCache
spec:
  compileCaches:                 # written by placement
    - {name: cc-5d0c1e7a9b3f4a21, namespace: team-a, serviceAccount: default, podKey: sha256:..., manifestDigest: sha256:..., source: Local}
  captures:                      # written by the controller, one per pod at its first Ready
    - {podUID: ..., namespace: team-a, serviceAccount: default, podKey: sha256:...}
status:
  gpu: {models: ["NVIDIA A10G"], driver: "570.86.15"}
  compileCaches:
    - {name: cc-5d0c1e7a9b3f4a21, phase: Ready, bytes: 48211003}
  captures:
    - {podUID: ..., phase: Done, seed: "", newFiles: 212, manifestDigest: sha256:..., files: 212, bytes: 48211003}
```

- **A new kind, not fields on `ModelRevision`.** A `ModelRevision` is shared by every namespace that proved access to the model. A compile cache belongs to one namespace and service account, and one revision has many.
- **One object per captured tree.** A replacement is a new object, and the controller deletes the old one. No object ever changes its bytes, as with `ModelRevision`.
- **The file list is not in the object.** The object holds the manifest's digest. The manifest is a blob beside the files, so the object stays small whatever the file count is.
- **Each row keeps one writer.** The controller writes `CompileCache` and `NodeCache.spec`. The agent writes `NodeCache.status`. The sizes and names in the example are invented.

### On the node

```
/var/lib/modelwarm/
  blobs/sha256/...                 shared with weights, content-addressed
  revisions/cc-<16 hex>/...        a published tree, hardlinks into blobs/, never mounted
  revisions/cc-<16 hex>/.complete  as for a model revision
  scratch/<pod UID>/tree/          the pod's private copy, mounted read-write in the pod
  scratch/<pod UID>/seed           the name of the tree it was copied from, empty on a miss
```

- **The store does not change.** A capture is `store.Ensure` with a manifest built from the private copy, read through a `dir` source that follows no links. A fetch on another node is `store.Ensure` with the `s3` source. Verification, resume, `Remove` and blob garbage collection are the ones weights use.
- **A copy, not an overlay.** vLLM must write on every start, so the pod's view must be writable. An overlay mount gives that without a copy. It also makes removal wait for pods, needs the agent to parse overlay mounts for `inUse`, and cannot keep its upper directory on an overlay filesystem. A copy has none of these limits, and a compile cache can be removed while pods run. The copy costs the tree's size once per start. Switch to an overlay if the tree is larger than 500 MB or the mount's p99 goes above 1 s.
- **The copy is private, so its modes are open.** The agent makes directories and files writable by any user, because the engine may not run as root. Only one pod mounts the copy.
- **Disk is still the source of truth.** `seed` is a file, so an agent restart loses nothing. The agent deletes `scratch/<pod UID>` at unmount, and at start for pods that no longer mount it.

### How a pod gets it

The webhook acts when the pod's `ModelCache` says `compileCache: Capture` and the pod has a known engine container.

- It adds a second inline volume, `csi: {driver: modelwarm.io, readOnly: false, volumeAttributes: {revision: <revision>, compileKey: <pod key>}}`, and mounts it at `/var/cache/modelwarm` in the engine container only.
- It sets `VLLM_CACHE_ROOT=/var/cache/modelwarm/vllm` and `TRITON_CACHE_DIR=/var/cache/modelwarm/triton` in that container. vLLM hashes neither variable.
- It does nothing if the container sets either variable itself, because the engine would then write elsewhere.

A subpath of the model volume cannot do this. The model volume is one read-only mount that every pod of the revision shares.

The agent publishes the volume in this order. It checks the scope. It creates `scratch/<pod UID>/tree`. If `NodeCache.spec.compileCaches` has a Ready entry with the pod's namespace, service account and key, it copies that tree in and writes `seed`. It then mounts the directory. If the agent is still fetching that entry, the mount waits for it, for at most 10 s. A miss is not an error. The pod gets an empty directory and compiles as it does today.

### Distribution

- **Without a mirror bucket.** A compile cache is placed only on the node that captured it (`source: Local`). Each node captures for itself. Restarts, rollouts and scale-ups on a node that already ran the key are faster. The first pod of a key on a new node is not.
- **With a mirror bucket.** The capturing agent uploads the blobs and the manifest under `<prefix>/compile/`, with the identity it reads the mirror with. That identity then needs write access to that prefix alone. Placement adds the entry (`source: Mirror`) to every node of the same node class that holds the revision for that namespace. It does so in the same pass and the same waves as the revision, once the revision is Ready there.
- **A compile cache holds no label and no taint.** A node without it is still a warm node, and a miss costs about 15 s, not a failed start.
- **The first capture wins.** With a mirror, a capture from a second node for the same scope, key and node class is dropped.

## Invalidation and garbage collection

- **A changed field is a new key.** A new image string, argument, variable, revision, service account, GPU model or driver version selects another compile cache or none. The old one is no longer read.
- **A key miss.** The pod compiles as today, and a capture follows at its first Ready.
- **The controller deletes a `CompileCache` in four cases.**
  - No `ModelCache` in its namespace with `compileCache: Capture` resolves to its revision, or the namespace is no longer authorized for the revision.
  - A newer tree replaced it.
  - No pod has started from it for 14 days. This covers old images, old flags and retired GPU types.
  - An agent reports that its blobs are missing from the mirror.
- **Nodes follow the spec.** An entry that leaves `NodeCache.spec.compileCaches` is removed with `store.Remove`. No pod holds it open, so removal does not wait. The existing collector deletes blobs that no revision links.
- **The bucket needs a lifecycle rule.** This design gives nothing a delete right on the bucket. Objects under `compile/` expire by a rule the operator sets. A compile cache whose objects expired is deleted as above, and the next start captures again.

## Measurement

New arms in `hack/baseline/run.sh`, on the baseline's node class, model and flags, with the page cache dropped before each run:

| Arm | Setup | Pass mark |
|---|---|---|
| k0 | Arm j with `compileCache: Capture`, no compile cache on the node. The pod that is captured. | Median within 1 s of arm j. The volume and the capture must not slow the start. |
| k | Arm k0 again, after the capture. The annotation is the only thing in the manifest. | Median 91 s or less, and at least 13 s better than arm j. |
| k2 | Arm k on a second GPU node that never ran the key, with the mirror on. | The same mark as arm k. |

- **Where 91 s comes from.** Arm f against arm b saved 15.2 s of engine init and 16 s in total. Arm j is 104 s, so arm k should be about 89 s. Runs repeat within 1 to 3 s.
- **Arms j, k0 and k run in one session and alternate.** Arms j and b2 did not alternate in the MVP proof.
- **Each run records its result.** The controller adds `compileCache: hit`, `miss`, `captured`, `replaced` or `refused` to the pod's `modelwarm.io/coldstart` annotation, and counts it in `modelwarm_compile_cache_starts_total{namespace,cache,result}`. An arm k run that is not a `hit` is void.

GPU runs needed:

1. **Probe, before any code, one g5.2xlarge, about 1 GPU-hour.** Rerun arm f with `VLLM_CACHE_ROOT` and `TRITON_CACHE_DIR` set as above. Record the tree's size and file count. Start twice on a kept tree and list what the second start wrote. Start once on a read-only tree with another model path. Run a cold and a kept start with `--model-impl vllm`, to see whether the ahead-of-time path also saves the 13.3 s trace. Read both `/proc/driver/nvidia` files from the agent container.
2. **Arms j, k0 and k, 5 runs each, one node, about 1 GPU-hour.** Also the time from Ready to the end of the capture, and the mount's p99 over 20 pods.
3. **Arm k2, 3 runs, two GPU nodes and a bucket, about 1 hour.**

## PRs in landing order

| PR | What lands | Verify |
|---|---|---|
| CC0 probe | `hack/baseline` only: the four checks of GPU run 1, written into `baseline.md` | Each item in [Unconfirmed](#unconfirmed) is settled, or this record is amended before CC1 |
| CC1 API | `CompileCache`, `ModelCache.spec.compileCache`, the new `NodeCache` fields, CEL immutability | envtest matrix of valid and invalid objects. `make crdcheck` |
| CC2 key and node class | `internal/compilekey`: pure `PodKey(pod, container)` and `NodeClass`. The agent reports `status.gpu` | Unit: one template gives one key, each changed field gives another, `valueFrom` counts by reference. Live: the GPU node's `NodeCache` shows its model and driver |
| CC3 private copy | The CSI driver's read-write volume: scope check, `scratch/`, copy on publish, cleanup on unpublish and at start | Unit: publish and unpublish are idempotent. kind e2e: a pod in a PSA `restricted` namespace writes to the volume, a second pod does not see the write, the published tree's sha256 is unchanged, `scratch/` is empty after the pods go, mounts survive an agent restart |
| CC4 webhook | The volume, its mount and the two variables for a known engine. Chart `compileCache.enabled` | Unit: golden pods, with and without the opt-in, and with a container that sets `VLLM_CACHE_ROOT` |
| CC5 capture | The controller's request at first Ready, the agent's capture into the store, the `CompileCache` object, same-node reuse, replacement and `Unstable` | kind e2e with a stand-in engine that writes files before it is ready: pod 1 is captured, pod 2 starts with the files, a file written after Ready is not in the tree, a symlink rejects the capture, a pod of another namespace or service account gets an empty directory, a hand-written key is not captured. GPU: arms k0 and k |
| CC6 distribution | Upload to `<prefix>/compile/`, placement of compile caches, fetch on other nodes, missing-blob handling. Chart `compileCache.distribute` | Unit: `Plan` places a compile cache only on nodes of its class that hold its revision for its namespace. Live, two GPU nodes: arm k2. A corrupted object fails the fetch and the pod compiles |
| CC7 lifecycle and docs | The four deletion rules, `lastUsed`, metrics, `api.md`, `ARCHITECTURE.md` sections 3, 6 and 8, the quickstart | kind e2e: turning the opt-in off removes the tree from the node. Arms j, k0, k and k2 in `baseline.md` |

CC1 and CC2 can run in parallel after CC0. CC4 changes what an annotated pod looks like, so it waits for operator review, as PR8 did.

## Not in this design

- **Sharing across namespaces.** A compile cache published by a platform team for every tenant needs a trust root that tenants accept, such as a signature. It waits for the signing work in Phase 5.
- **Other engines.** SGLang, TGI and TensorRT-LLM each need a row in the engine table and their own probe.
- **`startup_plan` and the FlashInfer autotune cache.** Both sit under the same root and need no new mechanism, only a measurement.

## Unconfirmed

No GPU run has checked these. CC0 settles them.

- **The tree's size and file count.** The limits (4096 files, 2 GiB), the copy and the example sizes assume tens of megabytes. The arm f directory was never measured.
- **A start on a kept tree writes no new file.** The replacement rule depends on it. If vLLM or Triton writes on every start, the rule must compare fewer paths.
- **A read-only cache root fails a start.** Read from the source.
- **The driver version does not matter.** It is in the key in case it does.
- **The ahead-of-time path saves the trace.** The source says a loaded file skips it. No run shows by how much, or which model classes use it.
- **The gap between Ready and the capture.**
- **The agent container can read `/proc/driver/nvidia`.**
- **What the 7.5 s outside the compile phase is.**
- **Triton's default directory in the image.** Read from Triton's `main` branch, not from the version torch 2.14.0 pins.
- **That vLLM overwrote `TORCHINDUCTOR_CACHE_DIR` in arm f.** Read from the source. The directory on the node was not inspected.

## Sources

vLLM, tag `v0.35.0`:

- [`docs/design/torch_compile.md`](https://github.com/vllm-project/vllm/blob/v0.35.0/docs/design/torch_compile.md): the cache directory, copying it between deployments, `TRITON_CACHE_DIR`, `VLLM_DISABLE_COMPILE_CACHE`, CUDA graph capture.
- [`vllm/compilation/backends.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/compilation/backends.py#L1012-L1112): the four factor groups, the 10 character hash, `os.makedirs`, `cache_key_factors.json`. Lines 137 to 240 hold the index file and the stale-index fallback.
- [`vllm/compilation/decorators.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/compilation/decorators.py#L288-L344): loading the ahead-of-time file, the recompile on failure, `VLLM_FORCE_AOT_LOAD`, `disable_guard_check`. Lines 552 to 601 hold its directory and hash.
- [`vllm/compilation/caching.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/compilation/caching.py#L146-L180): `pickle.loads` of compiled graphs. Lines 321 to 326 unpickle the ahead-of-time file, and lines 431 to 442 build the environment and config hashes.
- [`vllm/compilation/compiler_interface.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/compilation/compiler_interface.py#L27-L40): `TORCHINDUCTOR_CACHE_DIR` and `TRITON_CACHE_DIR`. Lines 185 to 205 take PyTorch's keys.
- [`vllm/envs.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/envs.py#L404-L417): the defaults of the cache switches. The ignore list of `compile_factors` is near line 2530.
- [`vllm/config/vllm.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/config/vllm.py#L561-L619), [`vllm/config/model.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/config/model.py#L492-L560), [`vllm/config/utils.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/config/utils.py#L389-L421): which config fields are hashed.
- [`vllm/model_executor/models/transformers/base.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/model_executor/models/transformers/base.py#L399-L404): `use_aot_compile=False`.
- [`requirements/cuda.txt`](https://github.com/vllm-project/vllm/blob/v0.35.0/requirements/cuda.txt): `torch==2.14.0`.

PyTorch and Triton:

- [`torch/_inductor/codecache.py`](https://github.com/pytorch/pytorch/blob/v2.14.0/torch/_inductor/codecache.py#L332-L359) at `v2.14.0`: `CacheBase.get_system` hashes the device name, the CUDA version and the Triton key. `torch_key` at line 984 hashes the torch version and sources.
- [Compile time caching in `torch.compile`](https://docs.pytorch.org/tutorials/recipes/torch_compile_caching_tutorial.html) and [its configuration](https://docs.pytorch.org/tutorials/recipes/torch_compile_caching_configuration_tutorial.html): `TORCHINDUCTOR_CACHE_DIR` and the caches under it. The pages are not versioned, so they may describe a later torch.
- [`python/triton/knobs.py`](https://github.com/triton-lang/triton/blob/main/python/triton/knobs.py) on `main`: `TRITON_CACHE_DIR`, default `~/.triton/cache`.

This repository: `hack/baseline/pod.yaml.tmpl` and `run.sh` for how arm f kept the cache, and `hack/baseline/results/{b-1,f-2,j-1}.log` for the timings and hashes above.
