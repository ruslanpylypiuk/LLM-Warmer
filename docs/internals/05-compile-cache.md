# 5. The compile cache

At the end of this page you know what the compile cache keeps, what decides whether two pods share a cached tree, how a pod gets a private volume, how the agent captures that volume before the pod takes traffic, what each result means, how tenants are kept apart, and how old trees are removed.

The compile cache is opt-in and off by default. It is merged, and the kind end-to-end test covers it with a stand-in engine. It has not yet been measured on a GPU as built. [Decision 0003](../decisions/0003-compile-cache.md) is the design record.

## What it keeps

vLLM compiles the model's graph and a set of GPU kernels during every start. In the baseline this compile phase took 22.3 s. vLLM writes the output to a cache directory inside the container, so the next pod starts with an empty directory and compiles again.

A probe measured what keeping that directory is worth. It used a hand-made copy of the directory, not the feature, and one run per case. A start of Qwen2.5-7B-Instruct went from 105 s to 90 s. The directory was 14.0 MiB in 429 files. [The baseline](../baseline.md#compile-cache-probe-cc0-20-dec) has the details.

In this guide a **tree** is one captured copy of that directory, stored on a node.

## Turning it on

Two switches must both be on. The cluster operator sets `compileCache.enabled: true` in the chart. The team sets `spec.compileCache: Capture` on its `ModelCache`.

Placement then lists `team-a` in the `compileNamespaces` of the `qwen` revision in each `NodeCache`, and sets the condition `CompileCache=True` on the cache.

## The private volume

For a pod that names an opted-in cache, the webhook adds a second CSI volume to the engine container. The engine container is the one whose image ModelWarm recognizes as an engine. Today that means vLLM.

| Change | Value |
|---|---|
| Volume | `modelwarm-compile-cache`, the same driver, read-write, with the attribute `compileKey` |
| Mount | `/var/cache/modelwarm` in the engine container only |
| Environment | `VLLM_CACHE_ROOT=/var/cache/modelwarm/vllm` and `TRITON_CACHE_DIR=/var/cache/modelwarm/triton` |
| Readiness gate | `modelwarm.io/compile-cache`, if the pod can be captured |

On the node, the agent creates a sparse file of 1 GiB under `scratch/<pod UID>` in the node store, makes an ext4 file system in it, and mounts it for the pod. The kernel enforces the size, so a pod that fills its volume affects only itself. No other pod ever mounts this volume. The agent deletes it when the pod goes away.

The agent also writes a small record next to the volume: the namespace and service account that the kubelet named in the mount call, the revision, and the key. The capture step uses this record.

## Keys

A tree is safe to reuse only when everything that shaped the compiled output is the same. ModelWarm hashes the inputs it can see. The code is in [internal/compilekey](../../internal/compilekey/key.go).

The **pod key** is a SHA-256 hash over the engine container as the API server stores it: the image, command, arguments, working directory, environment, mounts with their volume definitions, and limits for extended resources such as GPUs. CPU and memory are left out. The webhook computes the key at admission and writes it into the volume as `compileKey`. The controller computes it again from the stored pod before it asks for a capture.

The **tree name** is `cc-` followed by 32 hex digits. It is a hash over the namespace, the service account, the revision, the pod key, the node's GPU models, the major version of the NVIDIA driver, and the checksum of the tree's content.

So two pods share a tree only on the same node, in the same namespace, under the same service account, with the same model and an identical engine container. The replicas of a Deployment meet this. A pod with one changed argument does not, and it starts with an empty volume.

## Seeding

When the agent mounts the volume, it looks in `NodeCache.spec.compileCaches` for an entry with the pod's namespace, service account, revision and key. If it finds one, it computes the tree name again from its own facts: the scope the kubelet gave, the volume's attributes, its own GPU and driver, and the entry's checksum. It copies the tree into the volume only if the computed name equals the entry's name and the tree on disk carries that checksum.

The pod gets a copy. A tree is never mounted into a pod, so nothing a pod does can change a tree.

## Capture and the readiness gate

A pod that starts with an empty volume compiles, and its volume then holds a fresh tree. The agent copies it into the node store after the engine has compiled and before the pod takes traffic. A readiness gate gives that window. A readiness gate is an extra condition, named in the pod spec, that must be True before Kubernetes counts the pod as Ready. Until then no Service sends it requests.

The compile reconciler in [internal/controller/compile](../../internal/controller/compile/decide.go) drives the capture.

1. The pod's containers become ready. The engine has passed its readiness probe, so it has compiled.
2. The controller writes a request into `NodeCache.spec.captures` on the pod's node. The request holds the pod's UID and the key.
3. The agent compares the request with the record it wrote at mount. If the namespace, service account, revision or key differ, it refuses.
4. The agent walks three subtrees of the volume: `vllm/torch_compile_cache`, `vllm/modelinfos`, where vLLM keeps what it learned about the model's class, and `triton`. It copies them into a temporary directory in the node store, syncs every file and directory, renames the directory to its tree name, and writes a marker last. The code is in [internal/agent/compile](../../internal/agent/compile/compile.go).
5. The agent answers in `NodeCache.status.captures`.
6. The controller lists the tree in `NodeCache.spec.compileCaches`, then sets the pod's condition to True with the result as its reason. The pod becomes Ready.

If no answer arrives within 30 seconds of the containers becoming ready, the controller opens the gate with the result `timeout`. The deadline is computed from a timestamp that the API server holds, so a restarted controller arrives at the same deadline.

A pod gets the gate only if a capture can be trusted. Four conditions must hold: the image is pinned by digest, the engine container has a readiness probe, no other container mounts the volume, and the pod does not share a process namespace. A pod that fails one still gets the volume. It is never captured, and its result is `skipped`.

The reconciler's decision function gives each pod one position on every pass. The names in the diagram are the names in the code.

```mermaid
stateDiagram-v2
    [*] --> waiting
    waiting --> unrequested: containers ready
    unrequested --> requested: request written
    requested --> answered: agent answers
    requested --> timedOut: no answer in 30 s
    unrequested --> timedOut: no free request slot in 30 s
    waiting --> closeNow: a rule forbids capture
    requested --> closeNow: a rule forbids capture
    answered --> done: result recorded
    timedOut --> done: timeout recorded
    closeNow --> done: refused or skipped recorded
    done --> [*]: request dropped
```

Every step leaves its state in the API server, so a controller that crashes between two steps reads the same position back on its next pass. It neither captures twice nor records twice.

Only the controller opens gates. While no controller replica runs, a gated pod whose containers are ready stays not Ready. This is the main reason the feature is opt-in.

## Results

The result is the reason of the pod's condition `modelwarm.io/compile-cache`. The cold-start report includes it.

| Result | Meaning |
|---|---|
| `hit` | The pod started from a tree and wrote no new file |
| `captured` | The pod started empty, and its tree is now listed |
| `miss` | The pod started empty, and another pod's tree with the same key was listed first |
| `stale` | The pod started from a tree and still wrote new files, so the key missed an input. The controller removes the tree's entry |
| `refused` | The controller or the agent refused the capture. The message gives the reason |
| `timeout` | No answer came in time |
| `skipped` | The pod has no gate, so it is never captured |

## Isolation between tenants

Compiled code is executable. A tree written by one tenant must never reach another. [Decision 0003](../decisions/0003-compile-cache.md#trust-and-security) has the full threat table. The main rules are these.

- **The scope is in the name.** The namespace and the service account are hashed into the tree name, and the agent takes both from the kubelet. A tree never leaves its node, its namespace or its service account.
- **Only the controller writes requests and entries.** It owns `spec.captures` and `spec.compileCaches` through server-side apply, and lists a tree only from an answer to a request it made.
- **Unsafe files are refused.** The capture walk does not follow symbolic links. It refuses a tree that contains a link, a device, a socket, a pipe, or a file with the setuid or setgid bit.

## Cleanup

The controller removes an entry from `spec.compileCaches` in four cases: the namespace is no longer opted in, the agent reports the tree missing, a pod's result was `stale`, or a limit is reached. A namespace has at most 8 trees on a node and a node has at most 64. A new tree past a limit replaces the oldest tree of the same namespace. It never displaces another namespace's tree. If the node is full and the namespace has no tree there, the capture is `refused` with the reason `NodeFull`.

The agent deletes every tree on disk that no entry and no open request names. When it starts, it deletes the volume files that are no longer mounted. A crash during a capture leaves a temporary directory or a tree without a marker, and the same pruning removes both. [The compile crash test](../../internal/agent/compile/crash_test.go) kills a capturing process repeatedly to check this.

Next: [6. Code tour](06-code-tour.md) maps the packages and shows where to start a change.
