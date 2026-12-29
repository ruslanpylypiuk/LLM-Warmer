# 0005: A new revision is a new ModelCache, and a full node refuses the newcomer and says so

Status: accepted, 23 Dec 2026, with all eight recommendations in [Decisions for the owner](#decisions-for-the-owner). LC1 is built: the rollout is in the [quickstart](../quickstart.md#8-move-to-a-new-model-version), and the kind e2e checks the first three marks of the [test plan](#test-plan-with-pass-marks). LC2 is built: `status.nodes.noRoom`, the reason `NoRoom` and the metric phase, with the kind e2e checking the fourth mark. LC3 is built: the un-place rule, with the unit cases and benchmark of the test plan, and a kind step for a new node. LC4 is built: the mount error, with the CSI unit cases of the test plan and a check of the message in the kind `NoRoom` step. It covers the first half of the roadmap item "Lifecycle and distribution": rollouts and disk cleanup. It replaces the Phase 2 outline in [PLAN.md](../PLAN.md#rollouts-and-disk-cleanup-phase-2-first-half).

Every claim carries one of three labels. **Measured** means run on 22 Dec 2026 on a 4-core VM, in a unit test or on a three-node kind cluster, one run each, no GPU. **Read** means read in code at commit `0bd3bac`, with file and line. **Inferred** means neither.

## The question

A team serves a model from its GPU nodes and wants to move to a new commit of it. The new files must be on the nodes before the new pods arrive. The old pods must keep theirs until they stop. A rollback must be as fast as the rollout. Disks are finite, so the second question is what happens when a node cannot take one more model.

1. How does a new revision reach the nodes before pods roll, and how do old pods keep theirs?
2. When a node fills up, what goes, what never goes, who decides, and by which rule?
3. Does `strategy: OnDemand` belong here?

## What happens today

### A rollout

- **The source cannot change.** `repo`, `revision` and `include` are immutable (read: `api/v1alpha1/modelcache_types.go:72,78,85`). A patch of `spec.source.huggingFace.revision` is refused with "revision is immutable" (measured, and held in CI by `hack/crdcheck/run.sh:108`). `revisionPolicy` takes `Pin` only and `strategy` takes `Prefetch` only (read: lines 111 and 124; measured: `Track` and `OnDemand` are refused as unsupported values).
- **A cache keeps the commit it first resolved**, even when its branch moves (read: `internal/controller/modelcache/decide.go:75-80`, test `TestPinKeepsTheCommitWhenTheBranchMoves`). The commit lives in status only. A cache that names a branch and loses its status, as after a restore from backup, would resolve the branch again (inferred).
- **A pod gets its revision once, at admission**, from the cache's `status.resolvedRevision` (read: `internal/webhook/pod.go:216`, label at 244). It needs that exact revision on its node.
- **So a new revision is a second ModelCache and a changed `modelwarm.io/cache` annotation.** [api.md](../api.md#using-a-model-in-a-pod) says so in one sentence. No test covers it (read: `hack/e2e/run.sh` has no step with two caches).

It works (measured on kind, two worker nodes, a 29 KB model, a Deployment of 2 replicas with `maxSurge: 1` and `maxUnavailable: 0`):

| Step | Result |
|---|---|
| Second cache created | `Ready` after 3 s. Both nodes list both revisions, carry both ready labels and hold both directories. |
| Annotation changed to the second cache | Rolled in 5 s. Every pod of the new ReplicaSet carries the new revision and every pod of the old one the old revision. |
| `kubectl rollout undo` | 6 s. No fetch, because the first cache still places the old revision. |
| First cache deleted while one pod still mounts its revision | Within 8 s the revision left both nodes' specs and labels. The node without a mount deleted the files. The node with the pod kept them, with status "not in spec; kept until no pod mounts it", and the pod still read its files. A new pod naming the deleted cache was refused at admission. |
| That pod deleted | Entry and files gone within 8 s. |

Where each part stands during a rollout:

- **New pods** are made by the workload's own rolling update. They prefer nodes with the ready label and are never required to (read: `pod.go:279-297`), so one can land on a node without the files. There the mount is refused until the revision is in the node's spec, and then waits for the fetch under the revision's lock (read: `internal/agent/csi/server.go:236-247,273-282`).
- **Old pods** keep their mount. The old revision stays on a node while any cache places it there. After that its files stay while a pod mounts or reads them (read: `internal/agent/nodecache/decide.go:285-300`).
- **Disks** hold both revisions while both caches exist.
- **Status** is per cache: the new one shows `Warming`, then `Ready`.

Two things break today.

1. **The cache and the template change in one apply.** The new pods then wait for the fetch. Measured with a 350 MB model, 4 replicas, the default strategy (25% and 25%) and `maxConcurrentNodes: 1`: the rollout took 43 s, and available pods stood at 3 of 4 in the samples at 15 s and 30 s. The default strategy allows one pod short in any rollout. What the single apply adds is the length of the fetch. A new pod on the node the wave had not reached showed `FailedMount ... PermissionDenied ... may not mount revision` until the wave got there. No control run with the cache Ready first was made for this Deployment.
2. **A cache deleted and created again under the same name with another source.** This is what a GitOps tool does when told to force an immutable change. One ReplicaSet then held one pod on each revision (measured). This is the "mixed revisions" case.

### A full node

Nothing is ever evicted to make room. Five rules decide what a disk holds (read):

| Rule | Who | What it does | Where |
|---|---|---|---|
| Reserve | controller | A node takes a new revision only with room above `placement.diskReservePercent`, 20% | `internal/controller/placement/plan.go:260,367` |
| Floor | agent | No file starts that would take free space below `agent.diskFloorPercent`, 15% | `internal/store/ensure.go:313-321`, `decide.go:261-263` |
| Keep | controller | A node keeps what its spec holds, whatever its free space says now | `plan.go:305-309` |
| Removal | both | The controller drops a revision from a node's spec when no cache places it there, ready label first. The agent deletes the files when nothing wants, fetches, mounts or reads them, under the revision's lock | `plan.go:653-679`, `reconciler.go:88`, `decide.go:285-300`, `internal/store/store.go:241-250` |
| GC | controller | A `ModelRevision` no cache uses is deleted after `--revision-ttl`, 1 h. Its namespace loses the right to mount at once | `internal/controller/modelcache/gc.go`, `cmd/controller/main.go:86` |

So what goes is only what no cache asks for. What never goes: a revision a cache places, one a pod mounts or a reader reads, and one being fetched. The compile cache already refuses the newcomer on a full node with the word `NodeFull` (read: `internal/controller/compile/decide.go:335`). Models have no such word.

Three things break today.

1. **A full node is skipped in silence.** The skip comes before the node is counted (read: `plan.go:367-368`, count at 386). In a unit test with one node that fits and one that does not, the cache reports "1 of 1 nodes ready" and `Ready=True` (measured). A pod of that cache can still land on the full node, since the selector matches and the ready label is only preferred. It waits there with "namespace ... may not mount revision ..." until room appears (measured on kind: a pod of a cache with no room stayed in `ContainerCreating` for over 4 minutes, until the rollout was undone). The message reads as a rights problem.
2. **A new node takes everything, then keeps its taint.** Free space is unknown until the agent's first report, and unknown counts as room (read: `plan.go:257`). Then the Keep rule holds what was placed. A 1000 GB node matched by two 500 GB caches got both (measured, unit test). The agent reports the one that does not fit as `Failed`, "waiting for disk space" (read: `decide.go:261-263`). Given that report, the plan keeps it placed and never removes the warming taint (measured, unit test), so the node serves nobody.
3. **When no node has room**, the cache says `NoNodes` and names the bytes it needs (measured). This case is already clear.

### Cost of the plan

At the scale envelope (1000 nodes, 200 caches, 50 Ready revisions per node) one `Plan` call takes 316 ms and writes no `NodeCache` and no Node label when nothing changed (measured, a scratch benchmark, 5 iterations, machine under load). Ten new caches on one pool cost 334 ms.

## Decision

1. **A new revision is a new ModelCache.** The source stays immutable and `revisionPolicy` keeps `Pin` as its only value. The pod template names the cache, so one ReplicaSet holds one revision.
2. **A rollout is the workload's own rolling update.** Create the second cache, wait for `Ready`, change the annotation. Rollback is the workload's undo. Delete the old cache last. ModelWarm documents this order and tests it. It adds no rollout machinery.
3. **ModelWarm watches no workload, adds no scheduling gate and writes no object a user owns.**
4. **Nothing is evicted.** No LRU, no watermarks, no priority. The removal rule stays as it is. The controller decides which nodes a revision belongs on, since it sees every cache. The agent decides when the files go, since only it sees the mounts.
5. **A full node refuses the newcomer and says so.** `status.nodes.noRoom` counts the matching nodes that cannot take the revision, and `Ready` is `False` with reason `NoRoom` while it is above zero.
6. **A revision that never started on a node and does not fit there leaves that node's spec.** This fixes the new node that keeps its taint. A revision with any bytes on disk is not touched.
7. **The mount error tells an authorized namespace that the revision is not placed on the node**, in place of "may not mount". Optional.
8. **`strategy: OnDemand` is not built now.** If it is built, it is designed together with eviction.

### What this design does not do

- It does not make a one-apply rollout fast. New pods wait for the fetch, and with `maxUnavailable` above 0 the workload runs short for that long. The pipeline must wait for `Ready` between the cache and the template. This is documented, not fixed.
- It does not let a node that holds only one revision roll without a gap. No eviction rule could: the old revision is in use until the old pod stops. Such nodes roll by node pool, with the new cache's selector naming the new pool.
- It does not build `revisionPolicy: Track`. A cache never moves by itself.
- It does not free space for a cache that arrives late. First placed, first kept.

## The rollout, step by step

| # | Who | Step | Check |
|---|---|---|---|
| 1 | pipeline | Create cache B for the new commit, with A's selector | |
| 2 | ModelWarm | Places B's revision in waves of `rollout.maxConcurrentNodes`, beside A's | `kubectl wait --for=condition=Ready modelcache/B` |
| 3 | pipeline | Change `modelwarm.io/cache` to B in the template | The workload's rolling update runs |
| 4 | pipeline | Roll back if needed: the workload's undo | A's files are still on every node |
| 5 | pipeline | Delete A when rollback is no longer wanted | `kubectl get pods -A -l modelwarm.io/revision=<A's revision>` is empty |
| 6 | ModelWarm | Removes A's revision from each node as its last mount goes | |

Three habits help. Set `modelwarm.io/mount-path` to a fixed path, so that step 3 is a change of one line: the default is `/models/<cache>` (read: `pod.go:254`) and would change with the cache's name. Put the commit in the cache's name. Name a commit, not a branch, in `spec.source`, so that a lost status cannot move the cache.

## Alternatives considered

### Rollouts

| Alternative | Why not |
|---|---|
| **One cache that holds several revisions**, with a mutable `revision` | The pod template does not change, so the workload does not roll and its undo has nothing to undo. A pod pins from one status field at admission, so every scale-up or restart during the change mixes revisions in one ReplicaSet (measured above). The cache needs a rule for when the old revision goes, a status per revision, and a new answer to "is it Ready". |
| **Watching workloads** to prefetch for a template that names a new revision | The template names a cache, and the cache already says which nodes to fill. Watching adds knowledge only of which nodes run the old pods, and the selector covers them. It costs get, list and watch on Deployments, StatefulSets, LeaderWorkerSets and KServe objects in every user cluster, and a list of kinds that never ends. |
| **A scheduling gate** on new pods until the cache is Ready | A new pod already waits, at the mount, and the old pods keep serving (measured). A gate does not stop the Deployment controller taking old pods down by `maxUnavailable`, so the workload runs short for as long either way. Its one gain is a better choice of node while some nodes are ahead of others, and step 2 removes that case. Removing a gate needs `patch` on pods, which the chart withholds on purpose (read: `charts/modelwarm/templates/controller.yaml:47-54`). An autoscaler adds no node for a gated pod (read in Karpenter's source), so a rollout that needs new nodes waits on itself. |
| **`revisionPolicy: Track`**, the controller writing the revision into the pod template | Needs `patch` on workloads. A GitOps tool reverts a change a controller makes to a template it owns (inferred from its docs). A model that changes under a serving team without a commit of theirs is what a rollout review exists to prevent. The smallest later form is a condition that says the branch has moved, which writes nothing. |

### Disk cleanup

| Alternative | Why not |
|---|---|
| **LRU eviction with watermarks and a per-cache `priority`** | What no cache wants is already deleted within seconds (measured), so an LRU only matters if it removes what a cache still wants. That breaks "Ready means on every node", and the next pod pays a fetch of about 130 s for 15 GB (measured in [baseline.md](../baseline.md)). A priority a tenant sets on its own cache lets any tenant evict the others. Neither side is placed to decide. The agent sees the disk as it fills, but would need each revision's priority in the `NodeCache` spec, and 64 entries of about 15 bytes do not fit the 223 bytes the largest one has to spare (measured for the spare). The controller has the priorities, but sees the disk only through status reports. The measured problem is silence, not lack of eviction. |
| **Create the `NodeCache` empty and place after the first disk report** | Fixes the new node. A node that returns with files on its disk would get an empty spec, and the agent deletes what is not in its spec. |
| **A "full" node label with a required anti-affinity** | Keeps pods off a full node. A required rule on a label a controller flips is the autoscaler loop that made the ready label preferred. It also spends Node patches and the label cap of 16. |
| **Count full nodes in `desired`** | Smaller. It changes the meaning of a field dashboards read, and cannot tell "no room" from "not there yet". |

## Data shapes

One field and one reason are new. `NodeCache`, `ModelRevision` and Node objects do not change.

```yaml
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
metadata: {name: qwen-7b-0f3a9c1e, namespace: team-a}    # one object per revision
spec:
  source: {huggingFace: {repo: Qwen/Qwen2.5-7B-Instruct, revision: <commit>}}   # immutable, as today
  revisionPolicy: Pin          # the only value, as today
  strategy: Prefetch           # the only value, as today
  placement: {nodeSelector: {nvidia.com/gpu.present: "true"}}
status:
  resolvedRevision: hf-<16 hex>
  nodes: {desired: 11, ready: 11, fetching: 0, failed: 0, noRoom: 1}   # noRoom is new, left out at 0
  conditions:
    - type: Ready
      status: "False"
      reason: NoRoom           # new
      message: "11 of 11 nodes ready, and 1 matching node has no room for 15240000000 bytes above its disk reserve"
---
# The workload. Only the cache name changes in a rollout.
metadata:
  annotations:
    modelwarm.io/cache: qwen-7b-0f3a9c1e
    modelwarm.io/mount-path: /models/qwen-7b
```

- `noRoom` counts nodes that match the selector, can be placed on, do not hold the revision, and either report less room than it needs above the reserve or already list 64 revisions. `desired` keeps its meaning.
- `Ready` is `True` when `ready == desired > 0` and `noRoom == 0`. The reason is `Warming` while a counted node is not Ready, `NoRoom` when only full nodes are left, and `NoNodes` when no node that can be placed on matches at all.
- The metric `modelwarm_cache_nodes` gets the phase `NoRoom`.
- **The un-place rule.** It applies to a node whose agent has reported its disk. The candidates are the revisions in its spec with zero bytes on disk and no fetch running. Start from the node's room with no candidate counted, which is today's number plus the candidates' sizes (read: `plan.go:257-265`). Take the candidates in name order: one that fits stays and its size is taken off the room, and one that does not fit leaves the spec. It comes back through the normal wave when room appears. The room left at the end is the number placement uses, so a revision that was just dropped is not placed again until room appears. As built, three revisions are not candidates: a `Ready` one, one whose `ModelRevision` is missing, since its size is not known, and one that no cache keeps on the node, which leaves anyway and takes no room.
- **The mount error.** When the revision is not in the node's spec and the pod's namespace is in the `ModelRevision`'s authorized namespaces, the agent answers "revision X is not placed on node Y: see the ModelCache's status". Any other namespace gets today's message. The agent may already read `ModelRevision`s (read: `charts/modelwarm/templates/agent.yaml:20-22`). As built, the new answer has the code `FailedPrecondition` in place of `PermissionDenied`. The agent reads the `ModelRevision` by name from the API server, only for a revision its spec does not name, and one it cannot read gives today's message, since an error would tell any namespace that the revision is not in the spec.

## Trust and security

- **No new right.** The controller keeps get, list and watch on pods and `patch` on `pods/status`. The agent keeps what it has. Each alternative needs more: workload get, list and watch, workload `patch`, or pod `patch`.
- **A stolen agent token** writes its own node's status only. It can report a small disk and make its node count as `noRoom`, as it can report `Failed` today. With LC3 it can lose its own node's warming taint early, which it can do today by reporting `Ready`. It cannot remove a revision from another node, and, before LC3, no status report made a node delete bytes. With LC3 one can: the un-place rule trusts the report, so the token can report its own node's revisions as empty on a small disk. Placement then drops them from the spec, and the agent deletes the files that no pod mounts. They are fetched again once a true report shows room. The harm stays on the node whose token was stolen.
- **A tenant who writes ModelCaches** can fill disks and keep later caches out. That is so today. The victim now sees `NoRoom` on its own cache, with no name of who holds the space. The bounds are RBAC on `modelcaches` and an object-count quota per namespace (inferred, not tried). A priority field would turn this from "fill" into "evict", which is why there is none.
- **The mount error** tells a namespace only about revisions it is already authorized for.

## Checked against the limits

| Limit | Result |
|---|---|
| etcd object size | `NodeCache` is unchanged, so the 223 spare bytes hold (measured: `TestLargestNodeCacheFitsInEtcd`). `ModelCache` status grows by one integer. |
| RBAC in user clusters | Nothing new. |
| 1000 nodes | A rollout costs each node two Node patches, one when the new label comes and one when the old goes. PLAN's limit is two per revision change (inferred: not counted in a run). `Plan` stays at about 0.3 s. The count adds one comparison per node and cache. At the default wave of 4 and 130 s a node, 1000 nodes take about 9 h (inferred). The wave is the user's to raise, and peer-to-peer is the second half's answer. |
| Ready labels | A node with 16 ready labels gives a 17th revision no label (read: `plan.go:31`, `TestLabelCapKeepsTheOldestReady`). Two revisions per model during a rollout reach the cap sooner. Pods still run there, only without the scheduler's preference. |
| GitOps | ModelWarm writes status, Node labels and its own `NodeCache`s, so a tool has nothing to revert. A cache per revision is an add and a later delete, which Git expresses. Forcing an immutable change recreates the cache and mixes revisions (measured), so the docs say not to force. A tool that waits on health between the cache and the workload gives step 2 for free (inferred from the Argo CD and Flux docs, not run). |

## Failure modes

| Case | What happens | Label |
|---|---|---|
| A pod mounts while its revision is being removed | Publish and removal take the same lock per revision, and removal's guard refuses while the revision is handed out. A publish that comes after the removal is refused, because the revision is no longer in the spec, and it is checked again after any wait. The pod gets complete files or a refusal, never part of a model. The ready label leaves first. | read: `server.go:236-271`, `store.go:241-250`, `reconciler.go:88`; tests `TestRemoveRefusedWhileMounted`, `TestRemoveGuardRefusalKeepsRevision`, `TestPublishRecheckedAfterWaitingForAFetch` |
| Thrash | Nothing a cache wants is removed, so there is no fetch, evict, fetch loop. Un-placing moves no bytes. Free space that wobbles across the threshold costs one `NodeCache` write per crossing. A revision that fits starts its fetch at once, and one that has started is never un-placed. A status report that is seconds old can un-place a revision whose fetch has just begun: the agent cancels it and deletes those seconds of bytes. The revision is placed again only once a report shows room above the reserve. So "a revision with bytes is never un-placed" holds for the bytes in the last report, not for those on the disk. | inferred |
| The agent is away | Only the agent deletes, so files stay. After 5 minutes the controller stops counting the node. When the agent returns it follows its spec. | read: `plan.go:41` |
| A fetch stops half-way at the floor | The revision stays `Failed` with its bytes, as today. It is not un-placed, since dropping a part-fetched model is the thrash this design avoids. | read: `decide.go:261-263` |
| The old cache is deleted while old pods run | Their files stay until the last mount goes. An old pod that is rescheduled is refused at admission. Step 5 exists to prevent this. | measured |
| Rollback after the old cache is gone | Create it again. Nodes whose files are gone fetch again, in waves. | inferred |
| The node cannot hold two revisions | The new cache shows `NoRoom` for it. Roll by node pool. | inferred |
| Cache and template in one apply | The workload runs short by `maxUnavailable` for as long as the fetch takes. With 0 the new pods wait in `ContainerCreating` and the old ones keep serving. | measured: 3 of 4 available during a 43 s rollout, and old pods serving through a rollout that stalled for 120 s |
| Both of two caches fit a new node only one at a time | The one whose revision name sorts first stays. To choose, give the new cache a selector for the new pool. | inferred |
| More new caches in flight on a pool than its nodes have free revision slots | A deadlock. Each new cache takes a slot on the next `rollout.maxConcurrentNodes` nodes with room, so a cache that starts later takes the last slots on nodes an earlier one has not reached. Every node fills before any new cache covers its pool, no new cache gets to `Ready`, step 5 deletes no old cache, and nothing moves. Each stuck cache shows `Ready=False` with reason `NoRoom`, `status.nodes.ready` equal to `desired`, `fetching` 0, and `noRoom` above 0, and each node of the pool lists 64 revisions. The [quickstart](../quickstart.md#several-caches-at-once) says to roll at most as many caches per pool at once as a node has free slots, and to get out by deleting the new caches started last. Placement is not changed for it: one order across caches for a node's last slots would remove it, and is not built. | measured by the scale test on 29 Dec 2026, 100 nodes, 50 new caches per pool at once at the default wave, each node at 50 of its 64 slots: 0 of 200 new caches `Ready`, every node at 64, nothing moved for 2 minutes ([scale.md](../scale.md)) |

## Test plan with pass marks

| Check | Pass mark |
|---|---|
| kind e2e, two caches, a Deployment with `maxUnavailable: 0` | After B is Ready, available replicas never fall below the wanted count during the rollout. Each ReplicaSet's pods carry one revision. |
| kind e2e, undo | Completes with no node reporting `Fetching`. |
| kind e2e, A deleted | A's revision is out of every spec within 30 s, and gone from a node within 30 s of its last unmount. A pod that still mounts it reads its files. |
| kind e2e, `NoRoom` | With a reserve set above the node's free share, the cache shows `noRoom` equal to the node count and reason `NoRoom`. |
| `Plan` unit cases | A full node is counted in `noRoom` and `Ready` is `False`. A new node that got two revisions and fits one keeps the first by name, un-places the other, and loses its taint when the first is Ready. Three plans in a row over the same input write nothing after the first. A revision with bytes is never un-placed. |
| Size | `TestLargestNodeCacheFitsInEtcd` still reports 223 bytes. |
| `Plan` benchmark at the envelope | Within 10% of 316 ms on the same machine, and no write when converged. |
| CSI unit | An authorized namespace gets the new message, and any other gets today's. |

## PRs in landing order

| PR | What | Verify | Operator review |
|---|---|---|---|
| LC1, built | Docs and one e2e step: the rollout in the quickstart, api.md says a source change is refused, the PLAN outline is rewritten, a GitOps note. No product code. | The first three e2e marks | no |
| LC2, built | `status.nodes.noRoom`, reason `NoRoom`, the metric phase. Reports only, places nothing differently. | Unit cases, the kind `NoRoom` check, size test | no |
| LC3, built | The un-place rule | Unit cases, benchmark, a kind run with a new node | **yes**: it changes what placement writes |
| LC4, built | The mount error | CSI unit | **yes**: it changes what an agent tells a pod |

LC1 can land alone and is most of the value. LC2 turns a silent state into a visible one. LC3 and LC4 can each be dropped without harm to the others.

## OnDemand

`strategy: OnDemand` is a placement input, not a CSI feature: the node is chosen by the pod that lands on it. The half that makes a pod wait for a fetch exists today (read: `server.go:240`). The missing half is the controller reading bound pods to place a revision, and then the question of when it leaves again, which is eviction. Building one without the other gives disks that only fill. It waits for a user who has more models than disk.

## Left for the second half

Peer-to-peer fetch between nodes and the L2 mirror. Rollouts are where they would help most, since every node needs the same new bytes at once, and at the default wave 1000 nodes take hours. The open question is whether the opt-in mirror already covers it. `OnDemand` with eviction, and a condition that says a branch has moved, wait for a user who asks.

## Unconfirmed

- The kind runs were single runs with models of 29 KB and 350 MB, on two workers, with no GPU and no autoscaler.
- The un-place rule is built. Unit cases cover its name order and that it does not flap. On kind the test writes the new node's first reports itself, so no run has shown a real agent reporting too small a disk.
- Settled for Karpenter v1.15.3 on 24 Dec 2026. It makes nodes only for a pod the scheduler marked `Unschedulable`, so it ignores a gated pod, whose reason is `SchedulingGated` (read: `pkg/utils/pod/scheduling.go`). It never removes a node that registers and keeps its startup taint: it has no initialization timeout and does not consolidate such a node (read: `liveness.go`, `statenode.go`). On kind, with its KWOK provider, it kept one for 16 minutes ([hack/autoscale/run.sh](../../hack/autoscale/run.sh) with `LONG=1`). Cluster Autoscaler counts such a node as unready, and removes an unready node that has been unneeded for 20 minutes (read in its FAQ, not run).
- Argo CD and Flux behaviour is from their docs. No GitOps tool was run. That Flux reads a custom resource's `Ready` condition as health is from memory.
- That a quota can bound the number of ModelCaches in a namespace was not tried.
- That a serving engine names the model by its path, which is the reason for a fixed mount path, is from memory.
- Whether users accept one object per revision. It is the cost of this design.

## Decisions for the owner

| # | Decision | Recommendation |
|---|---|---|
| 1 | A new revision is a new ModelCache, and the source stays immutable | Yes |
| 2 | No workload watching, no scheduling gate, no write to a user's object | Yes, accepting that a one-apply rollout waits for the fetch, and runs short by `maxUnavailable` for that long |
| 3 | `revisionPolicy: Track` is not built and PLAN's sketch of it is withdrawn | Yes |
| 4 | No eviction: no LRU, no watermarks, no priority | Yes |
| 5 | `noRoom` is added, and `Ready` turns `False` with `NoRoom` | Both. A cache that is `Ready` today with a full node beside it turns `False` on upgrade, which is the truth a pod on that node meets. The cost: one full node holds up `kubectl wait` in step 2 until it is freed or leaves the selector. The smaller choice is the count alone, with `Ready` as it is. |
| 6 | The un-place rule, LC3 | Yes |
| 7 | The mount error, LC4 | Yes, last |
| 8 | `OnDemand` waits and the enum stays `Prefetch` | Yes |

## Sources

- Code at commit `0bd3bac`, cited by file and line above.
- [PLAN.md](../PLAN.md), the Phase 2 outline and the scale envelope. [baseline.md](../baseline.md), the fetch time. [Decision 0003](0003-compile-cache.md), `NodeFull` for compile caches.
- Argo CD docs: sync options (`Replace`, `Force`), resource health, sync waves. Flux docs: the Kustomization API, `spec.force` and `spec.wait`.
- Kubernetes docs: Deployment rolling update, pod scheduling gates.
