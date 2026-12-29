# Scale test: KWOK nodes on kind

Run on 29 Dec 2026 with [hack/scale/run.sh](../hack/scale/run.sh), against the [scale envelope](PLAN.md#scale-envelope-design-targets-checked-by-hackscale) and the pass marks of [PR6](PLAN.md#pr6-placement-controller-and-node-labels). Each node count ran on a new cluster.

**At 1000 nodes the controller does not stay up at the chart's default memory limit of 256 MiB.** Its cache of Nodes and NodeCaches alone takes 107 MiB, and each placement reconcile copies all of it. Below that size the steady-state and Node patch marks pass. The 60 s convergence mark is missed at every size, because placement sends its writes one at a time.

## Result

| Mark (PR6) | 100 nodes | 300 nodes | 1000 nodes | Verdict |
|---|---|---|---|---|
| Steady state, no change: ModelWarm writes at most 5 QPS | 0 writes in 60 s; 0.5 QPS counting the Lease | 0 writes in 660 s; 0.5 QPS counting the Lease | not measured: the controller was in an OOM crash loop | pass at 100 and 300, for the controller |
| Full convergence at most 60 s with simulated agents, wave raised to the pool size | 91 s initial, 95 s rollout wave | 270 s initial, 290 s rollout wave | 642 s initial, through repeated OOM kills; rollout wave not run | **miss** |
| The same at the default wave of 4 | 109 s initial, 158 s rollout wave | 191 s initial, 262 s rollout wave | not run | miss, bounded by the wave by design |
| A full rollout wave makes at most 2 Node patches per node per revision change | 0.06: at most 3 patches on one node for its 50 changes; 0.18 in decision 0005's flow | 0.06, at either wave | 0.04 in the initial placement; rollout wave not run | pass where measured |

The 60 s mark is judged on the wave raised to the pool size. At the default `rollout.maxConcurrentNodes: 4` a cache fills its pool 4 nodes at a time, so the time grows with the pool by design ([0005](decisions/0005-rollouts-and-disk-cleanup.md), [0006](decisions/0006-peer-fetch.md)), and no pool larger than a few waves can meet 60 s that way.

**Convergence** is the first moment, polled every 250 ms from the harness's informers, at which all of these hold:

- Every target cache is `Ready=True` with `ready == desired ==` its pool's size, and `noRoom == silent == 0`.
- No other cache is left.
- Every node's `NodeCache` spec lists exactly its pool's revisions, and its status reports each `Ready`.
- Every node's ready labels are the 16 that placement keeps, and no node has the warming taint.

It is timed from the phase's first create or delete.

## Found, not fixed

Product code is unchanged on this branch. The evidence for each item is in the run directories (see [Evidence](#evidence)).

1. **The controller is OOMKilled at 1000 nodes, and then cannot start.** 1000 nodes, 200 caches, 50 revisions per node, the chart's defaults (256 MiB limit, no `GOMEMLIMIT`). The leader's heap grew with the `NodeCache` objects, to 155 MiB in use and 222 MiB resident, and the cgroup killed it 9 minutes into the initial placement. Each new leader then listed every object again and was killed within about 30 s of starting. That happened even once nothing was left to change: both pods went into `CrashLoopBackOff`, with `oom_group_kill 6` in each pod's `memory.events` against a `memory.max` of 268435456. `scale heap` decoded the cluster's 1001 Nodes and 1000 NodeCaches as the controller's cache holds them:

   | Held in memory | Heap |
   |---|---|
   | Nodes and NodeCaches as cached | 107 MiB |
   | the same, plus the deep copy that placement's `List` from the cache makes on every reconcile | 197 MiB |
   | the cache without `managedFields` | 39 MiB |

   `managedFields` is 17 KB of a NodeCache's 33 KB. Proposed, any of: (a) a cache transform that drops `managedFields` (`cache.TransformStripManagedFields` in `cmd/controller/main.go`), (b) placement lists with `client.UnsafeDisableDeepCopy` and treats what it gets as read-only, (c) `GOMEMLIMIT` set from the container's limit, so the collector runs before the cgroup kills, (d) a larger default limit. (a) and (b) together would hold about 40 MiB where 200 MiB is held now (inferred from the table).
2. **Placement writes one at a time** (the 60 s miss). Seen in every phase, in [What limits convergence](#what-limits-convergence). A new node also waits for the reconcile in flight: at 300 nodes two of four new nodes got their spec in 1.3 and 1.8 s, and the other two in 18.6 s. Adding one node also writes every cache that selects it, twice: 400 status writes for 4 nodes. Proposed: send a reconcile's `NodeCache` applies and `ModelCache` status applies concurrently, bounded (for example 16 in flight), with each node's labels still before its spec. That divides the write time by the concurrency until the API server saturates.
3. **Decision 0005's rollout deadlocks at the default wave when more new caches are in flight than a node has free slots.** 100 nodes, 50 caches per pool, each node at 50 of its 64 revisions. All 50 new caches were created at once with wave 4, each run as [the quickstart's](quickstart.md#8-move-to-a-new-model-version) flow says: create the new cache, wait until it is Ready, delete the old one. Within 57 s every node held 64 revisions, 14 new ones each, in 3 to 7 different subsets per pool. No new cache was Ready on its whole pool (0 of 200), so no old cache was deleted, and nothing moved for 2 minutes. Deleting the old caches released it, and it converged 109 s later. A wave of 4 places each cache on the next 4 nodes with room. So a cache that starts later takes room that an earlier cache needs on the nodes its wave has not reached yet. With the wave raised to the pool size, every node of a pool gets the same caches in the same reconcile, and the same flow converged: in 257 s with all 50 in flight, and 266 s with 14 at a time. Proposed: (a) the docs say to roll at most as many caches per pool at once as a node has free slots (64 minus its revisions) and free space for; (b) or placement gives a node's last slots in one order across caches, such as by creation time, so every node holds the same first ones.
4. **The mirror reconciler deletes a token Secret on every pass.** In direct mode, each pass deletes the copy in the other mode's namespace, even for a revision that has no token (`internal/controller/mirror/reconciler.go:145`). The audit log shows 6,670 `DELETE secrets` in `modelwarm-system` over the 100-node run, all 404. That is 900 to 1,200 per rollout wave, and 200 after each restart, where they were the only writes. Each one adds a round trip to a serial reconciler. Proposed: delete that copy only when the revision holds a token, or once per revision per process.
5. **The resolver and the mirror reconciler are serial.** 200 new caches took 31 to 100 s to resolve, against a Hub that answers in under a millisecond: `to_resolved` p50 was 14 to 50 s. That delays the first `NodeCache` spec by the same amount. Each new cache takes passes of the resolver, the mirror reconciler and the revision GC: about 6 writes and 4 Secret deletes. Proposed: `MaxConcurrentReconciles` of 4 to 8 for the `modelcache` and `mirror` controllers.
6. **The real agent may write in steady state, which the harness does not simulate.** It refreshes `freeBytes` and `residentBytes` every 30 s, and writes its status when either differs (`internal/agent/nodecache/decide.go:33,310,327`). Both are exact byte counts. On a store disk that nothing else writes, with a page cache that does not change, that means no write. Otherwise it means up to one write per node every 30 s: 33 QPS at 1000 nodes, above the 5 QPS mark (calculated). Proposed: measure it on a real node, and if the counts move, report them only when they change by more than a threshold, such as 1 GiB or 1%.

## What limits convergence

Placement is one reconciler on one queue key. Each reconcile plans everything, then sends its writes one after another: ready labels, taints, `NodeCache` specs, then every changed `ModelCache` status. In the phases that converged, placement had a write in flight for 71 to 100% of the phase. These shares come from the audit log, which times each request from the API server's receipt to its response. A phase takes about the number of placement writes times the time of one write:

| Phase | Placement writes | ms a write | Phase s |
|---|---|---|---|
| 100 nodes, initial, wave 4 | 2,257 | 48 | 109 |
| 100 nodes, initial, wave 26 | 967 | 94 | 91 |
| 100 nodes, rollout, wave 26 | 1,032 | 91 | 95 |
| 300 nodes, initial, wave 4 | 5,489 | 35 | 191 |
| 300 nodes, rollout, wave 4 | 5,541 | 47 | 262 |
| 300 nodes, initial, wave 75 | 1,746 | 154 | 270 |
| 300 nodes, rollout, wave 75 | 1,831 | 158 | 290 |
| 1000 nodes, initial, wave 250 | 3,603 | 127 | 642, with OOM restarts |

The write count is ModelWarm's, and it grows with the nodes. A wave raised to the pool size made 1.5 to 2.3 `NodeCache` specs and as many label patches per node, and 3 to 4 status writes per cache. The time of one write comes from the VM ([The machine](#the-machine)). A fixed probe, one small ConfigMap patch a second, took 6 to 27 ms at p50 when the host was quieter. It took 85 to 97 ms when the host's other tenants used 2 of its 4 cores, with a p99 up to 1.35 s.

At 10 ms a write, which an API server with CPU to spare could give (inferred, not measured here), the 3,603 placement writes of the 1000-node initial placement would still take 36 s, over several rounds. The controller's CPU is not the limit: the leader used 0.1 to 0.4 cores on average, and its reconciles spent almost all their time waiting for writes.

## What ran

- **Cluster:** kind v0.31 with one node (`kindest/node:v1.35.0`), and KWOK v0.8.0, which keeps 100, 300 or 1000 Node objects Ready with no kubelet. Each node is padded to a GPU node's size: 68 labels, 25 images, `nvidia.com/gpu`, 14.8 KB of JSON. KWOK writes each node's status every 600 to 610 s.
- **ModelWarm:** the chart as shipped, with its default limits: 2 controller replicas, a 256 MiB memory limit, no CPU limit. `huggingFace.endpoint` points at a fake Hub in the cluster that answers every revision with two files, one of them 15 GB. Every controller runs: resolver, mirror reconciler in direct mode, placement, revision GC. No agent pod runs, since the DaemonSet's selector matches no KWOK node.
- **Agents:** one Go program, `scale run`, plays every node's agent using the API types:
  - Each node has its own `NodeCache` watch, with the field selector the real agent uses, and makes its own requests. The requests go under a service account bound to the chart's agent ClusterRole.
  - A node GETs each `ModelRevision` once, reports a new revision `Fetching`, and reports it `Ready` 1 s later.
  - While a fetch runs, a node writes at most once every 5 s, as the real agent does.
  - All the watches share one HTTP/2 connection pool, so the API server sees one client with N watches, not N clients with a connection each.
- **Load:** 4 pools of equal size with 50 caches each (200 in all), each cache its own repo, so each node holds 50 revisions.
- **Counting:** the API server writes an audit log of the controller's service account at `Metadata` level. It gives every write, its field manager and its time in the API server. The controller's own `rest_client_requests_total` agrees with it within 4%. The harness counts Node events as one watcher gets them, and samples the host, the kind node's cgroup, every container through the CRI, and the metrics of the API server and etcd.

## Other numbers

| | 100 nodes | 300 nodes | 1000 nodes |
|---|---|---|---|
| Restart of both controller pods: lease taken, first placement reconcile, initial sync (container start to first reconcile) | 3.0 s, 4.3 s, 2.6 s | 2.4 s, 4.8 s, 3.8 s | each new leader OOMKilled about 30 s after its start |
| Writes in the 2 minutes after a restart | 201: 200 Secret deletes (item 4), 1 Event | 201, the same | |
| New node to its complete `NodeCache` spec, to untainted | 0.6 to 3.6 s, 3.4 to 8.3 s | 1.3 to 18.7 s, 18.5 to 28.2 s | not run |
| New cache to resolved, to its first `NodeCache` spec, to Ready at wave 4 | 0.3 to 0.8 s, 0.8 to 2.6 s, 17 to 20 s | 0.3 to 0.9 s, 1.2 to 4.1 s, 75 to 118 s | not run |
| 200 new caches at the wave of the pool size: first `NodeCache` spec p50, max | 58 s, 78 s | 106 s, 202 s | 207 s, 345 s |
| Leader memory: highest working set, the cgroup's peak | 96 MiB, 69 MB | 123 MiB, 111 MB | 252 MiB, then killed at 256 MiB |
| Leader CPU: mean, highest 5 s sample | 0.2 to 0.3, 0.6 cores | 0.1 to 0.2, 0.7 cores | 0.1, 0.7 cores |
| Placement reconcile p50 in a wave of the pool size | 14 s initial, 32.5 s rollout | 35 s initial, 60 s or more in the rollout (the histogram's top bucket) | 45 s initial |
| Node events a second as one watcher gets them, mean and max | 3.7 and 29 (rollout, wave 26) | 4.8 and 40 (rollout, wave 4) | 5.8 and 45 (initial) |
| Node watch events the API server sent, all watchers | 26 a second (rollout, wave 26) | 35 a second (rollout, wave 4) | 78 a second (initial) |
| The controller's requests throttled (429) | 0 | 0 | 0 |
| API server memory, most | 0.9 GB | 1.4 GB | 1.7 GB |

## The machine

One VM with 4 vCPU, 15 GB of RAM and cgroup v2. It was shared with other work that the run could not stop: Go test binaries, a browser, Node.js, another kind cluster.

- **CPU:** the host was 64 to 100% busy over the runs. Its other tenants used up to 2.6 cores, the kind node 0.7 to 2 cores, and the harness under 0.4. The kind node holds the API server, etcd, KWOK and the controller. The API server used about 1 core on average and up to 2.4.
- **Waiting:** tasks in the kind node waited for a CPU 30 to 79% of the time (PSI `some`).
- **etcd:** fsync p99 stayed between 2 and 63 ms.
- **Disk:** it had 2 to 3 GB free and lost about 40 MB a minute to other tenants. That is why the 1000-node run stopped after its initial placement rather than run again with a raised limit.

So the times here are those of a contended machine. The write counts, Node patches and memory do not depend on it.

## Not tested

- A real agent: its probes, its 30 s refresh (item 6), image pulls, compile caches.
- N agents as N processes with N connections, which would show the API server's cost of 1000 TCP and TLS connections.
- The agent's ValidatingAdmissionPolicy on `NodeCache` status writes. The harness's service account is not the agent's, so the policy does not match it.
- The mirror mode, gated repositories and their tokens, the Hub's rate limits, real fetch times.
- A real kubelet, a GPU, a control plane of several nodes, a cloud provider.
- At 1000 nodes: steady state, restart, new node, new cache, every rollout wave, and any memory limit other than the default. At 300 and 1000 nodes: decision 0005's flow.
- The default wave at 1000 nodes. Each cache would need 63 waves to fill a pool of 250.

## Evidence

The raw evidence stays outside the repository: audit logs, metrics, phase records and reports. Each run directory holds a `report.md`, which `hack/scale/run.sh report <dir>` writes again.

| Run | Phases |
|---|---|
| `run-100-20261229T005414Z` | every phase but `wave-0005`; steady 60 s |
| `run-100-20261229T012659Z` | `nodes,initial,wave-0005`: the deadlock of item 3, with the node specs at the stall in `deadlock-evidence/` |
| `run-300-20261229T013717Z` | default waves, steady 660 s, restart, new node, new cache. Its wide wave was cut short by a stall check that has since been fixed |
| `run-300-20261229T021027Z` | `nodes,initial-wide,wave-replace-wide,teardown` |
| `run-1000-20261229T022403Z` | `nodes,initial-wide`, then the crash loop. `oom-evidence/` has the pod states, logs, events and `scale heap`'s output |

## Rerun

```bash
# 100 nodes, every phase: about 30 minutes with the cluster's creation and deletion
NODES=100 SCALE_FLAGS="--steady 60s --stall 2m --timeout 20m" hack/scale/run.sh

# 300 nodes, the wave raised to the pool size: about 17 minutes
NODES=300 SCALE_FLAGS="--phases nodes,initial-wide,wave-replace-wide,teardown --stall 5m" hack/scale/run.sh

# 1000 nodes: at the default limit the controller is OOMKilled in the initial placement, about 15 minutes in
NODES=1000 SCALE_FLAGS="--phases nodes,initial-wide,steady,restart,newnode,newcache,wave-replace-wide,teardown --steady 11m --stall 5m" hack/scale/run.sh
```

It needs docker, kind, kubectl, helm, go, curl and python3. It keeps everything under `~/.cache/modelwarm-scale`, with its own kubeconfig, and deletes its cluster at the end unless `KEEP=1` is set. `HELM_FLAGS` passes flags to the chart's install, such as `--set controller.resources.limits.memory=1Gi`. `scale run -h` lists the phases and flags. `scale heap --nodes <file> --nodecaches <file>` measures a cache's memory from `kubectl get -o json --show-managed-fields`.
