# Scale test: KWOK nodes on kind

Two runs on 29 Dec 2026 with [hack/scale/run.sh](../hack/scale/run.sh), against the [scale envelope](PLAN.md#scale-envelope-design-targets-checked-by-hackscale) and the pass marks of [PR6](PLAN.md#pr6-placement-controller-and-node-labels), on the same VM. Each node count ran on a new cluster. The first run (**before**) found the items in [Found, and what was done](#found-and-what-was-done). The second (**after**) ran with items 1, 2, 4 and 5 fixed and item 3 documented.

**After the fixes the controller stays up at 1000 nodes at the chart's default memory limit of 256 MiB,** through the initial placement, 5 minutes of steady state, a restart of both pods, a new node, a new cache and a rollout wave. Its heap goal was at most 193 MiB, against 289 MiB in the run where the cgroup killed it. The steady-state and Node patch marks pass at every size. **The 60 s convergence mark now passes at 100 nodes, on a quieter host, and is still missed at 300 and 1000.** On this VM the API server is the limit: it gave ModelWarm 11 to 91 writes a second over a fill, as the VM's other tenants left it 1 to 2.6 cores, and filling 1000 nodes with 200 caches took 5,722 writes.

## Result

| Mark (PR6) | Run | 100 nodes | 300 nodes | 1000 nodes |
|---|---|---|---|---|
| Steady state, no change: ModelWarm writes at most 5 QPS | before | 0 writes in 60 s; 0.5 QPS counting the Lease | 0 writes in 660 s; 0.5 QPS counting the Lease | not measured: the controller was in an OOM crash loop |
| | after | 0 writes in 60 s; 0.5 QPS counting the Lease | 0 writes in 300 s; 0.5 QPS counting the Lease | 0 writes in 300 s; 0.49 QPS counting the Lease |
| Full convergence at most 60 s with simulated agents, wave raised to the pool size | before | 91 s initial, 95 s rollout wave | 270 s initial, 290 s rollout wave | 642 s initial, through repeated OOM kills; rollout wave not run |
| | after | 32 s initial, 35 s rollout wave | 68 s initial, 112 s rollout wave | 506 s initial, 692 s rollout wave |
| The same at the default wave of 4 | before | 109 s initial, 158 s rollout wave | 191 s initial, 262 s rollout wave | not run |
| | after | 47 s initial, 53 s rollout wave | 134 s initial, 186 s rollout wave | not run |
| A full rollout wave makes at most 2 Node patches per node per revision change | before | 0.06: at most 3 patches on one node for its 50 changes; 0.18 in decision 0005's flow | 0.06, at either wave | 0.04 in the initial placement; rollout wave not run |
| | after | 0.06, 0.08 at wave 4; 0.16 in decision 0005's flow | 0.06, at either wave | 0.04: at most 2 patches on one node for its 50 changes |

Verdict after: steady state and Node patches pass at every size. Full convergence passes at 100 nodes and misses 60 s at 300 and 1000.

Times before and after compare only where the API server got as much CPU. At 1000 nodes it used 1.2 cores on average in the initial placement before and 1.4 after. With the wide wave it used 1.1 cores before and 2.5 after at 100 nodes, and 0.9 before and 2.3 to 2.6 after at 300 nodes, as the host's other tenants were quieter, so much of that gain is the host's. The [sweep](#what-limits-convergence) compares the write bound on one cluster within one hour. Node patches and memory compare at any CPU. Write counts mostly do, but with writes in flight they grow as the API server slows (item 7).

The 60 s mark is judged on the wave raised to the pool size. At the default `rollout.maxConcurrentNodes: 4` a cache fills its pool 4 nodes at a time, so the time grows with the pool by design ([0005](decisions/0005-rollouts-and-disk-cleanup.md), [0006](decisions/0006-peer-fetch.md)), and no pool larger than a few waves can meet 60 s that way.

**Convergence** is the first moment, polled every 250 ms from the harness's informers, at which all of these hold:

- Every target cache is `Ready=True` with `ready == desired ==` its pool's size, and `noRoom == silent == 0`.
- No other cache is left.
- Every node's `NodeCache` spec lists exactly its pool's revisions, and its status reports each `Ready`.
- Every node's ready labels are the 16 that placement keeps, and no node has the warming taint.

It is timed from the phase's first create or delete.

## Found, and what was done

The before run's evidence for each item is in its run directory (see [Evidence](#evidence)).

1. **The controller was OOMKilled at 1000 nodes, and then could not start. Fixed.** 1000 nodes, 200 caches, 50 revisions per node, the chart's defaults (256 MiB limit, no `GOMEMLIMIT`). The leader's heap grew with the `NodeCache` objects, to 155 MiB in use and 222 MiB resident, and the cgroup killed it 9 minutes into the initial placement. Each new leader then listed every object again and was killed within about 30 s of starting. That happened even once nothing was left to change: both pods went into `CrashLoopBackOff`, with `oom_group_kill 6` in each pod's `memory.events` against a `memory.max` of 268435456. `scale heap` decoded the cluster's 1001 Nodes and 1000 NodeCaches as the controller's cache holds them:

   | Held in memory | Heap |
   |---|---|
   | Nodes and NodeCaches as cached | 107 MiB |
   | the same, plus the deep copy that placement's `List` from the cache makes on every reconcile | 197 MiB |
   | the cache without `managedFields` | 39 MiB |

   `managedFields` is 17 KB of a NodeCache's 33 KB. Done:
   - The controller's cache drops `managedFields` from every object (`cache.TransformStripManagedFields`). No reconciler reads them: server-side apply works from the API server's copy.
   - Placement lists from the cache without a copy (`client.UnsafeDisableDeepCopy`), so it must change nothing it lists. One write did: the warming taint's patch decoded the API server's answer into the cached Node. It now goes through a Node of its own. The tests deep-compare every object Plan and the reconciler were given, before and after, and fail on any change.
   - The controller sets the Go runtime's memory limit to 90% of its cgroup's `memory.max`, unless `GOMEMLIMIT` is set, and logs it as `goMemoryLimit`.
   - The default limit stays 256 MiB. At 1000 nodes the heap goal (`go_memstats_next_gc_bytes`, about twice the live heap) was at most 168 MiB in the initial placement and 193 MiB in the rollout wave, against 264 to 289 MiB before. The leader's working set was at most 208 MiB, and no container restarted.
   - The restart at 1000 nodes: the new leader took the lease 3.1 s after both pods were deleted, its informers synced in 11.5 s, and its first placement reconcile came 13.8 s after the deletion.
2. **Placement wrote one at a time** (the 60 s miss). **Fixed, at 4 writes in flight; the miss remains.** A reconcile now sends up to `--placement-writes` (default 4) at once. Each node's writes stay in order: its ready labels, then the warming taint, then its `NodeCache` spec. Every node's writes go before any `ModelCache` status, so a cache says `Ready` only once its labels are sent. A node whose label write fails still gets its spec, as before, unless that spec drops a revision the node still advertises with a ready label. That spec waits for the next reconcile, so the agent never deletes files a label still sends pods to. Once the reconcile's context ends no write starts, and its error lists 5 errors and counts the rest. The bound of 4 comes from a sweep at 300 nodes, in [What limits convergence](#what-limits-convergence): from 16 in flight on, filling the caches took longer than one at a time.
3. **Decision 0005's rollout deadlocks at the default wave when more new caches are in flight than a node has free slots. Documented; placement is unchanged.** 100 nodes, 50 caches per pool, each node at 50 of its 64 revisions. All 50 new caches were created at once with wave 4, each run as [the quickstart's](quickstart.md#8-move-to-a-new-model-version) flow says: create the new cache, wait until it is Ready, delete the old one. Within 57 s every node held 64 revisions, 14 new ones each, in 3 to 7 different subsets per pool. No new cache was Ready on its whole pool (0 of 200), so no old cache was deleted, and nothing moved for 2 minutes. Deleting the old caches released it, and it converged 109 s later. A wave of 4 places each cache on the next 4 nodes with room. So a cache that starts later takes room that an earlier cache needs on the nodes its wave has not reached yet. With the wave raised to the pool size, every node of a pool gets the same caches in the same reconcile, and the same flow converged: in 257 s with all 50 in flight, and 266 s with 14 at a time (after: 128 s and 116 s). The quickstart's [Several caches at once](quickstart.md#several-caches-at-once) and 0005's failure modes now say to roll at most as many caches per pool at once as a node has free slots, how to count them, what a stuck rollout shows in `status.nodes`, and how to get out.
4. **The mirror reconciler deleted a token Secret on every pass. Fixed.** In direct mode, each pass deleted the copy in the other mode's namespace, even for a revision that has no token. The audit log showed 6,670 `DELETE secrets` in `modelwarm-system` over the before 100-node run, all 404: 900 to 1,200 per rollout wave, and 200 after each restart, where they were the only writes. Now the reconciler deletes that copy once per revision per process. Nothing writes a copy in the other mode's namespace while the process runs, and a mode switch restarts the controller, so the first pass after the switch still deletes every stale copy. After, over the 100-node run: 1,404, all 404. That is 200 for each new set of 200 revisions, 200 after the restart, and 4 for the new caches.
5. **The resolver and the mirror reconciler were serial. Fixed: 4 workers each.** 200 new caches took 31 to 100 s to resolve, against a Hub that answers in under a millisecond: `to_resolved` p50 was 14 to 50 s. Both reconcilers are safe for different keys at once: each resolve writes its own cache and creates a shared revision with `AlreadyExists` handled, namespaces are added to a revision under its `resourceVersion` and retried on a conflict, and the mirror reconciler writes only its own revision and token copy. When the origin asks one resolve to wait, with a 429's `Retry-After` or `RateLimit` window, every resolve with the same token waits as long before it asks again, so more workers never send a rate-limited origin more requests than one did. After, at the wave of the pool size: `to_resolved` p50 8.2 to 10.3 s at 300 nodes and 26.5 to 27.5 s at 1000, where the API server, not the resolver, set the pace.
6. **The real agent wrote in steady state, which the harness does not simulate. Fixed.** Every 30 s it reads the disk's free space and each revision's resident bytes, and it wrote its status when either differed by a byte. Any other writer on the store's disk moves the free space, so that is a write per node every 30 s: 33 QPS at 1000 nodes, above the 5 QPS mark (calculated). Now a change of only those two counts is written at once if it is 1% of the disk or of the revision, or 1 GiB if that is less, and otherwise once 10 minutes have passed since the last write. At 1000 nodes that is at most 1.7 QPS while the changes stay small (calculated). Any other change is written at once, as before, with the exact counts. Measured on 29 Dec on kind, one worker whose store shares the VM's busy root disk, no pod starting or stopping, 10 minutes each: 20 and 19 writes without the fix, and 1 with it, for a real drop of 0.8 GB. So on a node whose free space keeps moving that much, the writes stay. On a GPU node with two models Ready and no pod starting, it wrote 0 times in 10 minutes ([30 Dec run](baseline.md#a-faster-gpu-node-7b-and-14b-30-dec)).
7. **A faster placement writes more while caches fill. Not changed: a batch period did not help.** Seen in the sweep below. When a reconcile takes less time, more reconciles run while revisions resolve and nodes report, and each writes a state that changed less: the same `NodeCache` spec several times as revisions become fetchable, the same status as each node reports. At 16 in flight placement wrote twice the objects it wrote at 1, and those writes slowed the resolver's, which share the API server, so revisions became fetchable later still. Tried on 29 Dec: placement waits a set time after an event before it plans, as kube-controller-manager's `--endpointslice-updates-batch-period` does, so one reconcile takes in a burst of changes. 300 nodes, the wave raised to the pool size, 4 writes in flight, one cluster, after a first run that created the revisions:

   | Wait | Fill s | Placement writes in the fill |
   |---|---|---|
   | none | 128, 132 | 1,643, 1,714 |
   | 0.5 s | 128, 150 | 1,577, 1,519 |
   | 1 s | 106, 177 | 1,570, 1,720 |
   | 3 s | 89, 136 | 1,558, 1,500 |

   Two runs at one setting differ by as much as the settings do. A reconcile of a fill took 20 s or more at p50, far longer than any of these waits, so the events of a burst already collapse into the next one. The option was not kept. It may still help where the API server answers fast, which this VM cannot show.

## What limits convergence

**Before**, placement was one reconciler on one queue key. Each reconcile planned everything, then sent its writes one after another: ready labels, taints, `NodeCache` specs, then every changed `ModelCache` status. In the phases that converged, placement had a write in flight for 71 to 100% of the phase. These shares come from the audit log, which times each request from the API server's receipt to its response. A phase took about the number of placement writes times the time of one write:

| Phase, before | Placement writes | ms a write | Phase s |
|---|---|---|---|
| 100 nodes, initial, wave 4 | 2,257 | 48 | 109 |
| 100 nodes, initial, wave 26 | 967 | 94 | 91 |
| 100 nodes, rollout, wave 26 | 1,032 | 91 | 95 |
| 300 nodes, initial, wave 4 | 5,489 | 35 | 191 |
| 300 nodes, rollout, wave 4 | 5,541 | 47 | 262 |
| 300 nodes, initial, wave 75 | 1,746 | 154 | 270 |
| 300 nodes, rollout, wave 75 | 1,831 | 158 | 290 |
| 1000 nodes, initial, wave 250 | 3,603 | 127 | 642, with OOM restarts |

**After**, placement keeps 4 writes in flight, and the API server is the limit. The sweep ran the initial placement at the wave of the pool size and then the teardown on one 300-node cluster, with `--placement-writes` set on the Deployment between runs. Each run but the first found the revisions already there from the run before, so the resolver only authorized them:

| Writes in flight | Fill s | Placement writes in the fill | Probe p50 ms in the fill | Teardown s |
|---|---|---|---|---|
| 1 | 159, 116 | 1,422, 1,268 | 73, 47 | 73, 73 |
| 2 | 98, 123 | 1,506, 1,431 | 80, 104 | 64, 43 |
| 4 | 127, 152 | 1,681, 1,845 | 237, 225 | 49, 40 |
| 8 | 147, 122 | 2,102, 1,954 | 324, 289 | 37, 27 |
| 16 | 200 | 2,985 | 459 | 34, 34 |
| 32 | 390 | 5,553 | 596 | 23 |

- The teardown writes the same objects at any bound, about 700, and gets faster with it: from 9 to 32 writes a second. So the API server had room for more writes in flight.
- The fill does not. From 1 to 8 its times are within the noise of the VM, and from 16 on it is slower than one at a time, with up to 4 times the writes (item 7).
- The probe, one small ConfigMap patch a second, shows what everyone else's writes cost meanwhile: 3 to 5 times as long at 4 in flight as at 1.
- Priority and fairness barely queued: at 32 in flight a request of the service accounts' priority level waited 5 ms on average, while a write took 658 ms at p50. The API server's CPU, not its queues, was full.
- The first run of the sweep, at 16, also had to create the 200 revisions: it took 751 s for 7,200 placement writes, and KWOK's node leases fell behind, so up to 133 of the 300 nodes were `NotReady` for a while. A `NotReady` node gets no new revision, so the fill waited for them.

4 keeps the fill as fast as one at a time and the teardown 1.5 to 1.8 times as fast, below the bounds where the fill slowed.

KWOK's leases also fell behind at 1000 nodes, in the rollout wave at 4 in flight, from 2 minutes in. The cluster recorded about 1,000 `NodeNotReady` events in 7 minutes, and 178 nodes were `NotReady` at one look. ModelWarm wrote 12.8 times a second in that wave, against 11.3 in the initial placement, which had no `NotReady` node, and the API server used up to 2.6 cores. A kubelet's lease goes through the same API server, so on a control plane this small, a large rollout can delay node heartbeats.

The time of one write comes from the VM ([The machine](#the-machine)). Before, a fixed probe, one small ConfigMap patch a second, took 6 to 27 ms at p50 when the host was quieter, and 85 to 97 ms when the host's other tenants used 2 of its 4 cores, with a p99 up to 1.35 s. The kind node, which holds the API server, etcd, KWOK and the controller, got 0.7 to 3.7 cores. The fill writes at least one `NodeCache` spec and one Node label patch per node, one placement status per cache, and about 6 writes per cache for the resolver and the mirror reconciler. At 1000 nodes that is about 3,400 writes, so converging in 60 s needs about 57 writes a second with no write more than needed (calculated). ModelWarm got 11 a second in the 1000-node run, and 75 to 91 over the 100-node fills on a quiet host. The 1000-node fill made 5,722 writes, 1.7 times the least. The controller's CPU is not the limit: the leader used 0.03 to 0.4 cores on average, and its reconciles spent almost all their time waiting for writes.

## What ran

- **Cluster:** kind v0.31 with one node (`kindest/node:v1.35.0`), and KWOK v0.8.0, which keeps 100, 300 or 1000 Node objects Ready with no kubelet. Each node is padded to a GPU node's size: 68 labels, 25 images, `nvidia.com/gpu`, 14.8 KB of JSON. KWOK writes each node's status every 600 to 610 s.
- **ModelWarm:** the chart as shipped, with its default limits: 2 controller replicas, a 256 MiB memory limit, no CPU limit. `huggingFace.endpoint` points at a fake Hub in the cluster that answers every revision with two files, one of them 15 GB. Every controller runs: resolver, mirror reconciler in direct mode, placement, revision GC. No agent pod runs, since the DaemonSet's selector matches no KWOK node. Before: branch `test/scale-kwok`, with the product code unchanged. After: branch `fix/controller-scale`, with placement at its default of 4 writes in flight, except in the sweep.
- **Agents:** one Go program, `scale run`, plays every node's agent using the API types:
  - Each node has its own `NodeCache` watch, with the field selector the real agent uses, and makes its own requests. The requests go under a service account bound to the chart's agent ClusterRole.
  - A node GETs each `ModelRevision` once, reports a new revision `Fetching`, and reports it `Ready` 1 s later.
  - While a fetch runs, a node writes at most once every 5 s, as the real agent does.
  - All the watches share one HTTP/2 connection pool, so the API server sees one client with N watches, not N clients with a connection each.
- **Load:** 4 pools of equal size with 50 caches each (200 in all), each cache its own repo, so each node holds 50 revisions.
- **Counting:** the API server writes an audit log of the controller's service account at `Metadata` level. It gives every write, its field manager and its time in the API server. The controller's own `rest_client_requests_total`, sampled every 5 s, agrees with it within 10% over the long phases of the full runs. The harness counts Node events as one watcher gets them, and samples the host, the kind node's cgroup, every container through the CRI, and the metrics of the API server and etcd.

## Other numbers

| | Run | 100 nodes | 300 nodes | 1000 nodes |
|---|---|---|---|---|
| Restart of both controller pods: lease taken, first placement reconcile, initial sync (container start to first reconcile) | before | 3.0 s, 4.3 s, 2.6 s | 2.4 s, 4.8 s, 3.8 s | each new leader OOMKilled about 30 s after its start |
| | after | 1.5 s, 2.6 s, 2.5 s | 2.2 s, 5.7 s, 4.4 s | 3.1 s, 13.8 s, 11.5 s |
| Writes in the 2 minutes after a restart | before | 201: 200 Secret deletes (item 4), 1 Event | 201, the same | |
| | after | 201, the same | 201, the same | 201: 200 Secret deletes, once per revision as the new process starts, 1 Event |
| New node to its complete `NodeCache` spec, to untainted | before | 0.6 to 3.6 s, 3.4 to 8.3 s | 1.3 to 18.7 s, 18.5 to 28.2 s | not run |
| | after | 0.6 to 1.1 s, 3.3 to 3.4 s | 0.6 to 1.3 s, 2.8 to 4.9 s | 3.1 to 3.6 s, 10.0 to 10.1 s |
| New cache to resolved, to its first `NodeCache` spec, to Ready at wave 4 | before | 0.3 to 0.8 s, 0.8 to 2.6 s, 17 to 20 s | 0.3 to 0.9 s, 1.2 to 4.1 s, 75 to 118 s | not run |
| | after | 0.3 s, 0.3 to 1.3 s, 25 to 27 s | 0.3 s, 0.6 to 1.7 s, 66 to 69 s | 0.4 s, 6.0 to 15.8 s, 391 to 395 s for 251 nodes |
| 200 new caches at the wave of the pool size: first `NodeCache` spec p50, max | before | 58 s, 78 s | 106 s, 202 s | 207 s, 345 s |
| | after | 16 s, 24 s | 28 s, 50 s | 147 s, 287 s |
| Leader memory: highest working set, the cgroup's peak | before | 96 MiB, 69 MB | 123 MiB, 111 MB | 252 MiB, then killed at 256 MiB |
| | after | 88 MiB, 60 MB before the restart | 98 MiB, 86 MB before the restart | 208 MiB, 203 MB before the restart |
| Leader heap goal, most | before | 77 MiB | 125 MiB | 289 MiB |
| | after | 56 MiB | 84 MiB | 193 MiB |
| Leader CPU: mean, highest 5 s sample | before | 0.2 to 0.3, 0.6 cores | 0.1 to 0.2, 0.7 cores | 0.1, 0.7 cores |
| | after | 0.03 to 0.4, 0.5 cores | 0.04 to 0.3, 0.5 cores | 0.05 to 0.3, 0.8 cores |
| Placement reconcile p50 in a wave of the pool size | before | 14 s initial, 32.5 s rollout | 35 s initial, 60 s or more in the rollout (the histogram's top bucket) | 45 s initial |
| | after | 3 s initial, 9.5 s rollout | 17.5 s initial, 15 s rollout | 9.5 s initial, 6.5 s rollout |
| Node events a second as one watcher gets them, mean and max | before | 3.7 and 29 (rollout, wave 26) | 4.8 and 40 (rollout, wave 4) | 5.8 and 45 (initial) |
| | after | 6.8 and 29 (rollout, wave 26) | 4.6 and 34 (rollout, wave 4), 7.5 and 96 (rollout, wave 76) | 20.0 and 60 (rollout), 18.7 and 102 (initial) |
| Node watch events the API server sent, all watchers | before | 26 a second (rollout, wave 26) | 35 a second (rollout, wave 4) | 78 a second (initial) |
| | after | 47 a second (rollout, wave 26) | 32 a second (rollout, wave 4), 52 (rollout, wave 76) | 123 a second (rollout), 115 (initial) |
| The controller's requests throttled (429) | before | 0 | 0 | 0 |
| | after | 0 | 0 | 0 |
| API server memory, most | before | 0.9 GB | 1.4 GB | 1.7 GB |
| | after | 1.8 GB | 1.9 GB | 2.4 GB |

The heap goal is `go_memstats_next_gc_bytes`: the heap size at which the collector runs next, about twice the live heap, and lower once the memory limit is near. Node events at 1000 nodes after include KWOK's status writes for the nodes that went `NotReady` and back.

## The machine

One VM with 4 vCPU, 15 GB of RAM and cgroup v2. It was shared with other work that the run could not stop: Go test binaries, a browser, Node.js, other kind clusters.

- **CPU:** the host was 54 to 100% busy over the runs. Its other tenants used up to 2.6 cores, the kind node 0.7 to 3.7 cores, and the harness under 0.4. The API server used 0.3 to 2.7 cores on average over a phase, and up to 3.4.
- **Waiting:** tasks in the kind node waited for a CPU 29 to 79% of the time (PSI `some`).
- **etcd:** fsync p99 stayed between 2 and 63 ms.
- **Disk:** before, it had 2 to 3 GB free and lost about 40 MB a minute to other tenants. That is why the before 1000-node run stopped after its initial placement rather than run again with a raised limit. After, it had 7 to 11 GB free.

So the times here are those of a contended machine. The write counts, Node patches and memory do not depend on it, but item 7 shows that with writes in flight the write counts do depend on how fast the API server answers.

## Not tested

- A real agent at scale: its probes, image pulls, compile caches. Its 30 s refresh was measured on one node (item 6), not on a GPU node or with a large model in the page cache.
- N agents as N processes with N connections, which would show the API server's cost of 1000 TCP and TLS connections.
- The agent's ValidatingAdmissionPolicy on `NodeCache` status writes. The harness's service account is not the agent's, so the policy does not match it.
- The mirror mode, gated repositories and their tokens, the Hub's rate limits, real fetch times. The shared hold on a 429 is tested by unit tests only.
- A real kubelet, a GPU, a control plane of several nodes, a cloud provider.
- Placement's write bound on an API server with CPU to spare: every bound ran on this VM, where the API server was the limit.
- At 1000 nodes: the initial placement and the rollout at the default wave, where each cache needs 63 waves to fill a pool of 250 (the new-cache phase ran 4 caches that way, in 394 s), decision 0005's flow, and any memory limit other than the default. At 300 nodes: decision 0005's flow.

## Evidence

The raw evidence stays outside the repository: audit logs, metrics, phase records and reports. Each run directory holds a `report.md`, which `hack/scale/run.sh report <dir>` writes again.

| Run | Phases |
|---|---|
| before, `run-100-20261229T005414Z` | every phase but `wave-0005`; steady 60 s |
| before, `run-100-20261229T012659Z` | `nodes,initial,wave-0005`: the deadlock of item 3, with the node specs at the stall in `deadlock-evidence/` |
| before, `run-300-20261229T013717Z` | default waves, steady 660 s, restart, new node, new cache. Its wide wave was cut short by a stall check that has since been fixed |
| before, `run-300-20261229T021027Z` | `nodes,initial-wide,wave-replace-wide,teardown` |
| before, `run-1000-20261229T022403Z` | `nodes,initial-wide`, then the crash loop. `oom-evidence/` has the pod states, logs, events and `scale heap`'s output |
| after, `run-300-20261229T035001Z` to `run-300-20261229T044504Z` | the sweep: `nodes,initial-wide,teardown` at each bound |
| after, `run-1000-20261229T045303Z` | `nodes,initial-wide,steady,restart,newnode,newcache,wave-replace-wide,teardown`; steady 300 s |
| after, `run-300-20261229T053754Z` | `nodes,initial,steady,restart,newnode,newcache,wave-replace,wave-replace-wide,teardown,initial-wide`; steady 300 s |
| after, `run-100-20261229T055955Z` | every phase but `wave-0005`; steady 60 s |
| batch period (item 7), `run-300-*` of 09:38 to 10:10 | `nodes,initial-wide,teardown` at each wait, with a patch that is kept with the evidence |
| idle agent (item 6) | the `NodeCache` watch of each 10 minutes |

## Rerun

```bash
# 100 nodes, every phase: about 30 minutes with the cluster's creation and deletion
NODES=100 SCALE_FLAGS="--steady 60s --stall 2m --timeout 20m" hack/scale/run.sh

# 300 nodes, the wave raised to the pool size: about 17 minutes
NODES=300 SCALE_FLAGS="--phases nodes,initial-wide,wave-replace-wide,teardown --stall 5m" hack/scale/run.sh

# 1000 nodes at the default limits: about 45 minutes
NODES=1000 SCALE_FLAGS="--phases nodes,initial-wide,steady,restart,newnode,newcache,wave-replace-wide,teardown --steady 5m --stall 5m" hack/scale/run.sh
```

It needs docker, kind, kubectl, helm, go, curl and python3. It keeps everything under `~/.cache/modelwarm-scale`, with its own kubeconfig, and deletes its cluster at the end unless `KEEP=1` is set. `CLUSTER` names the cluster and `SCALE_DIR` the directory. `HELM_FLAGS` passes flags to the chart's install, such as `--set controller.resources.limits.memory=1Gi`. To set placement's bound, patch `--placement-writes=N` into the controller Deployment's args. `scale run -h` lists the phases and flags. `scale heap --nodes <file> --nodecaches <file>` measures a cache's memory from `kubectl get -o json --show-managed-fields`.
