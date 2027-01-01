# ModelWarm plan: MVP first, built to scale

## Goal

ModelWarm is a Kubernetes-native layer that prepares model artifacts before an inference pod needs them. It decides which nodes should hold which model revision. It makes sure those nodes have the files, checks them, and tells the scheduler. It also measures where cold-start time goes.

It does not invent a new storage system. Bytes sit on node-local disk in the MVP, and later on peers, object storage, or OCI volumes. ModelWarm owns the coordination between artifacts, nodes, storage, and workloads, plus the evidence that this coordination saved time.

**MVP in one sentence.** You declare a `ModelCache` for a Hugging Face model. ModelWarm pins the revision, prefetches and verifies it on the matching nodes, and exposes it read-only to any pod that asks with one annotation. That pod is placed on a warm node and starts without downloading anything. A built-in tracer shows the cold-start breakdown before and after.

## Revision after Phase 0 (14 Dec 2026)

Phase 0 changed what the MVP must do. See [baseline.md](baseline.md) and [decisions/0001](decisions/0001-warm-the-start-path.md). These points and the landing order below override the PR sections further down wherever the two disagree. Those sections keep the detail (verify steps, edge cases) that still applies.

- **New goal.** Everything a start reads is in node RAM when the engine asks for it. "Starts without downloading" is no longer enough. The baseline to beat is in-region S3 with runai_streamer (120 s on g5.2xlarge), not a Hugging Face download (202 s).
- **PR3.** Adds the **regional mirror**: a one-shot controller Job copies a revision from origin to an in-region bucket and verifies checksums. `internal/source/s3` moves from Phase 3 into Phase 1. The agent (PR5) fetches from the mirror only. Since [0002](decisions/0002-origin-direct-by-default.md) the mirror is opt-in, and agents fetch from the origin by default.
- **PR4.** Adds `Warm(rev)` and `Resident(rev)`. The agent reports `diskReadBps` and `mirrorReadBps`, measured once at startup.
- **New PR7b, warm-on-mount.** `NodePublishVolume` starts a reader pod with no memory limit. It is a separate pod because page cache is charged to the cgroup that first reads it. Pass mark: arm h (104 s) or better.
- **The compile cache moves from Phase 4 to right after the MVP** (measured at 16 s). The **image-file warming experiment** goes there too (measured at 28 s).
- **PR10.** Passes at ≤ 104 s, and at least 15 s better than arm b, on the same node class.
- **The S3 streamer** stays as an opt-in fallback, per node pool, for when a warm cannot finish within the engine's lead time (large models on slow disks).

### Phase 1 landing order (current)

| PR | Status | What lands | Pass mark |
|---|---|---|---|
| PR0 scaffold | done | binaries, chart, Makefile, ECR images, k3s playground | both pods Running on the GPU cluster |
| PR1 tracer + baseline | done | `mwctl coldstart`, arms a–h | baseline.md |
| PR4 node store | done | `internal/manifest`, `internal/source{,/dir,/hf}`, `internal/store` with `Ensure`, `Scan`, `Path`, `Lock`, `Remove`, `Resident`, `Warm`; `hack/storefetch` | crash test converges over 200 kills; second fetch does no reads; checksums match HF |
| PR2 API types | done | `ModelCache` (+`spec.warm: None\|OnMount`), `ModelRevision` (+`status.mirror`), `NodeCache` (+`status.io`, `revisions[].residentBytes`) | invalid objects rejected by the API server |
| PR3a resolver | done | `internal/controller/modelcache`: `ModelCache` → shared `ModelRevision` named `hf-<16hex>`, per-namespace authorization (own token, 24 h recheck, revoke on 401/404), Pin, unreferenced-revision GC | live: two namespaces share one revision; gated repo without a token is Unauthorized; GC deletes the revision after the caches go |
| PR3b mirror | done | `internal/controller/mirror`: one Job per revision (`controller mirror`) copies origin to `s3://<bucket>/<prefix>/blobs/<alg>/<hex>`, verifying each digest before the object becomes visible; `internal/source/s3` (ranged reads, verified multipart puts); `ModelRevision.status.mirror` and the `Mirrored` condition | live: Qwen2.5-0.5B mirrored by an in-cluster Job, `Mirrored=True`, 7 blobs in the bucket; a second Job uploads nothing |
| PR5 agent | done | `internal/agent/nodecache`: the node's `NodeCache` spec drives `store.Ensure` from the mirror, one fetch goroutine per revision sharing `--workers` node-wide read slots, retry with backoff (10 s doubling to 5 min), status at most every 5 s while fetching; `store.DropPartials`, `Usage`, and a one-filesystem check in `Open`; disk and mirror probes; `NodeCache.spec.revisions[].credentialsSecret` removed; agent RBAC without Secrets | live, g5.2xlarge, Qwen2.5-7B-Instruct (15.24 GB): Fetching → Ready; agent pod killed at 9.5 GB, the next pod read only 5.16 GB from the mirror and reached Ready; a shard's sha256 on the node matches the manifest; removal from the spec deletes every blob |
| PR6 placement + labels | done; kwok perf box runs 29 Dec ([scale.md](scale.md)): the first found the controller OOMKilled at 1000 nodes at its default 256 MiB limit, and placement writing one at a time; after the fixes the controller stays up at 1000 nodes at that limit, through a restart and a rollout wave; steady-state writes and Node patches pass at every size; 60 s convergence passes at 100 nodes, on a quieter host, and is still missed at 300 and 1000, as the VM's API server is the limit | `internal/controller/placement`: pure `Plan(nodes, caches, revisions, nodeCaches, now) Changes`, one reconciler on one queue key, which reads the informer cache without copying it and sends up to `--placement-writes` (4) writes at once, each node's labels, taint and spec in that order, and the statuses after every node's; NodeCaches created and written by server-side apply, owned by their Node; waves of `maxConcurrentNodes`, where a node holds a slot only while it makes progress (not `NotReady`, cordoned, agentless for 5 min, or `Failed` once another node has the revision Ready), and new revisions only go to Ready, uncordoned nodes; free-space check; ready labels `rev.modelwarm.io/<revision>=ready` by SSA, capped at 16 (earliest Ready kept); warming taint removed by a JSON patch that tests the taint list; `ModelCache.status.nodes` and `Ready`; `ModelCache.status` split between two SSA field managers; agent DaemonSet tolerates the warming taint | live, k3s server node, Qwen2.5-0.5B: Resolved → Mirrored → NodeCache created by the controller → Fetching → Ready in 15 s, `nodes` 1/1, `Ready=True`, label set; the warming taint added during Fetching stayed until Ready and went in the same reconcile as the label; a taint on a node no cache targets went within 1 s; deleting the cache emptied the spec, removed the label, and the agent deleted the files; managedFields show `Resolved` and `Ready` owned by separate managers. **Two-node, 20 Dec, two g5.2xlarge, Qwen2.5-7B-Instruct, a Deployment of 2 replicas with one GPU each ([baseline.md](baseline.md#two-gpu-nodes-20-dec)):** a new node given the cache's label and the warming taint in one patch kept the taint while it fetched (141 s); the replica that fitted only there waited `Pending` on the taint, not deadlocked; the taint went 1 s after the fetch completed, the label came with it, and the replica scheduled and was Ready in 99 s, weight load 1.7 s, against 105 s on the warm node; only the two GPU nodes got the label. A taint added before any cache targets the node is removed at once, so a replica then lands on the node while it downloads and waits in `ContainerCreating` (548 s with the image pull, which the kubelet starts only after the mount) |
| PR7 CSI | done | `internal/agent/csi` in the agent: Identity and Node services on `/var/lib/kubelet/plugins/modelwarm.io/csi.sock`, driver `modelwarm.io`, inline ephemeral volumes only. `NodePublishVolume` checks the pod namespace against `NodeCache.spec` (PermissionDenied), then `.complete` under `store.Lock` (FailedPrecondition), refuses read-write requests, and attaches a clone of `revisions/<rev>` made read-only, nosuid and nodev before it is attached (`open_tree`, `mount_setattr`, `move_mount`). `inUse` comes from mountinfo on every pass; `store.Remove` takes a guard run under the revision lock, so a mounted revision is kept and reported until the last unmount. `Warmer.OnPublish` seam for PR7b, no-op. Chart: `CSIDriver`, node-driver-registrar sidecar, privileged agent | live, k3s server node, Qwen2.5-0.5B: a busybox pod in a PSA `restricted` namespace lists the 7 files, `sha256sum` of model.safetensors matches the manifest, writes fail with EROFS, `inUse` 1 and still 1 after an agent restart; a pod in a namespace without a cache gets `PermissionDenied`; deleting the cache kept the files with `inUse` 1 and the agent removed them in the second the pod's volume was unpublished. 20 sequential pods: `NodePublishVolume` p99 7.0 ms; pod create to Running p99 1.47 s against 1.45 s for the same pod with an emptyDir |
| PR7b warm-on-mount | done | `internal/agent/warm`: `OnPublish` starts reader pod `mw-warm-<rev>-<node hash>` (agent image, `agent warm --dir`, read-only hostPath of the revision, `nodeName`, no memory limit, tolerates all taints, `activeDeadlineSeconds` 1 h, owned by the agent pod) unless the entry says `warm: None`, a reader runs, or ≥ 95% is resident; finished readers are deleted, logged and reported as a `Warmed`/`WarmFailed` Event on the NodeCache, and `residentBytes` refreshed at once. Policy plumbing: placement writes `NodeCache.spec.revisions[].warm` (OnMount if any cache placing the revision on the node asks). Agent Role: pods in its own namespace; events | live, g5.2xlarge, Qwen2.5-7B-Instruct, page cache dropped, 3 runs each: **arm i 104 s (104–104), weight load 1.8 s**; arm i0 (`warm: None`) 147 s, 45.3 s, as arm c. The reader reads 15.24 GB in 45.0 s (disk cap) and finishes 8.6–10.5 s before vLLM's first shard read; three concurrent mounts start one reader; `residentBytes` 10.16 GB mid-warm, 15.24 GB 3 s after |
| PR7c origin-direct | done | [0002](decisions/0002-origin-direct-by-default.md): the mirror is opt-in (`--mirror-bucket`). Placement writes the controller's mode into each entry as `NodeCache.spec.revisions[].source: Origin\|Mirror`, and the agent fetches from where the entry says: a `Mirror` entry never reads the origin, and a running fetch whose entry changes source is cancelled. `ModelRevision.status.origin` gates direct placement. Gated repos: the token is copied to `mw-cred-<rev>` (owned by the revision, updated when it changes, rechecked every 10 min) and named in `credentialsSecret`; the agent gets Secrets in its own namespace, in direct mode only. `Retry-After` is honoured. `--hf-endpoint` on the agent. A mode switch keeps what nodes hold | live, k3s server node, Qwen2.5-0.5B: direct mode makes no Job and no Secret, Hugging Face to node 39.5–43.7 MB/s over 3 runs (create to Ready about 25 s), busybox `sha256sum` matches the manifest; mirror on: Pending until `Mirrored=True` (28 s, Job 47 MB/s), then S3 to node 68.1 MB/s, `sha256sum` matches; the agent may get Secrets in its namespace but not list or watch them, nor get them elsewhere |
| CI gates | done | `.github/workflows/ci.yaml`: `check`, `race`, `lint`, `vuln`, `secrets`, `crdcheck` and `e2e` (both on kind), all required to merge into `main`. Changes land through PRs. `e2e` came with PR8 and became required on 19 Dec, after passing on every PR since #5 | all seven jobs green on the PR |
| PR8 webhook | done | `internal/webhook`: `modelwarm.io/cache` and `modelwarm.io/mount-path` become the volume, mounts, env, node selector, preferred ready label and revision label; every `modelwarm.io` volume is checked against `authorizedNamespaces`; a self-issued certificate kept in a Secret. `hack/e2e`: kind e2e job | CI `e2e` on kind: a Deployment goes from 1 to 3 replicas on the one labelled worker, the weights match their sha256 and are read-only; unknown cache and other namespace refused; with the controller down only pods that use a model are refused. vLLM on a GPU is checked in PR10 |
| PR9 metrics | done | `internal/controller/coldstart`: each pod with a model gets `modelwarm.io/coldstart` once it is Ready, written once through `pods/status`, then counted in `modelwarm_coldstart_seconds` and `_phase_seconds` per cache; restarted pods, and those first seen an hour after their engine started, get a reason instead of a number. The tracer's event and log reads are shared with `mwctl` (`internal/coldstart/collect`). `coldstart.readLogs: false` drops the cluster-wide log right. `ModelCache.status.readyAt`, the source of `modelwarm_cache_time_to_ready_seconds`. Metrics on both binaries, optional PodMonitor and Grafana dashboard. No `model-mount` phase: nothing records it ([ARCHITECTURE](ARCHITECTURE.md) section 7) | CI `e2e` on kind: three pods annotated, each total equal to creation to Ready; the controller counts 3, the agent 3 mounts and the fetched bytes; after a controller restart only a new pod is counted. vLLM engine phases on a GPU are checked in PR10 |
| Node namespace + readyz | done | The agent's pod and Secret rights move from the release namespace, which holds the controller's service account and the webhook's CA key, to `<release namespace>-node`, which the chart creates for the readers and the nodes' token copies alone. Pod Security there is `privileged` for the reader's hostPath, and the ValidatingAdmissionPolicy `modelwarm-readers` admits from the agent only readers on its own node. Readers have no owner; the agent deletes its node's finished ones. The controller copies the nodes' tokens there (`--node-namespace`) and deletes copies left in the other namespace. Controller `/readyz` waits for the informer caches, so a starting replica is not in the webhook Service before its reads can answer. `hack/chartcheck` renders the chart and checks the agent's rights | CI `e2e` on kind: the agent may create pods and get Secrets only in the node namespace; with a token bound to the agent's pod, a reader on its own node is admitted and one on another node, in the host PID namespace, privileged, or of the node's root is refused; after the page cache is dropped, a mount starts a reader in the node namespace that the agent reports as `Warmed` and deletes |
| PR10 MVP proof | done; v0.1.0 released on 19 Dec 2026 | e2e, benchmark, release workflow, quickstart | ≤ 104 s and ≥ 15 s better than arm b, same node class. **Measured 16 Dec with the annotation alone: median 104 s (5 runs, 104–105), 15 s better than arm b rerun right after them (3 runs, 118–119) ([baseline.md](baseline.md)).** At the mark, with no margin. **Rerun 20 Dec with `main` at `d22d962`: median 105 s (5 runs, 105–106), 15 s better than arm b right after them (3 runs, 119–120) ([baseline.md](baseline.md#arms-j-and-b-again-20-dec)).** It misses 104 s by 1 s, the resolution of the measurement: vLLM's own phases equal 16 Dec's within 0.2 s, and the second is in timestamp truncation and the readiness probe's phase. No margin either day; vLLM's own start (103 s) limits it. Release: a `v*` tag runs `.github/workflows/release.yaml`, which checks the tag against the chart's version and appVersion, then publishes the controller and agent images for amd64 and arm64 and the chart (OCI) to ghcr.io, and mwctl for linux and darwin as a GitHub release. [quickstart.md](quickstart.md) goes from install to a pod with a warm model. The chart is at 0.1.0 |

Mirror throughput: the Job streams each file from the origin as one request, so a revision takes as long as its largest file at single-stream speed. Measured on the playground server (t3.large): 50 MB/s for Qwen2.5-0.5B's 988 MB weights, the same as `curl` of that file (49–53 MB/s). Parallel ranged reads per file, as the node store does, are the next step if mirroring large models is too slow.

Agent throughput, measured live on g5.2xlarge with Qwen2.5-7B-Instruct:

- **Mirror to NVMe** downloads at 147–156 MB/s, then verifies for 33 s. The disk's write cap explains this: `fio` with direct I/O writes 166–175 MB/s at queue depth 1 or 32. Fetching is bound by NVMe writes, not by S3. An uninterrupted 15.24 GB fetch takes about 130 s.
- **`diskReadBps` = 325 MB/s.** That matches `fio` (335–383 MB/s) and the Phase 0 number (345 MB/s). The first version of the probe read 1 GiB once and reported 466–768 MB/s over 3 starts. `fio` showed why: after an idle spell, the device reads the first GiB or so at up to 770 MB/s, then sustains about 340 MB/s. The probe now re-reads its file for 8 s and reports the last pass.
- **`mirrorReadBps` = 522–679 MB/s** over 3 agent starts: 512 MiB as 8 concurrent ranged reads, about 1 s per measurement, so the number varies. S3 is not the bottleneck either way.
- **`residentBytes` = 0.99 GB right after the fetch.** That is page cache charged to the agent pod (512 MiB limit) and to the killed pod, as decision 0001 predicts. Warming belongs to PR7b's reader pod.
- **Mirror Job**: 15.24 GB from Hugging Face in 359 s (42 MB/s), on the GPU node.

Gated repos: the HF model API returns 200 and the full file list without a token. File downloads return 401 (`X-Error-Code: GatedRepo`), but anyone can download `README.md` and `LICENSE`. So for a gated repo `hf.Resolve` also reads the first byte of the repo's largest LFS file, or of every file of the manifest when the repo has no LFS file. PR3's per-namespace authorization must rely on that read, not on the API call.

Store change from the original PR4 text: chunks are written in place into one preallocated `tmp/<blob>/data` file with per-chunk `.done` markers, then hashed in one sequential pass. Concatenating `.part` files would double the writes on a disk that only does 345 MB/s.

Directly after PR10: compile cache (measured 16 s), then the image-file warming experiment (measured 28 s).

### Compile cache (after v0.1.0)

Designed in [decisions/0003](decisions/0003-compile-cache.md), which replaces the Phase 4 sketch below and was revised after an adversarial review on 19 Dec. vLLM keeps its own cache key. ModelWarm gives each opted-in pod a private writable volume with a hard cap of 1 GiB, and copies into it a tree that was captured on the same node. The tree is picked by namespace, service account, model revision, the engine container's spec, and the node's GPU model and driver major version. The agent captures when the pod's containers are ready, behind a readiness gate, and only from a pod whose image is pinned by digest. In version 1 a compile cache never leaves its node, its namespace or its service account. There is no `CompileCache` kind, and the state is in `NodeCache`.

A separate PR is a prerequisite of CC5a. It adds a ValidatingAdmissionPolicy that lets an agent write only its own node's `nodecaches/status`.

| PR | Status | What lands | Pass mark |
|---|---|---|---|
| CC0 probe | done | `hack/baseline` only: arm f with the cache root as designed, everything written under the root, what a second start and one request add, the ahead-of-time path on a model that has its own vLLM class, a non-root start under PSA `restricted`, copy and sync times, a read-only tree, a full volume, two replicas' cache factors | every item under "CC0 settles" in 0003 is settled, or 0003 is amended |
| CC1 API | done | `ModelCache.spec.compileCache: None\|Capture`, `NodeCache` `compileNamespaces`, `captures`, `compileCaches` and `status.gpu`; `api.md` | invalid objects rejected by the API server |
| CC2 key, node class and opt-in | code done; live GPU check open | `internal/compilekey` (pure): pod key, capture conditions, tree name; the agent reports the GPU model and driver major version; placement writes `compileNamespaces`, at most 8 per revision (namespaces nodes already list first, then the earliest cache, then name), and the `CompileCache` condition on each cache that opts in | one template gives one key and each changed field another; the GPU node's `NodeCache` shows its model and driver |
| CC3 private volume | done; live mount p99 0.071 s over 20 pods | read-write CSI volume for a `compileKey` volume: mount table first, opt-in check against `compileNamespaces`, a sparse ext4 file of `--compile-volume-bytes` under `scratch/<pod UID>/` on a loop device with autoclear, built detached and attached nosuid and nodev; cleanup at unpublish and at start. `mke2fs` in the agent image (`debian:bookworm-slim`). Chart `compileCache.enabled` no longer refused. The copy of a tree moves to CC5a, which writes the first trees | unit: publish and unpublish give the same result when repeated, and a restart keeps mounted volumes and removes the rest. kind: a `restricted` pod writes to the volume, a write past the cap fails, no other pod sees the write, a namespace that opted out is refused, nothing is left after the pods go, mounts survive an agent restart. Live: mount p99 |
| CC4 webhook (review-gated) | done | the volume, its mount, `VLLM_CACHE_ROOT` and `TRITON_CACHE_DIR` for a known engine, without the gate; `reinvocationPolicy: IfNeeded`; a writable `modelwarm.io` volume refused outside an opted-in namespace; chart `compileCache.enabled`, refused until CC3, and `volumeBytes` | golden pods, also admitted twice |
| CC5a agent capture | code done; kind e2e in CI | requests in the spec become answers in the status: the capture walk, the tree writer, the stale check, removal of unlisted trees; the copy of a tree into a new volume under a shared lock, and its `seed` | kind, with requests written by hand: a tree appears with its marker; a symlink, a changed file or another scope refuses it |
| CC5b controller, gate and cleanup (review-gated) | done; measured on 22 Dec: arm k 90 s, 15 s better than arm j, and on 1 Jan, with `modelinfos` in the tree, 78 s, 27 s better ([baseline.md](baseline.md)) | the compile reconciler: requests, entries, the gate and its 30 s timeout, the removal rules, the result on the pod, the metric; the webhook adds the gate; `ARCHITECTURE.md`, quickstart | kind, with a stand-in engine: pod 2 starts with pod 1's files and pod 1 is Ready only after its capture; another namespace or service account gets nothing; turning the opt-in off removes the tree. GPU: arm k0's containers ready within 1 s of arm j, **arm k ≤ 91 s and ≥ 13 s better than arm j** |

CC1 and CC2 can run in parallel after CC0. CC3 needs both, CC5a needs CC3, and CC5b needs CC4 and CC5a. The expected win is 15 s of engine init, from arm f against arm b. vLLM's 13 s trace stays unless the model class uses vLLM's ahead-of-time path, which CC0 measures. Later, and not in version 1: distribution between nodes (the old CC6), replacing a tree, marking an unstable key, and a time-based expiry.

### Image warming (after the compile cache)

Designed in [decisions/0004](decisions/0004-image-warming.md), amended by the IW0 probe on 22 Dec: only the pull is built. Each node pulls the images its caches list while it fetches the model, and placement keeps the warming taint until the pulls end. Reading image files into RAM at mount (IW3, IW4) missed its mark and is not built.

| PR | Status | What lands | Pass mark |
|---|---|---|---|
| IW0 probe | done | `hack/baseline` only, in `baseline.md` | the checks of 0004 run, and 0004 is amended |
| IW1 API | done | `ModelCache.spec.images` and the `Images` condition. `NodeCache` `spec.images` and `status.images`, at most 8 rows of the image alone. `api.md` | invalid objects refused. `make crdcheck` |
| IW2 pull | built, off by default; kind e2e passes with the switch on and off; measured on a GPU on 23 Dec and, after a fix, on 1 Jan, two of three marks met | placement writes `spec.images` with `placedAt`, the earliest cache first, each image once, up to 8, sets `Images`, and holds the taint for `Pulling` and for an image not reported within 5 minutes; the agent's pull reader `mw-image-<hash>-<hash>` (an `image` volume, the agent image's `warm --image=/image`), `Pulling`, `Present` with `pullSeconds`, `Failed` with a message at the pull deadline, retry with the fetch's backoff while the image stays `Failed`, Events `ImagePulled` and `ImagePullFailed`, leftover readers deleted; the reader policy admits the pull reader only with `imageWarm.enabled`; chart `imageWarm.enabled` and `pullDeadline` (15m), refused below Kubernetes 1.35 | unit: `Plan` holds the taint for `Pulling`, not for `Failed` or for a silent agent after 5 minutes, and, with the agent, lets it go within one deadline of two images that never pull, for hours, two caches share an image, a ninth image does not fit, and the switch off writes no row; the agent's phases, backoff, deadline and restart. `chartcheck`: the agent's rights do not change, the policy with the switch off is as before, and the policy, run with cel-go, refuses each change to the pull reader. kind: a listed image is `Present` and on the worker, a digest that does not exist holds the taint until its reader's deadline, then is `Failed` and the taint goes, an agent restart starts no reader for a `Present` image, a pull reader of a tag, as UID 0, with another command or with a probe is refused, the switch off removes a reader before its deadline, and with the switch off no row is written. GPU, 1 Jan: arm p, no `image-pull` phase (met), taint gone 1.4 and 1.2 s after the pull or the fetch against 5 s (met), Ready 138 and 137 s after it against 110 s (missed), see `baseline.md` |

### Rollouts and disk cleanup (Phase 2, first half)

Decided in [decisions/0005](decisions/0005-rollouts-and-disk-cleanup.md), accepted on 23 Dec 2026. It replaces what the [Phase 2 outline](#later-phases-outline-planned-in-detail-when-phase-1-lands) said of rollouts, garbage collection, `OnDemand` and `Track`. A new revision is a new `ModelCache`, and a rollout is the workload's own rolling update: create the second cache, wait for `Ready`, change the annotation, and delete the old cache last. ModelWarm watches no workload, adds no scheduling gate, and evicts nothing. A full node refuses the newcomer and says so.

| PR | Status | What lands | Pass mark |
|---|---|---|---|
| LC1 docs and e2e | done | The rollout in [quickstart.md](quickstart.md#8-move-to-a-new-model-version), with a node that cannot hold both versions, one apply of the cache and the workload, and a GitOps note. `api.md` gives the refusal of a source change. No product code | kind e2e: once the new cache is Ready, a Deployment with `maxUnavailable: 0` never has fewer replicas available than wanted, and each ReplicaSet's pods carry one revision; the undo fetches nothing; with the old cache deleted, its revision leaves every spec within 30 s and the node within 30 s of its last unmount, while a pod that still mounts it reads its files. Measured: 18 s added to the suite |
| LC2 `NoRoom` | done | `ModelCache.status.nodes.noRoom`, `Ready=False` with reason `NoRoom`, the metric phase `NoRoom`. Reports only, places nothing differently | unit: a node without room is counted and keeps the cache from `Ready`, all nodes without room give `NoRoom`, not `NoNodes`, a failed node beside one without room leaves it `Warming`, an unready or cordoned node is not counted, a node that lists 64 revisions is counted, two caches of one revision share its room, `readyAt` waits for room, the field leaves the status once room returns, and the same input twice writes nothing. kind: with the controller's reserve at 100%, a new cache shows `noRoom` equal to the node count, reason `NoRoom` and the metric phase, then `Ready` with no `noRoom` once the reserve is back. `TestLargestNodeCacheFitsInEtcd` still 223 bytes. Measured: the step alone takes 26 s, one run |
| LC3 un-place rule (review-gated) | done | A revision that never started on a node and does not fit there leaves that node's spec, the first by name kept. It frees its wave slot, counts in `noRoom`, and comes back through the wave once room appears. A revision with bytes on disk, a fetch running, or no `ModelRevision` stays | unit: a new node given two revisions that fits one keeps the first by name, un-places the other and loses its taint when the first is Ready; three plans in a row write nothing after the first; a revision fetching, with bytes, or Ready stays; equal revisions keep the first by name whatever the cache order; one that leaves the spec anyway takes no room; one un-placed frees its wave slot and its place among the 64; a report across the room costs one write each way. `BenchmarkPlanEnvelope`, 1000 nodes, 200 caches, 50 Ready revisions per node: no write, 188 ms against 190 ms before, medians of 8 interleaved runs on a 4-core VM. kind: the GPU node made new, with its agent stopped and its reports written by the test, keeps the first revision, drops the second, writes no spec for 10 s, loses its taint when the first is Ready, and takes the second once its agent is back. Measured: the step alone takes 30 s, 10 of them the wait that checks no spec is written |
| LC4 mount error (review-gated) | done | An authorized namespace is told that the revision is not placed on the node, in place of "may not mount": `FailedPrecondition`, `revision <rev> is not placed on node <node>: see the ModelCache's status`, when the spec does not name the revision and its `ModelRevision` lists the namespace. The agent reads that `ModelRevision` by name, with the `get` it had. The mount is refused in the same cases as before | CSI unit: an authorized namespace gets the new message for a revision out of the spec, even with its files on disk, and after waiting for a fetch; any other namespace gets the old message and code for a revision that is unknown, another tenant's, placed and complete, placed and not complete, being fetched, or whose `ModelRevision` cannot be read, without waiting for the fetch. kind: in the `NoRoom` step a pod of the cache gets the new message in its `FailedMount` event |

LC1 can land alone. LC3 and LC4 can each be dropped without harm to the others.



| Existing | What it does | Where ModelWarm differs |
|---|---|---|
| Hugging Face Hub cache | Per-process cache on one filesystem | No cluster view, placement, or scheduling |
| KServe `LocalModelCache` | Node-group prefetch for KServe `InferenceService` | Works only with KServe. ModelWarm works with any engine and workload kind (Deployment, LWS, llm-d, KServe) and adds rollout coordination and cold-start tracing |
| llm-d | Inference routing and serving | Has no artifact lifecycle. ModelWarm should sit below it as a complement |
| Dragonfly, Fluid | P2P or dataset distribution | Not used as a transport ([0006](decisions/0006-peer-fetch.md)). They are not competitors at the orchestration layer |
| AWS EKS GenAI cold-start sample | Reference architecture | A pattern, not a controller |
| Kubernetes `ImageVolume` plus OCI model artifacts (KServe Modelcars) | Read-only mount of an OCI artifact. The runtime handles dedup and registry auth | A transport that needs models repackaged as OCI. It has no placement, prefetch waves, or tracing. ModelWarm should use it as a backend, not compete with it |
| Run:ai Model Streamer (`vllm --load-format runai_streamer`) | Streams safetensors from S3/GCS directly into GPU memory | Can make node-local caching unnecessary for in-region object storage. This is the strongest threat to the premise |

Premise risk: KServe's LocalModelCache already covers part of steps 2 and 5, and Run:ai Model Streamer may make local copies unnecessary when weights sit in-region in object storage. The wedge is engine-agnostic coordination plus measurement. Phase 0 tests this premise first. It runs three arms: cold HF download, in-region S3 with `runai_streamer`, and a warm local copy. If the streamer arm comes close to the warm arm, node-local prefetch is not the wedge, and priorities move to compile caches, rollout coordination, and tracing.

## Core data shapes

Every later phase depends on these, so they come first.

### Objects and who writes them

Each object has one writer per field set. No two actors write the same object section.

| Object | Scope | Spec written by | Status written by | Count |
|---|---|---|---|---|
| `ModelCache` | Namespaced (the tenant's intent) | User | Controller: the resolver and placement, each applying its own fields | One per model a tenant wants warm |
| `ModelRevision` | Cluster (immutable artifact identity) | Controller, once | Controller | One per (source, resolved commit, file filter) |
| `NodeCache` | Cluster, named after the node | Controller (desired revisions) | That node's agent only | One per node in scope |
| Node labels `rev.modelwarm.io/<hash>=ready` | Node | Controller only | n/a | One label per (node, ready revision) |

Why this shape:
- **ModelRevision is the dedup key.** Two namespaces caching the same repo at the same commit share one revision and one copy of the bytes on disk. The name is `hash(source, commit, include filter)`, so creating it twice changes nothing.
- **NodeCache gives each agent its own object.** Each agent watches one object (field selector `metadata.name=<node>`) and writes only its status. With 1000 nodes this means 1000 small watches and no shared status lists. The controller aggregates counts into `ModelCache.status`.
- **No per-file or per-(model, node) objects.** File manifests live inside `ModelRevision` (a typical model has under 100 files). Per-node state is a list inside `NodeCache`. This keeps etcd object counts at O(nodes + revisions).
- **Node labels are a projection** of `NodeCache.status`, written by the controller. The agent never gets node patch rights. Standard `nodeAffinity` then works with no custom scheduler. A label exists only for revisions some live `ModelCache` currently needs, and each node is capped (default 16). Every Node patch fans out to all Node watchers, so label churn is a cost to measure (PR6), not free.
- **Authorization is per namespace, not per revision.** Sharing bytes across namespaces is safe only if each namespace proves origin access with its own token before it binds to a shared `ModelRevision`. The controller keeps the list of authorized namespaces in `ModelRevision.status.authorizedNamespaces`.
- **`ModelRevision` lifetime is refcounted by the controller.** A cluster-scoped object cannot take an ownerReference to a namespaced one. The controller deletes a revision once no `ModelCache` references it, after a TTL. Pods do not count: placement takes the revision off its nodes as soon as no cache uses it, so the object alone would not let a pod mount it again. Pods keep a revision through its cache: a new revision is a new cache, and the old one is deleted last ([0005](decisions/0005-rollouts-and-disk-cleanup.md)).

### API sketch (v1alpha1)

```yaml
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
metadata: {name: llama-8b, namespace: team-a}
spec:
  source:
    huggingFace:
      repo: meta-llama/Llama-3.1-8B
      revision: main                     # branch, tag, or commit
      include: ["*.safetensors", "*.json", "tokenizer*"]
      tokenSecretRef: {name: hf-token, key: token}
  revisionPolicy: Pin                    # Pin: resolve once, the only value (0005)
  placement:
    nodeSelector: {nvidia.com/gpu.present: "true"}
  strategy: Prefetch                     # the only value (0005)
  rollout: {maxConcurrentNodes: 4}       # limits origin load and rate limiting
  integrity: {verify: Checksum}          # Signature comes in Phase 5
status:
  resolvedRevision: modelrevision/hf-3f9a1c...   # ModelRevision name
  commit: 0e9e39f249a16976918f6564b8830bc894c89659
  totalBytes: 16060522496
  nodes: {desired: 12, ready: 9, fetching: 2, failed: 1}
  conditions: [Resolved, Ready, Degraded]
---
apiVersion: modelwarm.io/v1alpha1
kind: ModelRevision                       # cluster-scoped, immutable spec
metadata: {name: hf-3f9a1c7d2e44b0a1}
spec:
  source: {huggingFace: {repo: meta-llama/Llama-3.1-8B, commit: 0e9e39f...}}
  files:
    - {path: model-00001-of-00004.safetensors, size: 4976698672, digest: "sha256:..."}
    - {path: config.json, size: 826, digest: "gitsha1:..."}   # non-LFS files carry a git blob sha1
  manifestDigest: sha256:...              # digest of the canonical file list
---
apiVersion: modelwarm.io/v1alpha1
kind: NodeCache                           # cluster-scoped, name == node name
metadata: {name: ip-10-0-3-17}
spec:
  revisions:
    - name: hf-3f9a1c7d2e44b0a1
      authorizedNamespaces: [team-a, team-b]     # checked by the CSI driver at mount time
status:
  capacityBytes: 1800000000000
  freeBytes: 1200000000000
  revisions:
    - {name: hf-3f9a1c7d2e44b0a1, phase: Ready, bytes: 16060522496, verifiedAt: ..., fetchSeconds: 212, inUse: 2}
```

### On-node layout

Disk is the source of truth, so an agent restart rebuilds its state from disk.

```
/var/lib/modelwarm/
  blobs/<alg>/ab/abcdef…         content-addressed by algorithm (sha256 for LFS, gitsha1 for small files)
  revisions/<rev>/<path>         hardlinks into blobs/
  revisions/<rev>/.complete      written last, holds manifestDigest; its presence means Ready
  tmp/<digest>/<chunk>.part      one file per range chunk, so resume needs no bitmap
  tmp/<digest>/<chunk>.done      a chunk counts only once this marker exists
  scratch/<pod UID>/volume.img   a pod's compile cache volume: a sparse file holding its own ext4 filesystem
  scratch/<pod UID>/pod          what the volume was mounted for: the pod, revision, key and target
```

Chunks are concatenated in order and hashed in one sequential pass before the rename. Parallel chunk writes and a streaming hash do not mix. `inUse` is rebuilt on startup from `/proc/self/mountinfo` (bind mounts under the kubelet pod dirs), not kept in memory. `Remove(rev)` and `NodePublishVolume` take the same per-revision lock, and remove refuses while any mount exists.

Each step converges when run again. A blob is downloaded to `tmp/`, verified, then renamed into `blobs/`. A revision is linked, then marked with `.complete`. A crash at any point leaves either a resumable `.part` or an unmarked revision dir, and the next pass finishes it.

### How pods consume a model: CSI, not hostPath

The agent doubles as a CSI node plugin. A pod gets an inline ephemeral CSI volume:

```yaml
volumes:
  - name: model
    csi: {driver: modelwarm.io, readOnly: true, volumeAttributes: {revision: hf-3f9a1c7d2e44b0a1}}
```

`NodePublishVolume` bind-mounts `revisions/<rev>` read-only. It refuses when `.complete` is missing, and it refuses when the pod's namespace (from `podInfoOnMount`) is not in that revision's `authorizedNamespaces`. The volume attributes are user-writable, and revision names are predictable. So the webhook alone cannot be the access check. Anyone can write the CSI volume by hand and skip the annotation, and the driver is the one place that cannot be bypassed. This is a day-one decision because:
- Pod Security `restricted` forbids `hostPath` but allows `csi`. A hostPath MVP would have to be migrated later.
- Each mount gives exact in-use tracking per node, which garbage collection needs.
- An on-demand fetch, if one is built, fits behind the same call.

Users do not write that volume by hand. A mutating webhook expands one annotation:

```yaml
metadata:
  annotations:
    modelwarm.io/cache: llama-8b          # ModelCache in the pod's namespace
    modelwarm.io/mount-path: /models/llama   # optional
```

The webhook then:
1. Resolves the cache to its current `ModelRevision` and pins it in the pod's volume, with its name as the label `modelwarm.io/revision`. A rollout never mixes revisions inside a pod.
2. Adds the CSI volume and its mount.
3. Adds the cache's `placement.nodeSelector` to the pod's `nodeSelector` (a contradiction is rejected), which Karpenter and Cluster Autoscaler can satisfy, and a preferred affinity on `rev.modelwarm.io/<hash>=ready`. A required affinity on the ready label would deadlock scale-up, because no new node can be created with that label.
4. New nodes that match a placement selector join with the startup taint `modelwarm.io/warming:NoSchedule` (Karpenter `startupTaints`, or a kubelet flag). The controller removes the taint once every cache placed on the node is Ready. So pods never land on a cold node, and scale-up still works.
5. Sets `HF_HUB_OFFLINE=1` and `MODELWARM_MODEL_PATH`. The engine reads the model only if its args point at that path (for example `vllm serve $(MODELWARM_MODEL_PATH)`). The webhook does not rewrite container args. The quickstart shows the one line the user changes.
6. Rejects the pod when its namespace has no matching `ModelCache`. A tenant cannot mount another tenant's gated model just because the bytes are on the node.

## Repository layout

```
api/v1alpha1/              CRD types plus CEL validation
cmd/controller/            control plane (leader-elected)
cmd/agent/                 DaemonSet: fetcher, store, CSI node plugin
cmd/mwctl/                 CLI: coldstart tracer, status, explain
internal/source/hf/        revision resolution, manifests, ranged downloads
internal/store/            content-addressed node store (pure library)
internal/controller/       modelcache, mirror, placement (with node labels and the taint), coldstart
internal/agent/            nodecache reconciler, csi server
internal/webhook/          pod mutation and validation
charts/modelwarm/          Helm chart
hack/e2e/  hack/scale/     kind e2e, kwok scale harness
```

Stack: Go, kubebuilder and controller-runtime, CSI spec v1, Prometheus metrics, Helm. Tests use envtest, kind (CPU, tiny model), kwok (scale), and one real GPU node pool for perf numbers.

## Phases

| Phase | Outcome | Proves |
|---|---|---|
| 0 Baseline | Scaffold plus `mwctl coldstart` tracer | Where cold-start time goes today, measured |
| 1 MVP (v0.1) | Prefetch, verify, node-local store, CSI, webhook, metrics | A pod on a warm node skips the download phase |
| 2 Lifecycle | Rollouts as a cache per revision, a full node that says so, autoscaling with the startup taint | New revisions and new nodes are warm before traffic needs them |
| 3 Distribution | One origin fetch per blob per cluster through the S3 mirror, OCI and S3 sources. Peer-to-peer fetch waits ([0006](decisions/0006-peer-fetch.md)) | Fetch cost does not grow with node count |
| 4 Compile caches | Keyed capture and distribution of vLLM, torch.compile, Triton, TRT-LLM, and Neuron caches | The warmup and compile phase shrinks |
| 5 Ecosystem | Weight-load phase tracing per engine, KServe/LWS/llm-d integrations, model signing (OpenSSF model-signing), multi-cluster | Production readiness |

Phases 2 to 5 are outlined at the end. Phases 0 and 1 are broken into PRs below.

## Phase 0 and 1: PRs in landing order

```
PR0 scaffold
 ├── PR1 coldstart tracer + baseline      (independent)
 ├── PR2 API types ──┬── PR3 HF resolver + ModelRevision controller ──┐
 │                   │                                                ├── PR6 placement controller + node labels ──┐
 └── PR4 node store ─┴── PR5 agent (NodeCache reconciler) ────────────┘                                          │
                                         └── PR7 CSI node plugin ──────────────────────── PR8 webhook ◄──────────┘
PR1 + PR8 ── PR9 metrics + per-pod coldstart
PR8 + PR9 ── PR10 e2e, GPU benchmark, v0.1.0 release
```

After PR0, PR1, PR2, and PR4 can run in parallel. PR8 changes the user-facing interaction (the annotation contract), so it waits for operator review before merge.

### PR0: Scaffold
- [ ] Depends on: nothing
- [ ] Files: `go.mod`, `Makefile`, `PROJECT`, `cmd/*/main.go` stubs, `.github/workflows/ci.yaml`, `charts/modelwarm/` skeleton, `hack/e2e/kind.yaml`
- [ ] Change: kubebuilder layout, lint (golangci-lint), unit and envtest jobs, kind e2e job that installs the chart
- [ ] Result: `make test e2e` is green on an empty operator
- [ ] Verify: unit (CI green). Live: `helm install` on kind and both pods Running. Perf: n/a

### PR1: `mwctl coldstart` tracer and baseline
- [ ] Depends on: PR0
- [ ] Files: `cmd/mwctl/`, `internal/coldstart/`
- [ ] Change: For a pod, build a phase timeline from pod conditions, events, and container state: scheduling wait, image pull, init, container start to Ready. Add optional log-marker parsers for vLLM ("Loading weights took", "torch.compile") so download, weight load, and compile get separated. Output as a table and JSON.
- [ ] Result: `mwctl coldstart -n x pod/y` prints the breakdown. It works on any cluster without ModelWarm installed, so it is useful on day one.
- [ ] Verify: unit with recorded event and log fixtures. Live: vLLM with Qwen2.5-0.5B on kind, phases sum to within 2% of pod creation to Ready. Perf: record the **baseline** in `docs/baseline.md`, with 5 runs each and median and spread. Use one GPU node, with the image cached. There are three arms: (a) cold HF download, (b) in-region S3 with `--load-format runai_streamer`, (c) weights already on local NVMe. Run Llama-3.1-8B (or ungated Qwen2.5-7B) on every arm on a g6.2xlarge (L4). A 70B model cannot load on an L4, so the large-artifact case (about 140 GB) measures only fetch, verify, and mount time. Every later perf box compares against arm (a). The **premise gate**: if (b) is within 20% of (c), node-local prefetch is not the wedge. Stop and replan before PR4.

### PR2: API types
- [ ] Depends on: PR0
- [ ] Files: `api/v1alpha1/*`, `config/crd/`, `docs/api.md`
- [ ] Change: `ModelCache`, `ModelRevision`, `NodeCache` as above. CEL rules: exactly one source, `ModelRevision.spec` immutable, `ModelCache` source repo, revision and include immutable, `maxConcurrentNodes >= 1`. Status conditions follow the standard `metav1.Condition` shape.
- [ ] Result: CRDs install, and invalid objects are rejected by the API server
- [ ] Verify: unit (envtest create and update matrix for valid and invalid objects). Live: `kubectl apply` of the README example on kind. Perf: n/a

### PR3: HF resolver and ModelRevision controller
- [ ] Depends on: PR2
- [ ] Files: `internal/source/hf/`, `internal/controller/modelcache/`
- [ ] Change: Resolve `revision` to a commit through `/api/models/{repo}/revision/{rev}?blobs=true`, apply the `include` filter, and build the manifest (LFS files get sha256, the rest get git blob sha1). Create the `ModelRevision` idempotently by content name, set `ModelCache.status.resolvedRevision`, and handle gated repos and token errors as conditions, not crashes. Each `ModelCache` resolves with **its own** token. Its namespace is added to `ModelRevision.status.authorizedNamespaces` only after that call succeeds, and the check repeats every 24h. A namespace without access never binds to an existing revision. Unreferenced revisions are deleted after a TTL.
- [ ] Result: applying a `ModelCache` yields a pinned `ModelRevision` with a full manifest. A second namespace without a valid token gets `Resolved=False, reason=Unauthorized`, even though the revision exists.
- [ ] Verify: unit with recorded HTTP fixtures (public, gated, missing revision, 429). Live: real HF against a public repo, commit equals `huggingface_hub`'s answer. Perf: n/a

### PR4: Node store library
- [ ] Depends on: PR0
- [ ] Files: `internal/store/`
- [ ] Change: Content-addressed store as laid out above. Resumable ranged download with parallel chunks per file, streaming hash verification, temp-then-rename, hardlinked revision dirs, `.complete` marker, `Scan()` that rebuilds inventory from disk, and `Remove(rev)` that keeps blobs other revisions still reference.
- [ ] Result: a pure library with no Kubernetes imports
- [ ] Verify: unit plus a crash test that kills the process at random points across 200 runs and asserts that the next run converges with no corrupt blob. A flipped byte must fail verification. Live: fetch Qwen2.5-0.5B from HF to a temp dir. Perf: throughput on one GPU node for the 8B model vs `hf download` on the same node, with `HF_HUB_DISABLE_XET=1` so both use plain HTTP. Fail if under 90% of it. Run `hf download` with Xet as well and record the gap. Xet support is a Phase 3 transport question.

### PR5: Agent, NodeCache reconciler
- [ ] Depends on: PR2, PR4
- [ ] Files: `cmd/agent/`, `internal/agent/nodecache/`, chart DaemonSet
- [ ] Change: Watch only its own `NodeCache`, diff `spec.revisions` against `store.Scan()`, fetch what is missing from the regional mirror (`ModelRevision.status.mirror`) with the node's cloud identity. The agent reads no Secrets. Report phase, bytes, and free space in status. Status writes are rate-limited (at most 1 per 5s while fetching).
- [ ] Result: hand-writing a `NodeCache.spec` makes the files appear and the status go Ready
- [ ] Verify: unit with a fake store. Live: kind, delete the agent pod mid-download, and it resumes and reaches Ready. Perf: n/a (covered by PR4)

### PR6: Placement controller and node labels
- [ ] Depends on: PR3, PR5
- [ ] Files: `internal/controller/placement/` (pure `Plan` plus one reconciler for specs, labels, the taint and status), chart RBAC
- [ ] Change: For each `ModelCache`, select nodes by `placement.nodeSelector`, skip nodes without enough free bytes, and add the revision to their `NodeCache.spec` in waves of `maxConcurrentNodes`. Aggregate `NodeCache.status` into `ModelCache.status.nodes`. Project Ready entries onto node labels with server-side apply under one field manager. Remove the `modelwarm.io/warming` startup taint once every cache placed on the node is Ready. Write `authorizedNamespaces` into `NodeCache.spec`. Agents need no credential: they read the mirror with the node's identity ([0001](decisions/0001-warm-the-start-path.md)). Removing a `ModelCache` removes its revision from specs once no other cache references it.
- [ ] Result: one `ModelCache` warms every matching node, wave by wave, and labels them
- [ ] Verify: unit (placement as a pure function: nodes plus caches in, desired specs out). Live: kind with 3 workers, 2 labelled `gpu`, so exactly 2 get the label. A pod requiring the cache with 0 warm nodes plus a new tainted node does not deadlock. The node warms, the taint lifts, and the pod schedules. Perf: kwok with 1000 nodes, 200 caches, and up to 16 ready labels per node. Measure initial-sync time, apiserver write QPS, and Node watch events per second during a full rollout wave (every cache bumps revision). Fail if steady-state writes are above 5 QPS with no changes, full convergence takes over 60s (agents simulated), or a rollout wave produces more than 2 Node patches per node per revision change.

### PR7: CSI node plugin
- [ ] Depends on: PR5
- [ ] Files: `internal/agent/csi/`, chart `CSIDriver` object, registrar sidecar
- [ ] Change: Identity and Node services. `NodePublishVolume` does a read-only bind mount of `revisions/<rev>` and returns `FAILED_PRECONDITION` when it is not complete. `NodeUnpublishVolume` unmounts. Mount refcounts are recorded as `inUse` in NodeCache status.
- [ ] Result: a pod with the inline CSI volume sees the model files read-only
- [ ] Verify: unit (publish and unpublish are idempotent, and a repeat call is a no-op). Live: kind pod lists the files, a write fails with EROFS, and the pod passes PSA `restricted`. Perf: mount latency under 1s at p99 over 50 mounts.

### PR8: Pod webhook (review-gated)
- [ ] Depends on: PR6, PR7
- [ ] Files: `internal/webhook/`, chart webhook config with cert-manager or self-signed cert rotation
- [ ] Change: the annotation contract above, covering volume, mount, affinity, env, and the revision pin. It denies pods whose namespace has no matching `ModelCache`. `matchConditions` select only pods with the annotation or a `modelwarm.io` CSI volume, so unrelated pods never reach the webhook. Matched pods use `failurePolicy: Fail`. During an outage an annotated pod is rejected, not started without its model and its offline env. A validating rule denies hand-written `modelwarm.io` volumes whose revision the namespace may not use (the CSI check is still the real guard).
- [ ] Result: one annotation on any Deployment gives a pod that lands on a warm node and reads a local model
- [ ] Verify: unit (golden mutated pods). Live: vLLM Deployment on kind with the annotation, scaled 1 to 3, and every pod starts with no network fetch (egress to huggingface.co blocked by NetworkPolicy during the test). Perf: n/a (PR10)

### PR9: Metrics and per-pod cold-start reporting
- [ ] Depends on: PR1, PR8
- [ ] Files: `internal/controller/coldstart/`, `internal/coldstart/collect/`, `charts/modelwarm/dashboards/`
- [ ] Change: Agent metrics cover bytes fetched, fetch duration per revision, verify failures, and free disk. Controller metrics cover nodes ready per cache and time from cache creation to N ready. Annotated pods get the PR1 tracer automatically, which emits `modelwarm_coldstart_phase_seconds{phase,namespace,cache}` and writes the breakdown as a pod annotation. Ships with a Grafana dashboard.
- [ ] Result: cold-start breakdown for every managed pod, with no manual tracing
- [ ] Verify: unit. Live: the dashboard on kind shows the PR8 scenario. Perf: n/a

### PR10: MVP proof and v0.1.0
- [ ] Depends on: PR8, PR9
- [ ] Files: `hack/e2e/`, `docs/quickstart.md`, `docs/results-v0.1.md`, release workflow
- [ ] Change: full e2e suite in CI on kind, GPU benchmark script, tagged release with images and chart
- [ ] Result: `helm install` and a two-object quickstart (ModelCache plus annotated Deployment) work from the README
- [ ] Verify: Live: the quickstart works from scratch on a fresh kind cluster. Perf: same 8B setup as the PR1 baseline, 5 runs, scaling a replica onto a prefetched node. The pass predicate is that the model-fetch phase is gone (under 2s) and total time-to-Ready drops by at least the baseline's fetch phase minus 10%. If the drop is smaller, explain the number before release.

## Later phases (outline, planned in detail when Phase 1 lands)

**Phase 2: lifecycle and scheduling coordination**
- Rollouts and disk cleanup are decided in [decisions/0005](decisions/0005-rollouts-and-disk-cleanup.md) and planned in [their table](#rollouts-and-disk-cleanup-phase-2-first-half). That withdraws the earlier sketch: no watching of workloads, no scheduling gate, no LRU eviction, watermarks or `priority`, and no `revisionPolicy: Track`, so a cache never moves to another commit by itself. `strategy: OnDemand` waits for a user with more models than disk, and is designed with eviction if it is built.
- Autoscaling. Karpenter `startupTaints` put `modelwarm.io/warming:NoSchedule` on new GPU nodes, and the controller removes it when the caches placed there are Ready (built in PR6). Pods then bind to warm nodes. Tested on 24 Dec 2026 with Karpenter v1.15.3 and its KWOK provider on kind, by [hack/autoscale/run.sh](../hack/autoscale/run.sh), with the script in the agent's place. The webhook's selector picks the NodePool, the pod waits with no extra node, and the taint goes only once the node is Ready ([ARCHITECTURE 5.3](ARCHITECTURE.md#53-new-node-autoscaling)). The run found two pitfalls, which the [quickstart](quickstart.md#13-nodes-from-an-autoscaler) describes. Karpenter never replaces a node that never warms, and a node with no room for a model loses its taint. Not tested: a real kubelet and agent on a new node, a GPU, a cloud provider, and Cluster Autoscaler, whose `--startup-taint` flag is documented from its source.

**Phase 3: cluster-level dedup and distribution**
- Peer-to-peer fetch is not built now ([decisions/0006](decisions/0006-peer-fetch.md), accepted on 24 Dec 2026). The number of nodes that fetch at once limits a large pool, not the source. The quickstart says [how to set it](quickstart.md#how-many-nodes-fetch-at-once) (DS1), and the Hub client sends one `/resolve/` request per file (DS2, built). 0006 keeps the smallest peer design and says what opens the question again. An S3-compatible mirror (DS3) and a faster mirror Job (DS4) wait for a user who asks.
- An optional L2 mirror in S3/GCS (pull-through) for many clusters and offline or air-gapped use.
- More sources: S3/GCS buckets, OCI artifacts (and Kubernetes ImageVolume as a consumption backend).

**Phase 4: compile and runtime caches**
- Moved to right after the MVP and designed in [decisions/0003](decisions/0003-compile-cache.md). The two points below are the original sketch. Where they differ from 0003, 0003 wins: the key gains a namespace and a service account, ModelWarm hashes the engine container's spec where the sketch names flags, and version 1 keeps a compile cache on its node, with no `CompileCache` kind and no prefetch.
- A `CompileCache` keyed by (revision, engine and version, GPU SKU, driver/CUDA, TP/PP, dtype, max-model-len). A wrong key means a silent slowdown or crash, so the key schema is the main design work.
- Capture from the first successful pod start (the agent harvests the engine's cache dir from a CSI read-write overlay), publish as a blob set, and prefetch to matching nodes like weights.

**Phase 5: depth and ecosystem**
- Weight-load and warmup tracing per engine (vLLM, SGLang, TGI, TRT-LLM).
- `mwctl explain`, which names the bottleneck for a slow pod, is built ([quickstart](quickstart.md#7-read-the-cold-start-report)). It reads the coldstart timeline through the same collector and, for a pod with a model, its `ModelCache`, the node's `NodeCache` and the agent's events. Rules, a pure function in `internal/explain`, turn these into findings ordered by the time they cost, each with its evidence and a next step. Each threshold comes from [baseline.md](baseline.md) or is marked as a judgement in the code. A pod that is not Ready gets what it waits on. A read the user may not make becomes a note. Checked on kind with a stand-in engine, not yet on a GPU.
- KServe, LWS, and llm-d integration docs and adapters. Model signature verification. Multi-tenant quotas. Multi-cluster inventory.

## Scale envelope (design targets, checked by `hack/scale`)

[scale.md](scale.md) has the measured numbers, from two runs on 29 Dec 2026 on a shared 4-vCPU VM, before and after the fixes for what the first found.

- 1000 GPU nodes, 200 ModelCaches, 50 revisions per node, with no full-list status writes and no per-file objects.
- Agents watch one object each. The controller uses informers filtered by label or field and batches status writes.
- Origin load is bounded by `maxConcurrentNodes`, or by one mirror Job per revision.
- The controller is leader-elected and stateless. Everything rebuilds from API objects plus on-node disk.

## Open risks

- **HF rate limits.** In direct mode (the default since [0002](decisions/0002-origin-direct-by-default.md)) every node reads the origin, bounded by each cache's `rollout.maxConcurrentNodes`; a 429 is retried after its `Retry-After`, or at the end of the quota window in its `RateLimit` header if that is later. Each node sends one `/resolve/` request per file. With the mirror on, only one Job per revision reads the origin. Mirror throughput for 100 GB+ models is the open part (single stream per file today).
- **Token handling.** With the mirror on ([0001](decisions/0001-warm-the-start-path.md)), agents never hold a token: they read the regional mirror with the node's cloud identity, and a token is copied only for the one mirror Job that needs it. In direct mode ([0002](decisions/0002-origin-direct-by-default.md)), each gated revision's token is copied into the controller's namespace, and every agent can read every copy. The open parts are per-node scoping of mirror reads and of those copies: access to the bytes is enforced at mount time by the CSI namespace check.
- **Hardlinks** need blobs and revisions on one filesystem. The agent checks this at startup and refuses to run otherwise.
- **GPU budget for perf boxes.** PR1 and PR4 need one g6.2xlarge (L4). PR6's live test, PR8, and PR10 need two, because "scale onto the warm node and skip the cold one" needs a cold one. See ARCHITECTURE.md section 9 for the environment and costs.
