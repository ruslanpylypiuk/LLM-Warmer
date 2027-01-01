# 0003: The compile cache is a private volume per pod, captured by the agent before traffic, and kept to one namespace, service account and node

Status: accepted, 19 Dec 2026. Revised the same day after an adversarial review. [What the review changed](#what-the-review-changed) lists the changes. Amended on 20 Dec by the CC0 probe, whose results are in [baseline.md](../baseline.md#compile-cache-probe-cc0-20-dec). [What CC0 settled](#what-cc0-settled) lists them. Amended again on 20 Dec by CC2. The pod key leaves volume names out, as [Fields](#fields) says. Amended by CC3: the copy of a tree into a pod's volume, with its shared lock and the `seed` file, moves to CC5a, because no tree exists before CC5a writes one. Amended by CC5a where the agent's side differs from this text: [What CC5a changed](#what-cc5a-changed) lists the changes. Amended by CC5b likewise for the controller, the gate and the result: [What CC5b changed](#what-cc5b-changed). Amended on 31 Dec: a tree also holds `vllm/modelinfos`, as [What the inspection file changed](#what-the-inspection-file-changed) says. Builds on [0001](0001-warm-the-start-path.md), which named the compile cache as the next part of the start path to warm. Version 1 departs from 0001 in one way. A compile cache stays on the node that captured it. Evidence is in [baseline.md](../baseline.md), in the logs under `hack/baseline/results`, and in the vLLM v0.35.0 and PyTorch 2.14.0 sources listed in [Sources](#sources). Built and merged as of 21 Dec, and off by default. Arms j, k0 and k met every mark on 22 Dec ([baseline.md](../baseline.md#the-compile-cache-as-built-arms-j4-k0-and-k-22-dec)). Claims that no GPU run has checked are listed in [Unconfirmed](#unconfirmed).

## The question

A vLLM start on a warm node takes 104 s (arm j). Keeping vLLM's compile cache between starts took 16 s off a start (arm f against arm b). How does ModelWarm keep that cache for a pod it has never seen, without letting one tenant run code in another tenant's pod?

## What vLLM v0.35.0 caches

The baseline ran `vllm/vllm-openai:v0.35.0`, which pins `torch==2.14.0`.

### Directories

| Directory | Content | Who decides the path |
|---|---|---|
| `$VLLM_CACHE_ROOT/torch_compile_cache/<10 hex>/rank_<r>_<dp>/<prefix>/` | `computation_graph.py` and `cache_key_factors.json`. The source also names `vllm_compile_cache.py`, the index of compiled graphs, which CC0 found on neither path. | vLLM. `VLLM_CACHE_ROOT` defaults to `~/.cache/vllm`. |
| `.../<10 hex>/rank_<r>_<dp>/inductor_cache/` | PyTorch Inductor's graph caches, its generated code, and its lock files, `locks/<key>.lock` | vLLM sets `TORCHINDUCTOR_CACHE_DIR` to this path itself, and overwrites a value the pod set. |
| `.../<10 hex>/rank_<r>_<dp>/triton_cache/` | Triton kernels that Inductor compiled | vLLM, unless the pod sets `TRITON_CACHE_DIR`. An explicit value is kept. |
| `$VLLM_CACHE_ROOT/torch_compile_cache/torch_aot_compile/<64 hex>/` | `rank_<r>_<dp>/model`, the whole compiled forward function in one file, and its own `inductor_cache/` | vLLM. This is the ahead-of-time path, on by default (`VLLM_USE_AOT_COMPILE`). A model class can opt out. |
| `$VLLM_CACHE_ROOT/dummy_cache/` | Nothing. A load of the ahead-of-time file creates the empty directory. | vLLM |
| `$VLLM_CACHE_ROOT/modelinfos/` | One JSON file of about 1 KB per model class, the result of inspecting it. A start that finds it skips the inspection and does not write it. | vLLM |
| `$TRITON_CACHE_DIR`, by default `~/.triton/cache` | Triton kernels compiled outside the two paths above. The ahead-of-time path does not set this variable. | Triton |

- **Two files that vLLM's comments name are not in the tree by default.** `transformed_code.py` is written only under `VLLM_DEBUG_DUMP_PATH`, into that path (`wrapper.py` line 250). `vllm_compile_cache.py` is neither read nor written when the model class turns the ahead-of-time path off (`backends.py` lines 157 to 161, 193 and 207).
- **A start on a kept tree can still write.** A load of the ahead-of-time file creates `dummy_cache` (`caching.py` line 510). Inductor can create `locks/` and one lock file per key that it compiles or loads (`get_lock_dir` in `codecache.py`, line 471). In CC0 a kept start wrote nothing under `torch_compile_cache` or `triton`, not even a lock. Outside them it wrote `dummy_cache` and the `modelinfos` file, which CC0's kept trees did not hold.
- **CUDA graphs are not cached.** vLLM captures them into GPU memory on every start. The capture takes 8 s with and without a kept cache (`Graph capturing finished in 8 secs` in `b-1.log` and `f-2.log`).
- **One more cache sits under `VLLM_CACHE_ROOT`.** It is `startup_plan/`, which is opt-in (`VLLM_ENABLE_STARTUP_PLAN`). It was not measured, so the first version does not capture it. Everything that vLLM writes under its cache root still lands in the pod's volume, captured or not.
- **FlashInfer's cache is not under the root.** CC0 found its directory at `~/.cache/flashinfer/<version>/<arch>/`, holding only an empty JIT log for both models. The first version does not capture it.

### What vLLM hashes into the directory name

vLLM builds the 10 hex characters from four groups of factors (`backends.py`, `VllmBackend.__call__`):

- **Environment.** 248 of the 342 variables that vLLM registers, and nine Ray variables (`compile_factors` in `envs.py`, counted at this tag). The other 94 are on an ignore list. `VLLM_CACHE_ROOT` is on that list, so moving the cache does not change the hash.
- **Config.** Most config classes include every field that is not on their own ignore list. The load config and the device config add nothing. The hashed fields include the model path string, the model's `config.json` content, `dtype`, `max_model_len`, `revision`, quantization, the tensor and pipeline parallel sizes, the compilation config, and the vLLM version.
- **Code.** The path and the content hash of every Python file that the trace went through.
- **Compiler.** PyTorch's own keys: the GPU device name, the CUDA version torch was built for, the Triton build, the torch version and source hash, and the Inductor and functorch config.

vLLM does not hash the weights, the NVIDIA driver version, `--served-model-name`, or `--gpu-memory-utilization`.

- **No key covers the image's native libraries.** vLLM hashes the text of the Python files of the trace (`caching.py` lines 38 to 61). PyTorch hashes its version string and the modules under its own package (`torch_key` in `codecache.py`, line 984). The CUDA libraries, vLLM's compiled extensions and the system libraries are in neither. An image rebuilt under the same tag with another native library keeps every key. Read from the source, not run.
- **Three hashed variables name a rank or a host.** They are `VLLM_DP_RANK`, `VLLM_LOOPBACK_IP` and `VLLM_P2P_SIDE_CHANNEL_HOST`. Each is read from the process environment with a fixed default (0, empty and `localhost`), and nothing in vLLM v0.35.0 sets them. The pods of a plain Deployment therefore share one hash. They stop sharing it when the pod template sets one of the three from per-pod data, such as `status.podIP`, or when a launcher exports a rank. `VLLM_HOST_IP`, `VLLM_PORT` and `VLLM_DP_MASTER_IP` are on the ignore list. CC0 confirmed it: two replicas of one Deployment, on two nodes, had equal `cache_key_factors.json` files and one hash.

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

- **The trace is not cached on this model.** vLLM v0.35.0 has no class of its own for Qwen2.5. Its registry sends `Qwen2ForCausalLM` to the Transformers backend (`registry.py` line 820), and that backend turns the ahead-of-time path off (`use_aot_compile=False` in `models/transformers/base.py`). Only the ahead-of-time file skips the 13.3 s trace. On this model the kept cache therefore helped through PyTorch's own graph caches in `inductor_cache/`.
- **7.5 s of the saving is outside the compile phase.** CC0 attributed it by the modification times in the Triton cache. Triton compiles 27 of vLLM's own kernels on first use: 25 for sampling, penalties and input preparation between the profiling run and the CUDA graph capture, and `_topk_topp_kernel` and `_gumbel_sample_kernel` in the warm-up after it. They land in `TRITON_CACHE_DIR`, so a kept tree holds them.
- **On a model that takes the ahead-of-time path, the kept cache saves more.** CC0 started Qwen3-8B, which vLLM implements itself, in 108 s cold and in 79 s twice on a kept tree. The kept starts load the ahead-of-time file, skip the 5.7 s trace, and spend 0.24 s in compilation instead of 20.97 s.
- **Arm f kept the right directories.** It mounted `torch_compile_cache` from the node and put `TRITON_CACHE_DIR` inside it, which covers both layouts above.

## Decision

This record uses three words. A tree is one captured copy of the engine's cache directories, on one node. An entry is the line in that node's `NodeCache.spec` that lets the agent hand the tree out. The compile cache is the feature.

1. **ModelWarm treats the engine's cache as an opaque tree.** It gives the engine one cache root and does not read what is inside. vLLM's own hash decides hit or miss, as it does today.
2. **Every pod gets a private writable volume with a hard size cap.** The agent copies a tree into a filesystem that only that pod mounts. A pod never writes into anything another pod reads, and it cannot write more than the cap.
3. **The agent captures before the pod takes traffic.** A pod that can be captured carries a readiness gate. When its containers are ready, the controller asks the pod's node agent to store the pod's volume as a tree, and then opens the gate. The pod runs no ModelWarm code and holds no credentials.
4. **A tree never leaves its namespace and service account.** Weights are shared across namespaces. Compiled code is not.
5. **A tree never leaves its node.** Each node captures for itself. Restarts, rollouts and scale-ups on a node that already ran the key are faster. The first pod of a key on a node is not, and a new node starts cold. Distribution between nodes is [not in this design](#not-in-this-design).

## The cache key

### Why vLLM's hash cannot be the key

ModelWarm must pick the tree before the engine starts. vLLM's hash exists only after the engine has traced the model, and the trace takes 13 s. The hash is also a directory name that the pod writes, so ModelWarm could not trust it.

ModelWarm therefore uses two levels. Its own key picks which tree a pod gets. vLLM's hash, inside the tree, makes the exact match. ModelWarm's key can be coarse or wrong without harm while two things hold. The pod can always write, which is decision 2. A tree that did not help is noticed, as [A hit that still compiles is deleted](#a-hit-that-still-compiles-is-deleted) describes.

Parsing `--tensor-parallel-size`, `--dtype` or `--max-model-len` in Go would copy vLLM's argument parser and break with each release. ModelWarm hashes the fields of the engine container that can reach the engine, without reading them.

### Fields

The key has a scope, a pod part and a node part. The agent matches all three at mount.

| Field | Where it comes from | If it is wrong or missing |
|---|---|---|
| Namespace (scope) | The kubelet, in the mount call (`podInfoOnMount`). | Another tenant's code runs in the pod. The agent checks it at every mount. |
| Service account (scope) | The kubelet, in the same call. | A pod with a weak identity plants code that a pod with a strong identity in the same namespace runs. |
| Model revision | The `revision` attribute of the pod's compile cache volume, which the webhook pins. The agent mounts the volume only if the namespace opted in for that revision on that node. | No wrong artifact loads, because vLLM hashes the model's config. Without the field, a tree outlives its weights, and two models with equal flags share a key. |
| Engine | `coldstart.PickEngine`, which takes the first container whose image name contains `vllm`. The key also holds a schema version. | The engine writes its cache somewhere else. The volume stays empty and nothing is captured. |
| Image | The engine container's `image` string, which must hold a digest (`@sha256:`). | A tag can move to an image with other native libraries, and no key covers those. A pod whose image holds no digest is never captured, so it never finds a tree. |
| Engine container spec (the pod key) | sha256 over canonical JSON of the container's `image`, `command`, `args`, `env`, `envFrom`, `workingDir`, `volumeMounts`, each with the definition of its volume in place of the volume's name, and its limits for extended resources such as `nvidia.com/gpu` or a MIG profile. A variable with `valueFrom`, and a ConfigMap or Secret volume, count by reference. The compile cache volume and its mount are left out, because the volume carries the key. | The hash covers parallel sizes, dtype, max model length, the model path, the mounts and the GPU share without naming them. A value that changes outside the spec, such as a ConfigMap behind `envFrom`, gives a hit that still compiles. |
| GPU model | The node. The agent reads `/proc/driver/nvidia/gpus/*/information` and reports `NodeCache.status.gpu`. A node with several models reports the sorted set. | PyTorch keys each kernel on the device name, so a wrong value costs a recompile and never a wrong kernel. |
| Driver major version | The node, from `/proc/driver/nvidia/version`. For driver 570.86.15 it is 570. | Neither vLLM nor PyTorch hashes the driver. The field is a precaution. The major version alone is keyed, so a patch release of the driver keeps the trees. |

- **The model volume puts the revision in the pod key a second time.** The engine container mounts it, and its attributes name the revision.
- **CUDA, torch, Triton and vLLM versions are not fields.** The image fixes them, and vLLM and PyTorch hash them.
- **CPU and memory are left out on purpose.** A vertical autoscaler changes them per pod, and they do not reach the compiler.
- **Volume names are left out.** The ServiceAccount admission plugin runs before the webhook and names the token volume `kube-api-access-<5 random characters>` in each pod. A key over names would differ between two replicas of one template. Each mount is hashed with its volume's definition instead, and the mounts are sorted by path.
- **The GPU model and the driver are part of the tree's name.** The agent names a tree after its scope, revision, engine, pod key, node class and content (see [Rules](#rules)). A node whose driver major version changes computes other names, so its old trees no longer match and the controller drops their entries.

### Where the pod key is computed

One pure function, `compilekey.PodKey(pod, container)`, runs in two places.

- **The webhook computes it at admission** and writes it into the volume attribute `compileKey`. The agent uses that value to pick a tree at mount, before any container exists.
- **The controller computes it again at capture**, from the pod as the API server stores it. The controller's value decides. A pod whose two values differ is not captured, and its result says why.
- **The webhook is reinvoked.** The two values differ when another mutating webhook changes the engine container after ModelWarm's ran, as an injector that adds a variable does. `reinvocationPolicy: IfNeeded` makes the API server call ModelWarm's webhook again after such a change, and the webhook writes the new key. The API server does not promise a further call, so the comparison at capture stays.
- **A hand-written attribute is a lookup hint.** Anyone can write a volume by hand with any key. A wrong key reads only trees of the pod's own scope, is never captured, and cannot delete a tree.

### A hit that still compiles is deleted

A field ModelWarm missed, or a value that changed behind a reference, shows up in one way. The pod got a tree, and the engine still wrote compile files.

When a pod that started from a tree has its containers ready, the agent lists the pod's volume. It looks for a file that the tree did not hold. It ignores empty files, empty directories and files named `*.lock`, which a start on a good tree also writes. If it finds one, the tree is stale. The controller removes the entry and the agent deletes the tree. The next pod of that key starts empty and is captured.

- **The check looks at the captured subtrees only.** On the ahead-of-time path a good start also creates the empty `dummy_cache/` beside them, and an engine may write other files under its cache root.
- **Nothing is merged.** A tree is written once and never grows.
- **Only a pod whose two keys agree can make a tree stale.** A forged `compileKey` cannot.
- **A key that changes on every start costs one capture for every two starts and gains nothing.** A pod template that sets a hashed vLLM variable from per-pod data does that. ModelWarm does not copy vLLM's ignore list, so it cannot see such a template at admission. Each of those starts is counted as `stale`. Marking such a key and leaving it alone is [not in this design](#not-in-this-design).

## Capture

Four designs were compared.

| Design | How it works | Why not |
|---|---|---|
| **1. CSI volume, agent captures (chosen)** | The pod writes into a volume that the agent owns. The agent stores it when the pod's containers are ready, before the pod is Ready. | |
| 2. Engine-side upload | A wrapper around the entrypoint, or a `preStop` hook, sends the directory to a bucket. | The pod needs bucket credentials and picks its own key and content. The webhook would have to change the command, which it never does. It needs a bucket, so the default install gets nothing. |
| 3. Sidecar | The webhook adds a container that watches the directory and uploads it. | The same trust as design 2, plus a container in every pod. The agent already sees the directory on the node. |
| 4. Dedicated capture run | ModelWarm starts a copy of the pod that takes no traffic, and captures from it. | It needs a GPU for about 100 s per key, and a copy of the user's pod with its Secrets, quota and labels. It is the design to return to if the readiness gate below does not close enough. |

Capturing at unmount, when the pod is deleted, is a variant of design 1. It was rejected because the first tree would appear only after the first pod dies, and that pod has served traffic for its whole life.

### The readiness gate

The webhook adds the readiness gate `modelwarm.io/compile-cache` to a pod that can be captured, and to no other pod. Kubernetes then holds the pod out of every Service until the controller sets that condition to True.

A pod can be captured when all of these hold. The webhook checks them at admission, and the controller checks them again on the stored pod.

1. The engine container's image holds a digest.
2. The engine container has a `readinessProbe`. Without one, Kubernetes calls the container ready as soon as it starts, before the engine has compiled.
3. No other container mounts the compile cache volume. Init containers, sidecars and ephemeral containers count.
4. The pod does not set `shareProcessNamespace` or `hostPID`. A container that shares the engine's process namespace can reach the engine's files without a mount.

A pod that fails one of them gets the volume and no gate. It is never captured, and its result is `skipped` with the reason. A pod whose image holds no digest also never finds a tree, because the image string is in the key.

The controller sets the gate to True exactly once for each gated pod.

- **With an answer.** When `ContainersReady` is True and no container has restarted, the controller writes a request into the node's `NodeCache.spec.captures`. The agent answers in `NodeCache.status.captures`. The controller records the result and opens the gate.
- **Without a capture, after 30 s.** The 30 s count from the `lastTransitionTime` of `ContainersReady`, which the API server holds, so a restarted controller computes the same deadline. The result is `timeout`.
- **Without a capture, at once.** This happens when a container has restarted, when the two pod keys differ, when the pod has an ephemeral container, or when the namespace is no longer opted in.

Why 30 s:

- **The copy is not the wait.** CC0 timed a capture, with a sha256 and a sync of each file and directory, at 0.18 s for Qwen2.5's 14 MiB in 428 files and 0.20 s for Qwen3's 30 MiB, on the node's NVMe. The rest of the wait is the controller's and the agent's round trips through the API server.
- **A restart of the agent fits inside it.** The request is in the spec and the volume is on disk, so a new agent pod picks the request up.
- **It is less than a third of the start it delays.** Only a start that found no tree is captured, and that start already takes 104 s.

**When no controller runs, a gated pod stays not Ready.** The controller enforces the timeout, so nothing opens the gate while every replica is down. A controller that returns after the deadline opens the gate at once. This is the reason the feature is opt-in. The webhook already has `failurePolicy: Fail`, so a pod that names a model is not admitted while no replica answers. The gate adds the pods that were admitted before the outage and became ready during it. The chart runs two controller replicas, and only the leader opens gates, so a change of leader delays a gate by the time the lease takes to move.

### When a capture counts

The agent captures the pod's volume when all of these hold.

1. The request's namespace, service account, revision and pod key equal what the agent recorded from the kubelet when it mounted the volume.
2. The pod started empty. A pod that started from a tree gets the stale check instead.
3. The volume holds only directories and regular files. One symlink, device, socket, FIFO or setuid file refuses the whole capture.
4. The volume holds at least one non-empty file other than `*.lock`, at most 4096 files and 4096 directories, and no path longer than 1024 bytes. Its files' sizes add up to no more than its filesystem holds, which a sparse file could otherwise exceed.
5. No file changed while the agent copied it, and no directory changed while the agent listed it.

The controller adds the entry when the agent answers `Done`. If another pod's tree for the same scope and key was listed first, the controller keeps the first, and the agent deletes the second.

| Result | Meaning |
|---|---|
| `hit` | The pod started from a tree and wrote no new file. |
| `stale` | The pod started from a tree and wrote new files. The tree is deleted. |
| `captured` | The pod started empty, and its tree is now listed. |
| `miss` | The pod started empty, and another pod's tree was listed first. |
| `refused` | The controller or the agent refused, with the reason. |
| `timeout` | No answer came within 30 s. |
| `skipped` | The pod could not be captured, with the reason. It had no gate. |

The controller writes the result into the pod's `modelwarm.io/coldstart` annotation, into the reason of the gate's condition, and into `modelwarm_compile_cache_starts_total{namespace,cache,result}`.

### How the agent reads the volume

- **The agent takes three subtrees.** They are `vllm/torch_compile_cache`, `vllm/modelinfos` and `triton`, one list in the agent for every volume, because the agent cannot tell a volume's engine and vLLM is the only engine the webhook knows. A second engine brings its own list, and its volumes need the engine in their attributes. The stale check looks at the same three.
- **The agent trusts no path.** The pod is still running and may write during the capture. The agent opens every path one name at a time, with `openat` and `O_NOFOLLOW` relative to a descriptor of the directory above, from the volume's root down. It then checks the file type on the open descriptor. For a name read from a directory, which holds no slash, this resolves as `openat2` with `RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS` would, and it builds on every system, so the walk's tests run off Linux. Nothing stops the walk at a mount point, as `RESOLVE_NO_XDEV` would: a mount the pod makes in its volume stays in the pod's mount namespace unless the pod is privileged.
- **The agent hashes each file while it copies it.** It compares the file's size and modification time before and after. A file that the pod changed in between refuses the capture.
- **A capture is never resumed.** Its source may be gone. On every pass, the agent deletes a tree without its completion marker and the temporary directory of a capture that a crash cut short.

## Trust and security

A compile cache is code. This section states who can make a pod run what.

### Prerequisite: an agent writes only its own node's status

Today the `modelwarm-agent` ClusterRole gives every agent `update` and `patch` on `nodecaches/status` for every node (`charts/modelwarm/templates/agent.yaml`). Root on one GPU node holds that token. It could answer a capture request on another node's behalf.

A separate PR adds a ValidatingAdmissionPolicy that ties each write of `nodecaches/status` to the node of the token that makes it. The node name in the token's `authentication.kubernetes.io/node-name` field must equal the NodeCache's name. The `modelwarm-readers` policy already uses that field for reader pods (`node-namespace.yaml`).

This design depends on that policy. CC5a does not merge before it, and the table below assumes it.

### Rules

- **Only the controller writes entries and requests.** It writes an entry only from an answer to a request it made. It makes a request only to the agent of the node where the API server shows the pod, for a pod whose namespace, service account and key it read from the API server.
- **The agent takes the scope from the kubelet.** It records the namespace and service account of the mount call beside the volume. A request that names another scope is refused.
- **The scope is part of the tree's name.** A tree is named `cc-<32 hex>`, the hash of its namespace, service account, revision, engine, pod key, GPU models, driver major version and manifest digest. At mount the agent computes the name again, from the kubelet's namespace and service account, the volume's attributes, its own GPU and driver, and the entry's digest. It copies the tree only if the computed name is the entry's name and the tree's marker holds that digest. An entry that lies about a scope therefore names a tree that does not exist.
- **A read-write volume needs the namespace's opt-in.** The agent mounts one only if `NodeCache.spec` lists the pod's namespace for that revision. A namespace with a `ModelCache` and no opt-in gets `PermissionDenied`, as a namespace without the model does today.
- **The volume has a hard cap.** It is a filesystem of 1 GiB that the kernel enforces. A write past it fails in that pod alone. CC0 measured trees of 14 and 30 MiB. vLLM does not survive a full volume: `ENOSPC` during the compile fails the engine, so a cap must hold every tree the engine writes.
- **No tree is writable by a pod.** A tree is never mounted. The pod gets a copy, in its own filesystem, so no link can reach the tree.
- **The volume is `nosuid` and `nodev`.** It is not `noexec`, because the engine may load compiled libraries from it.

### What each attacker can do

| Attacker | Result |
|---|---|
| A pod in namespace A, against pods in namespace B | Nothing. No path leads from A's trees to B's pods, even for the same model, image and GPU. |
| A pod, against another service account in its namespace | Nothing, for the same reason. |
| A hand-written volume with a forged key | It reads only its own scope's trees. It is never captured and cannot make a tree stale, because the controller's key does not match. |
| A hand-written read-write volume in a namespace that did not opt in | The mount is refused. |
| Someone who can create pods in an opted-in namespace with a service account | They can publish a tree that later pods of that scope and key load on that node. They could already run any code as that service account, so they gain persistence on that node and nothing else. |
| The same person, against the node's disk | Each of their running pods can hold 1 GiB, and their namespace can hold 8 trees on a node. The kubelet does not count either against an `ephemeral-storage` limit. |
| An engine taken over during its start, before the capture | **The takeover outlives the pod.** The tree carries it to every later pod of that scope and key on that node. This is the main cost of the design. |
| Another container in the pod, or one that shares the engine's process namespace | The pod is not captured. |
| A client that reaches the pod's IP before the pod is Ready | The gate stops Services, not a direct connection. If that request takes the engine over, the row on a takeover applies. A NetworkPolicy is the control. |
| A compromised agent or node | It controls every pod on its own node, as it does today. It reaches no other node. No tree leaves a node, and the status policy stops it from answering for another node. |

### What the gate does not close

- **A direct connection.** See the table.
- **The probe itself.** The kubelet's readiness probe is a request to the engine, and it arrives before the capture.
- **A probe that passes too early.** A probe that succeeds before the engine compiled gives a tree with little in it. The next pod compiles, and the stale rule deletes the tree.
- **The time between the probe and the copy.** The engine is idle then and takes no Service traffic. It can still write, which is why a file that changes refuses the capture.

### Switches

- **A tenant opts in.** `ModelCache.spec.compileCache` defaults to `None`. Sharing code between pods, and waiting on the controller for Ready, are changes a namespace owner should choose.
- **An operator can forbid it.** The chart's `compileCache.enabled` turns the feature off for the cluster. `compileCache.volumeBytes` and `compileCache.captureTimeout` set the cap and the timeout.
- **Opting out is the remedy.** Setting `compileCache: None` removes every tree of that namespace and revision from every node. Each entry records the pod and the time of its capture.

## Data shapes

### Objects

```yaml
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
spec:
  compileCache: Capture          # None (default) | Capture
---
apiVersion: modelwarm.io/v1alpha1
kind: NodeCache                  # one per node, owned by its Node
spec:
  revisions:                     # written by placement, as today
    - name: hf-c30245698e321974
      authorizedNamespaces: [team-a, team-b]
      compileNamespaces: [team-a]       # new: the namespaces that opted in for this revision
  captures:                      # written by the compile reconciler, one per pod that waits at its gate
    - {podUID: ..., namespace: team-a, serviceAccount: default, revision: hf-c30245698e321974, podKey: sha256:...}
  compileCaches:                 # written by the compile reconciler: the trees this node may hand out
    - name: cc-5d0c1e7a9b3f4a21c08e7f6a5b4d3c2e
      namespace: team-a
      serviceAccount: default
      revision: hf-c30245698e321974
      podKey: sha256:...
      manifestDigest: sha256:...  # digest of the canonical file list
      files: 212
      bytes: 48211003
      capturedFrom: {pod: qwen-7d9f, at: ...}
status:
  gpu: {models: ["NVIDIA A10G"], driverMajor: "570"}
  compileCaches:
    - {name: cc-5d0c1e7a9b3f4a21c08e7f6a5b4d3c2e, phase: Ready, bytes: 48211003}   # Ready | Missing
  captures:                      # phase: Done | Refused | Failed
    - {podUID: ..., phase: Done, seed: "", newFiles: 212, name: cc-5d0c1e7a9b3f4a21c08e7f6a5b4d3c2e, manifestDigest: sha256:..., files: 212, bytes: 48211003}
```

- **No new kind.** The first draft had a cluster-scoped `CompileCache`. A tree now belongs to one node, so its state is two lists in that node's `NodeCache`. The plan's rule is that per-node state lives in `NodeCache` and that no object exists per model and node ([PLAN.md](../PLAN.md), Core data shapes). A `NodeCache` is owned by its Node, so the entries of a node that goes are deleted with it, and no dead object stays behind. The kind returns when a tree can leave its node.
- **An entry never changes.** A new capture is a new entry with a new name.
- **Each row keeps one writer.** The controller writes the spec, and the agent writes the status.
- **No count on `ModelCache.status` in version 1.** A tenant reads the result on the pod.
- **The sizes and names in the example are invented.**

### On the node

```
/var/lib/modelwarm/
  blobs/ revisions/ tmp/           the store, unchanged
  compile/cc-<32 hex>/tree/...     a captured tree, plain files, never mounted
  compile/cc-<32 hex>/manifest     the canonical file list, which the stale check reads
  compile/cc-<32 hex>/.complete    the manifest digest, written last
  scratch/<pod UID>/volume.img     a sparse 1 GiB file that holds the pod's filesystem
  scratch/<pod UID>/pod            the scope, revision, key and mount target, as the kubelet gave them
  scratch/<pod UID>/seed           the name of the tree that was copied in, empty on a miss
```

- **The volume is a file mounted through a loop device.** The agent makes a sparse file of the cap's size, formats it as ext4 without a journal, and mounts it through a loop device that the kernel releases at the last unmount. A sparse file uses only the disk that the pod writes.
- **Why not a project quota.** A quota needs the store's filesystem to be mounted with project quotas on. XFS takes that option only at mount time, and ext4 needs a feature that is set while the filesystem is unmounted. The chart controls neither, and a kind node has neither, so CI could not test it.
- **Why not tmpfs.** A tmpfs is one mount call and needs no cleanup. Its pages are charged to the cgroup that writes them and cannot be dropped. The agent writes the copy, so every running pod's tree would count against the agent's 512 MiB limit. [0001](0001-warm-the-start-path.md) met the same rule for page cache and moved the reads to another pod. The tree would also sit in node RAM for the pod's life.
- **What the loop device costs.** The agent image gains `mke2fs`, so it is no longer the static image. The agent must find and release loop devices. CC3 measures the mount time.
- **A copy, not an overlay.** vLLM must write on every start, so the pod's view must be writable. An overlay mount gives that without a copy. It also makes removal of a tree wait for pods and cannot hold a hard cap of its own. A copy costs the tree's size once per start.
- **The copy is private, so its modes are open.** The agent makes directories and files writable by any user, because the engine may not run as root and the driver's `fsGroupPolicy` is `None`. Only one pod mounts the volume.
- **The copy is not synced.** A crash loses a volume that no pod has started on. The publish runs again and starts over.
- **Disk is still the source of truth.** `pod` and `seed` are files, so an agent restart loses nothing. The agent deletes `scratch/<pod UID>` at unmount, and at start for volumes that no pod mounts.

### How a pod gets it

The webhook acts when the pod's `ModelCache` says `compileCache: Capture` and the pod has a known engine container.

- It adds a second inline volume, `csi: {driver: modelwarm.io, readOnly: false, volumeAttributes: {revision: <revision>, compileKey: <pod key>}}`, and mounts it at `/var/cache/modelwarm` in the engine container only.
- It sets `VLLM_CACHE_ROOT=/var/cache/modelwarm/vllm` and `TRITON_CACHE_DIR=/var/cache/modelwarm/triton` in that container. vLLM hashes neither variable.
- It adds the readiness gate if the pod can be captured.
- It does nothing if the container sets either variable itself, because the engine would then write elsewhere.
- It refuses a hand-written read-write `modelwarm.io` volume in a namespace that did not opt in. The driver's check is the one that cannot be bypassed.

A subpath of the model volume cannot do this. The model volume is one read-only mount that every pod of the revision shares.

The agent publishes the volume in this order.

1. **It looks at the mount table first.** If the target already holds this pod's volume, the call succeeds and changes nothing. The kubelet repeats a publish after a timeout and after an agent restart, and an engine may already be writing.
2. **It checks the opt-in.** The pod's namespace must be in `compileNamespaces` for the revision.
3. **It makes the volume.** It removes what an earlier attempt left in `scratch/<pod UID>`, and writes `pod`.
4. **It copies a tree in, if one matches.** The match is the name check in [Rules](#rules). The agent holds a shared lock on the tree while it copies, so several pods can copy one tree and a removal waits for them. It then writes `seed`. A tree that fails to copy loses its marker, so this publish fails, and the kubelet's retry starts empty.
5. **It mounts the volume** at the target, `nosuid` and `nodev`.

A miss is not an error. The pod gets an empty volume and compiles as it does today.

### What changes in existing code

Version 1 changes nothing in `internal/store`. The first draft said the same and was wrong, because it sent trees through `store.Ensure`. The review showed what that would take.

| What the code does today | What a tree in the store would need |
|---|---|
| The agent removes every directory under `revisions/` that `NodeCache.spec.revisions` does not name and no pod mounts (`decide` in `nodecache/decide.go`). | A second list of wanted names. Without it, a fresh capture is deleted before the controller lists it. |
| The collector deletes every blob with a link count of 1 (`collectGarbage` in `store.go`), at each removal and at each agent start. | Another home for the manifest. A manifest kept as a blob has one link. |
| `Ensure` makes each blob durable with two file syncs and two directory syncs (`startBlob`, `fetchChunk` and `commitBlob` in `ensure.go`). | An import path with fewer syncs. A tree of 4096 files needs about 16,000 today. |
| A revision has one exclusive lock (`keyedMutex` in `keyed.go`). | A shared mode, so that several pods can copy one tree. |
| `source/dir` opens paths with `os.Open`, which follows links. | A reader that follows none. |

So a tree is a plain directory under `compile/`, written and read by a new package in the agent. It shares the store's filesystem and nothing else.

- **The writer syncs each file once and each directory once.** It copies into a temporary directory, renames it to the tree's name, and writes the marker last. The name is known only after every file is hashed.
- **The cost is duplicate files.** Two trees with equal files store them twice. A namespace holds at most 8 trees on a node, so the waste is bounded.
- **The agent keeps a tree while an entry names it, or while the request that made it is in the spec.** The controller removes a request only after the entry is in the spec, or after it has decided against the tree. Every other tree under `compile/` is deleted.

The other changes:

- **`spec.captures` and `spec.compileCaches` get their own field manager, `modelwarm-compile`.** Placement applies `spec.revisions` as `modelwarm-placement` (`placement/reconciler.go`). One manager that applied the spec without the new lists would delete them. Placement gains `compileNamespaces`, which it derives as it derives `authorizedNamespaces`.
- **The agent keeps one status writer.** The status goes out as one merge patch of the whole struct (`nodecache/reconciler.go`). `decide` gains the three new status fields. A second writer in the agent would overwrite the first.
- **The controller reads the pod from the API server at capture.** The cold-start reconciler's pod cache drops container specs and volumes (`trim`), and the pod key needs both. The controller already may read pods and patch `pods/status`.
- **The webhook gets `reinvocationPolicy: IfNeeded`** in `charts/modelwarm/templates/webhook.yaml`. Its mutation already gives the same result when it runs twice.
- **The driver stops refusing every read-write request** (`publish` in `csi/server.go`), and takes the path above for a volume with a `compileKey`.

## Invalidation and cleanup

- **A changed field is a new key.** A new image digest, argument, variable, mount, revision, service account, GPU model or driver major version selects another tree or none.
- **A key miss.** The pod compiles as today, and is captured when its containers are ready.
- **The controller removes an entry in four cases.**
  - **Opt-out or revision gone.** The entry's namespace is no longer in `compileNamespaces` for its revision on that node. This covers a `ModelCache` that was deleted, set to `None` or moved to another revision, a namespace that lost access to the model, and a revision that left the node.
  - **Missing.** The agent reports the tree `Missing`. This covers a wiped disk and a changed driver major version.
  - **Stale.** A pod that started from it wrote new files.
  - **Over the cap.** A ninth tree for one namespace on one node removes the entry with the oldest capture time. The cap bounds what one namespace can make the node keep, and it removes old images and old flags without a record of when a tree was last used.
- **A node that goes takes its entries with it.** Its `NodeCache` is owned by the Node.
- **Nodes follow the spec.** The agent deletes a tree whose entry leaves the spec. No pod holds a tree open, so the removal waits only for a copy in progress.
- **A pod that was admitted before an opt-out and is mounted after it fails its mount.** The message says so. Deleting the pod lets its controller create one without the volume.

## Measurement

New arms in `hack/baseline/run.sh`, on the baseline's node class, model and flags, with the page cache dropped before each run. The baseline pod has a readiness probe with a period of 1 s.

| Arm | Setup | Pass mark |
|---|---|---|
| k0 | Arm j with `compileCache: Capture` and an image pinned by digest, no tree on the node. The pod that is captured. The tree is removed before each run. | `ContainersReady` within 1 s of arm j's Ready, so the volume does not slow the engine. Ready at most 2 s after `ContainersReady`, which is the capture. |
| k | Arm k0 again, after the capture. | Median 91 s or less, and at least 13 s better than arm j. Ready at most 1 s after `ContainersReady`. |

- **Where 91 s comes from.** Arm f against arm b saved 15.2 s of engine init and 16 s in total. Arm j is 104 s, so arm k should be about 89 s. Runs repeat within 1 to 3 s.
- **Where 2 s and 1 s come from.** CC0 timed the copy and its syncs at 0.18 s for this tree. The rest of the 2 s is the round trips of the request and the answer. 1 s is the resolution of Kubernetes timestamps.
- **CC0 already ran arm k by hand, once.** On gpu1, with the copy made by a script, Qwen2.5 started in 90 s on the kept tree against 105 s cold.
- **Arms j, k0 and k run in one session and alternate.** Arms j and b2 did not alternate in the MVP proof.
- **An arm k run that is not a `hit` is void.**

GPU runs needed:

1. **Probe, before any code, one g5.2xlarge, about 2 GPU-hours.** The checks are in CC0's row below.
2. **Arms j, k0 and k, 5 runs each, one node, about 1 GPU-hour.** Also the mount's p99 over 20 pods, with a mark of 1 s.

## PRs in landing order

The status policy in [Prerequisite](#prerequisite-an-agent-writes-only-its-own-nodes-status) is a separate PR. It lands before CC5a.

| PR | What lands | Verify |
|---|---|---|
| CC0 probe | `hack/baseline` only, written into `baseline.md`. Arm f with the cache root and Triton directory as designed. (1) Everything written under the cache root, by subdirectory: size, file count, file types. (2) What a second start on the kept tree writes. (3) What one inference request then adds. (4) The same three for the ahead-of-time path, with a model whose class vLLM implements itself, such as a Qwen3 model, and one run of Qwen2.5 with `--model-impl vllm` to record what that flag does. (5) A start as a non-root user in a PSA `restricted` namespace, on a tree copied with open modes. (6) The time to copy the tree with no sync, with one sync per file, and with one `syncfs`. (7) A start on a read-only tree with another model path. (8) A start on a volume too small for the tree. (9) `cache_key_factors.json` of two replicas of one Deployment. (10) Both `/proc/driver/nvidia` files from the agent container. | Each item under "CC0 settles" in [Unconfirmed](#unconfirmed) is settled, or this record is amended before CC1 |
| CC1 API | `ModelCache.spec.compileCache`, and the new `NodeCache` fields: `compileNamespaces`, `captures`, `compileCaches`, `status.gpu`. No new kind. `api.md` | envtest matrix of valid and invalid objects. `make crdcheck` |
| CC2 key, node class and opt-in | `internal/compilekey`: pure `PodKey`, the four capture conditions, and the tree name. The agent reports `status.gpu`. Placement writes `compileNamespaces` | Unit: one template gives one key, each changed field gives another, `valueFrom` counts by reference, CPU and memory change nothing. Live: the GPU node's `NodeCache` shows its model and driver major version |
| CC3 private volume | The driver's read-write volume: opt-in check, loop volume with the cap, mount table first, cleanup at unpublish and at start. The agent image gains `mke2fs` | Unit: publish and unpublish give the same result when repeated. kind e2e: a pod in a PSA `restricted` namespace writes to the volume, a write past the cap fails, a second pod does not see the write, a namespace without the opt-in is refused, `scratch/` is empty after the pods go, mounts survive an agent restart. Live: mount p99 |
| CC4 webhook (review-gated) | The volume, its mount and the two variables for a known engine, without the gate. `reinvocationPolicy: IfNeeded`. Chart `compileCache.enabled` and `volumeBytes` | Unit: golden pods, with and without the opt-in, with a container that sets `VLLM_CACHE_ROOT`, and admitted twice |
| CC5a agent capture | The agent's side: requests in the spec become answers in the status. The capture walk, the tree writer, the stale check, removal of trees no entry names. The copy of a tree into a new volume under a shared lock, and the `seed` file | Unit and kind, with requests written by hand: a tree appears with its marker, a file written during the copy refuses it, a symlink refuses it, a request with another scope is refused, an unlisted tree is deleted, a kill at any point leaves no tree with a marker and missing files |
| CC5b controller, gate and cleanup (review-gated) | The compile reconciler: requests, entries, the gate and its timeout, the four removal rules, the result on the pod, the metric. The webhook adds the gate. `ARCHITECTURE.md` sections 3, 6 and 8, the quickstart | kind e2e with a stand-in engine that writes files before its probe passes: pod 1 is captured and is Ready only after the answer, pod 2 starts with the files, a file written after the probe is not in the tree, a pod of another namespace or service account gets an empty volume, a hand-written key is not captured, a pod with a tag is skipped, with the agent stopped the gate opens after 30 s, turning the opt-in off removes the tree. GPU: arms j, k0 and k in `baseline.md` |

CC1 and CC2 can run in parallel after CC0. CC3 needs both. CC5a needs CC3. CC5b needs CC4 and CC5a. The gate lands in CC5b with the controller that opens it, so no build adds a gate that nothing opens. CC4 and CC5b change what an annotated pod looks like, so they wait for operator review, as PR8 did.

## Not in this design

- **Distribution between nodes.** Upload to a bucket, placement of trees with the revision's waves, and fetch on other nodes. It needs the status policy, a name for a tree that is not tied to one node, which is where a `CompileCache` kind returns, and an answer to what a node may trust from another node. A new node starts cold until then.
- **Replacing or merging a tree, and marking a key as unstable.** Version 1 deletes a stale tree and counts it.
- **A time-based expiry.** Version 1 bounds trees by count, so it writes no last-used time.
- **Capturing a pod whose image is a tag.** It needs the digest before the mount, and the kubelet pulls the image after it.
- **Sharing across namespaces.** A compile cache published by a platform team for every tenant needs a trust root that tenants accept, such as a signature. It waits for the signing work in Phase 5.
- **Other engines.** SGLang, TGI and TensorRT-LLM each need a row in the engine table and their own probe.
- **`startup_plan` and the FlashInfer autotune cache.** Both sit under the same root and need no new mechanism, only a measurement.

## What the review changed

| Finding | Change |
|---|---|
| 1. Any agent can write every NodeCache's status | The status policy is a prerequisite. The attacker table assumes it. The tree's name now carries its scope, so an agent refuses a tree it did not capture for that scope. Distribution is out of version 1. |
| 2. Without a mirror, the second node's capture was dropped | A tree belongs to one node and lives in that node's `NodeCache`. There is no `CompileCache` kind. A tree goes with its node, or when its agent reports it missing. |
| 3. Capture at Ready raced traffic and probe flaps | A readiness gate on pods that can be captured. A `readinessProbe` is required. The capture runs at `ContainersReady`, and the gate opens after it or after 30 s. |
| 4. Store integration | Trees do not go through `internal/store`, and the record names what that would have taken. The revision is in the entries and in the pod key. The new lists have their own field manager. A capture syncs each file once. |
| 5. Disk and key omissions | A read-write volume needs the namespace's opt-in. Each volume is a 1 GiB filesystem. A namespace holds at most 8 trees on a node. The pod key gains mounts, volumes and extended resources. Another container on the volume, or a shared process namespace, refuses the capture. The walk uses `openat2`. |
| 6. Tags, merging, webhook order, driver | Only a pod whose image holds a digest is captured. A hit that still compiles deletes the tree. `reinvocationPolicy: IfNeeded`, and the pod key is computed in two named places. The driver's major version is keyed. A shared lock and a mount-table check at publish. |
| 7. Scope | Version 1 is CC0 to CC5b. Distribution, replacement, the unstable mark and the expiry moved to [Not in this design](#not-in-this-design). CC0 has ten checks. |

The review's source checks changed the vLLM section. `transformed_code.py` and `vllm_compile_cache.py` are not in the baseline's tree. A kept start can write lock files and an empty directory. The count of hashed variables and the three rank and host variables are stated. One check went further than the review: Qwen2.5 cannot reach the ahead-of-time path through `--model-impl vllm`, so CC0 uses another model for it.

## What CC0 settled

CC0 ran on 20 Dec on one g5.2xlarge, with `vllm/vllm-openai:v0.35.0`, Qwen2.5-7B-Instruct and Qwen3-8B. [baseline.md](../baseline.md#compile-cache-probe-cc0-20-dec) has the runs, and `hack/baseline/results/cc0` the logs and diffs. Each item that CC0 was to settle:

- **The tree's size and file count, and what else vLLM writes under its cache root.** Settled. 429 files and 14.0 MiB for Qwen2.5, 420 files and 29.5 MiB for Qwen3, directories and regular files only. Triton holds 393 files of each. The 1 GiB cap is over 30 times the larger tree and the 4096 file limit nearly 10 times. Under the root vLLM also writes `modelinfos/`, which this record now lists. Amended: FlashInfer's cache is under `HOME`, not under the root.
- **What a start on a kept tree writes.** Settled. Nothing under `torch_compile_cache` or `triton`, not even a lock file, as root and as uid 1000. Beside them, `modelinfos/<class>.json` and, on the ahead-of-time path, the empty `dummy_cache/`. Amended: the stale check stays on the captured subtrees. Amended again on 31 Dec: the `modelinfos` file was written because the kept tree left it out.
- **Whether a request adds files after the probe passes.** Settled. One request changed no file on the cold or the kept pod of either model. vLLM compiles its sampler kernels before Ready.
- **A read-only cache root fails a start.** Settled. A read-only root without the start's hash failed it with `EROFS` at `os.makedirs` after 82 s.
- **What vLLM does when its volume is full.** Settled. `ENOSPC` during the compile failed the engine, and the container exited 1. Amended: a cap must hold every tree.
- **The ahead-of-time path saves the trace.** Settled. On Qwen3-8B a kept tree skipped the 5.7 s trace and took the start from 108 s to 79 s, twice. `--model-impl=vllm` does not put Qwen2.5 on that path.
- **The engine accepts a tree it does not own.** Settled. Uid 1000 in a PSA `restricted` namespace hit a tree owned by root with directories `0777` and files `0666`.
- **The copy and sync times.** Settled. 0.18 s for Qwen2.5's tree with a sync per file and directory, 0.07 s with one `syncfs`, 0.06 s without a sync. Amended: arm k0's mark is 2 s, and the 30 s timeout is kept for an agent restart. A sync per file stays the design, because `syncfs` would also wait for a fetch's dirty pages on the same filesystem.
- **Replicas of one Deployment share a vLLM hash.** Settled. The two replicas of one Deployment in the two-node test ran on gpu1 and gpu2, both hashed to `4b32bde3a8`, and their `cache_key_factors.json` files are equal in all 2006 values.
- **The agent container can read `/proc/driver/nvidia`.** Settled. The privileged agent, with no GPU request, read `620.70.10` and `NVIDIA A10G` from the two files.
- **What the 7.5 s outside the compile phase is.** Settled. Triton compiling 27 of vLLM's own kernels on first use, which a kept tree holds. See [What the kept cache saved](#what-the-kept-cache-saved-in-the-baseline).
- **Triton's default directory in the image.** Settled. `/root/.triton/cache`, from Triton 3.8.0 in the image.
- **That vLLM overwrote `TORCHINDUCTOR_CACHE_DIR` in arm f.** Settled. A pod that set it got the directory created and left empty, and every Inductor file under `rank_0_0/inductor_cache`.

## What CC5a changed

The agent's side of capture, as built, differs from the text above in these ways. The text above is amended to match.

- **`openat` per name, not `openat2`.** Each name read from a directory is opened with `O_NOFOLLOW` relative to its parent, and its type checked on the descriptor. For such names this resolves as `RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS` would. It needs no Linux-only call, so the walk is tested on any system. There is no `RESOLVE_NO_XDEV` check.
- **One list of subtrees in the agent.** The agent cannot tell a volume's engine, so the subtrees are one list in `internal/agent/compile`, not a row of the webhook's engine table.
- **A tree also holds its `manifest`.** The canonical file list, whose digest the marker holds. The stale check reads it, and a tree whose list does not hash to its marker counts as unmarked.
- **Unmarked trees are deleted on every pass,** with the temporary directories of cut-short captures, not only at start. A tree is renamed to a temporary name before it is deleted, so a crash during a removal never leaves a marked tree with missing files.
- **A tree that fails to copy loses its marker.** Its entry turns `Missing`, the publish fails once, and the retry starts empty.
- **More refusals.** A directory that changes during the walk, files whose sizes add up to more than the volume's filesystem holds, more than 4096 directories, and a path longer than 1024 bytes. A volume whose only non-empty files are `*.lock` is refused, as the stale check ignores them.
- **A GPU that does not read.** The tree's name needs the node's GPU models and driver major version. While `/proc/driver/nvidia` does not read, the agent answers a new request `Failed` and keeps each entry's last phase, so a passing read error removes no tree.
- **A seeded pod whose tree is gone gets `Failed`.** Without the tree's file list the agent cannot count new files.

## What the inspection file changed

Before vLLM builds its configuration, it needs a few facts about the model's class, such as whether it supports LoRA. It starts a second Python process that imports the class to find out, and stores the answer in `modelinfos/<module>-<class>.json` (`inspect_model_cls` in `registry.py`, line 1207). The first version of this record left that file out of the tree, so every start paid for the second process.

- **What it costs.** On the GPU nodes the step took 11.1 to 11.3 s in the 27 runs of 30 Dec, with and without a compile cache tree, and 10.5 to 14.0 s in the earlier runs on a g5.2xlarge ([baseline](../baseline.md#where-engine-other-goes-31-dec)).
- **What the file saves.** On vLLM's CPU build, a start that has the file spends under 0.1 s there. On a GPU, on 1 Jan, the step fell from 12.2 s to 0.04 s and arm k from 90 s to 78 s.
- **When vLLM ignores it.** The file holds a hash of the source file of the class's module, or of every Python file of its package. If the hash differs, vLLM inspects the class and replaces the file. A captured pod names its image by digest, and the digest is in the pod key, so another image never gets the file.
- **It adds no new trust.** The file is JSON, but one field names a Python class that vLLM imports for some draft models (`speculator_config_class`). A pod that writes the file could choose that import. The same pod can already leave generated Python in the tree's Inductor cache, and the tree stays in one namespace and service account.
- **Trees captured before this change are replaced once.** The first start from such a tree writes the file, so it counts as `stale`. The next pod of that key starts empty and is captured with the file. The alternative was to leave the file out of the stale check. Old trees would then never gain it.
- **An engine that compiles nothing is now captured.** With `--enforce-eager`, the file alone makes a tree where the agent used to refuse the volume, if the engine compiled no kernels.

## What CC5b changed

The controller's side, as built, differs from the text above in these ways.

- **The cold-start reporter writes the result into the annotation and the metric.** The annotation is written once, and its absence is how the reporter knows a pod is due, so a second writer would suppress the breakdown. The compile reconciler writes only the condition. The reporter waits for it on a pod with the volume, and counts the metric when it writes the annotation, so a pod with no `modelwarm.io/cache`, whose volume is written by hand, is in no series. It reports and counts only a result the compile reconciler writes, on a pod with the volume, so a condition written by hand makes no series.
- **`skipped` is a condition too.** A pod with the volume and no gate gets the condition True with reason `Skipped` at `ContainersReady`, which does not change its Ready, so the reporter has one place to read every result.
- **Closing at once does not wait for `ContainersReady`.** A restart, a key mismatch or an ephemeral container known before it opens the gate as soon as the controller sees it.
- **An opt-out counts from `ContainersReady`.** Placement can list a namespace on a node after a pod is bound there, and the driver mounts the volume only once it does, so a pod is refused with `NotOptedIn` only once its containers are ready, or at once after its request is written.
- **A full node makes room from the namespace's own trees.** A capture that would make a 65th entry on a node, the most a `NodeCache` holds, removes the namespace's oldest entry, as the cap does. A namespace with no entry on the node gets `refused` with `NodeFull`, rather than removing another namespace's tree.
- **No pass removes a tree it listed.** The pod of such a tree is recorded `captured` in the same pass, so the cap and a full node make room only from entries listed before. A capture that finds no such entry of its namespace waits for the next pass.
- **A pass never lists a name it removed.** An entry never changes, and the API server refuses an apply that changes one. A pod whose answer names a listed tree that the agent reports `Missing` gets `refused` with `TreeMissing`. A pod whose answer names a tree that another pod found stale in the same pass waits, and the next pass lists the tree as a new entry.
- **A failed apply still opens gates.** A timeout and a closing rule need no entry, so they are recorded whatever the apply does. A result from an answer waits for the spec. A pass that changes neither list applies nothing.
- **A `Failed` answer is `refused`,** with the agent's message after `AgentFailed:`.
- **The reconciler runs with the compile cache off,** so pods admitted with the gate before an operator turned it off still open. It reads pods through the label `modelwarm.io/revision`, which the webhook sets with the gate. The webhook refuses a pod with the gate and without the label, since the controller would never see it.
- **It never creates a `NodeCache`.** On a node without one, no namespace is opted in, and a gated pod is refused once its containers are ready.
- **The webhook removes the gate** when the API server reinvokes it and the pod no longer qualifies, so the gate follows the volume and the capture conditions.
- **The timeout is a flag,** `--compile-capture-timeout`, which the chart sets from `compileCache.captureTimeout`.
- **A read-only volume is never the compile cache volume,** whatever its attributes, since the webhook and the driver take it for a model volume. Its mount counts in the pod key.
- **A crash can leave a refused pod's tree listed.** If the controller stops between the apply that lists a tree and the record of its pod's result, and a container of that pod restarts or an ephemeral container is added before the next pass, the pod is recorded `refused` while its tree stays listed. This is harmless. The capture was whole, and the next pod of its key starts from it.

## Unconfirmed

No GPU run has checked these.

CC0 cannot settle:

- **Other models, GPUs and vLLM versions.** CC0 runs two models on one A10G with one image. A layout or a size can differ elsewhere.
- **The driver version does not matter.** That needs two drivers. The major version is in the key in case it does.
- **MIG, several GPUs in one pod, and data-parallel ranks.** None is in the baseline.
- **Loop devices and `mke2fs` in the agent container, on the GPU node image and on kind.** Settled by CC3's e2e and by the 22 Dec run, where 40 such volumes mounted on the GPU node.
- **The time from `ContainersReady` to Ready through the real controller and agent.** Settled on 22 Dec: at most 1 s in 10 runs.
- **That a tree stays valid when native libraries change.** Nothing measures it. The digest rule is there so that it never has to hold.

## Sources

vLLM, tag `v0.35.0`:

- [`docs/design/torch_compile.md`](https://github.com/vllm-project/vllm/blob/v0.35.0/docs/design/torch_compile.md): the cache directory, copying it between deployments, `TRITON_CACHE_DIR`, `VLLM_DISABLE_COMPILE_CACHE`, CUDA graph capture.
- [`vllm/compilation/backends.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/compilation/backends.py#L1012-L1112): the four factor groups, the 10 character hash, `os.makedirs`, `cache_key_factors.json`. Lines 137 to 240 hold the index file, the three conditions on `use_aot_compile`, and the stale-index fallback.
- [`vllm/compilation/wrapper.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/compilation/wrapper.py#L250-L267): `transformed_code.py` is written under the debug dump path.
- [`vllm/compilation/decorators.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/compilation/decorators.py#L288-L344): loading the ahead-of-time file, the recompile on failure, `VLLM_FORCE_AOT_LOAD`, `disable_guard_check`. Lines 552 to 601 hold its directory and hash.
- [`vllm/compilation/caching.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/compilation/caching.py#L146-L180): `pickle.loads` of compiled graphs. Lines 38 to 61 hash the traced files, lines 321 to 326 unpickle the ahead-of-time file, lines 431 to 442 build the environment and config hashes, and lines 509 to 510 create `dummy_cache`.
- [`vllm/compilation/compiler_interface.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/compilation/compiler_interface.py#L27-L40): `TORCHINDUCTOR_CACHE_DIR` and `TRITON_CACHE_DIR`. Lines 185 to 205 take PyTorch's keys.
- [`vllm/envs.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/envs.py#L2528-L2686): `compile_factors` and its ignore list. Lines 404 to 417 hold the defaults of the cache switches. Lines 1605, 1866 and 2067 read the three rank and host variables.
- [`vllm/config/vllm.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/config/vllm.py#L561-L619), [`vllm/config/model.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/config/model.py#L492-L560), [`vllm/config/utils.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/config/utils.py#L389-L421): which config fields are hashed.
- [`vllm/model_executor/models/transformers/base.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/model_executor/models/transformers/base.py#L399-L404): `use_aot_compile=False`.
- [`vllm/model_executor/models/registry.py`](https://github.com/vllm-project/vllm/blob/v0.35.0/vllm/model_executor/models/registry.py#L820): `Qwen2ForCausalLM` on the Transformers backend. Line 204 has `Qwen3ForCausalLM` on vLLM's own class.
- [`requirements/cuda.txt`](https://github.com/vllm-project/vllm/blob/v0.35.0/requirements/cuda.txt): `torch==2.14.0`.

PyTorch and Triton:

- [`torch/_inductor/codecache.py`](https://github.com/pytorch/pytorch/blob/v2.14.0/torch/_inductor/codecache.py#L332-L359) at `v2.14.0`: `CacheBase.get_system` hashes the device name, the CUDA version and the Triton key. `get_lock_dir` at line 471 creates `locks/`. `torch_key` at line 984 hashes the torch version and sources.
- [Compile time caching in `torch.compile`](https://docs.pytorch.org/tutorials/recipes/torch_compile_caching_tutorial.html) and [its configuration](https://docs.pytorch.org/tutorials/recipes/torch_compile_caching_configuration_tutorial.html): `TORCHINDUCTOR_CACHE_DIR` and the caches under it. The pages are not versioned, so they may describe a later torch.
- [`python/triton/knobs.py`](https://github.com/triton-lang/triton/blob/main/python/triton/knobs.py) on `main`: `TRITON_CACHE_DIR`, default `~/.triton/cache`.

This repository: `hack/baseline/pod.yaml.tmpl` and `run.sh` for how arm f kept the cache, and `hack/baseline/results/{b-1,f-2,j-1}.log` for the timings and hashes above. The code that the changes touch is named where each change is described.
