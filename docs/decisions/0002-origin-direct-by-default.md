# 0002: Nodes fetch from the origin by default; the regional mirror is opt-in

Status: accepted, 15 Dec 2026. Amended 19 Dec 2026: the nodes' token copies live in the node namespace, not the controller's (see [ARCHITECTURE](../ARCHITECTURE.md#8-security)). Partly supersedes [0001](0001-warm-the-start-path.md): weights no longer come only from the regional mirror. The rest of 0001 stands: the node store, warm-on-mount, the compile cache and image warming.

## Context

0001 made the regional mirror the only way to fill a node. A Job copies each revision from Hugging Face into an in-region S3 bucket once, and every agent reads that bucket with its node's cloud identity. That keeps tokens off nodes and reads the origin once per revision. It also has costs:

- **Nothing works without a bucket.** Trying ModelWarm needs an S3 bucket, write access for the Job and read access for every node.
- **The first node waits for a full extra copy.** The mirror Job streams each file as one request, so a revision takes as long as its largest file at single-stream speed (42 to 50 MB/s measured). No node starts fetching before the Job is done.
- **Everything after the fetch does not care where the bytes came from.** The store verifies every file against the manifest, whatever served it. The `hf` source already serves byte ranges and follows redirects to the CDN, which is all the store's parallel `Ensure` needs.

Measured on the playground's t3.large server node, with Qwen2.5-0.5B (7 files, 999,586,188 bytes):

| Path | Step | Time | Throughput |
|---|---|---:|---:|
| Direct | Hugging Face to node, 3 runs | 22.9 s, 23.4 s, 25.3 s | 43.7, 42.7, 39.5 MB/s |
| Direct | `ModelCache` created to node Ready | about 25 s | |
| Mirror | Job, Hugging Face to S3 | 21.5 s | 47 MB/s |
| Mirror | `ModelCache` created to `Mirrored=True` | 28 s | |
| Mirror | Node fetch, S3 to node | 14.7 s | 68.1 MB/s |

The throughput column is bytes over the whole fetch, including the verify pass. Both paths on this node are bound by its network, not by Hugging Face or S3. A t3.large has a baseline of about 0.5 Gbps and bursts above it. `curl` from the same node read one file at 44 MB/s and then 30 MB/s on a second run. With 8 ranges it read 152 MB/s for 6.5 s, then 53 MB/s once the burst ran out. On the GPU node class the agent's direct path was not measured. Phase 0's arm a downloaded 15.2 GB from Hugging Face in 97 s (157 MB/s) on the g5.2xlarge. That is close to the NVMe write cap (166 to 175 MB/s) that also bounds a fetch from the mirror (147 to 156 MB/s). So one node is not expected to fill more slowly from the origin.

## Decision

**Nodes fetch from the origin by default. The mirror is on if, and only if, the controller runs with `--mirror-bucket`.** Everything after the fetch is unchanged: the store, verification, placement waves, labels, the taint, the CSI mount and warm-on-mount.

### One switch, carried per revision on each node

The controller's flag is the only switch. Placement writes it into every entry it places as `NodeCache.spec.revisions[].source`, `Origin` or `Mirror`. The agent fetches from where the entry says. It does not infer the mode from the `ModelRevision`.

The field costs one enum per entry. It is the smallest plumbing that keeps the invariant: **while mirroring is on, an agent never reads the origin, not even before the mirror is done.** If the agent inferred the mode from `status.mirror`, a lagging informer could show it the `NodeCache` entry before the `ModelRevision`'s mirror status. The agent would then read Hugging Face while mirroring is on. With the field, a `Mirror` entry whose revision is not mirrored yet stays `Pending` with `waiting for mirror`.

The switch can be flipped on a live cluster without losing data:

- **Revisions nodes already list stay.** They are rewritten to the new source. Placement adds no new node until the revision can be read from that source, and the cache reports `Pending` meanwhile. The store is content-addressed, so a revision that is Ready stays Ready, and nothing is fetched again.
- **A running fetch whose entry changes source is cancelled.** The next fetch reads the rest from the new source, and the chunks already written stay. When the mirror is turned on, the origin is not read again.

### Placement waits until nodes can fetch

In mirror mode, a cache places its revision once the revision is mirrored, as before. In direct mode, it places it once `ModelRevision.status.origin` is set. The controller sets that once some namespace is authorized, and, for a gated repo, once the token Secret exists. So a node is never sent to the origin before its token is there.

### Gated repos in direct mode

- The controller copies the token of one `ModelCache` in an authorized namespace into the Secret `mw-cred-<revision>` in the node namespace, which holds only what agents read and the readers they start. The Secret is owned by the `ModelRevision`.
- Its name goes into `status.origin.credentialsSecret`, and placement copies it into `NodeCache.spec.revisions[].credentialsSecret`. A public repo has no Secret, and the field stays empty.
- The agent reads that Secret by name, with `get` only, in the node namespace. It has no `list` or `watch`. The chart grants that rule only when the mirror is off.
- **Rotation.** The controller compares the copy with its source when it reconciles the revision, and at least every 24 hours, as often as the resolver rechecks access. It updates the copy if the token changed. The agent reads the Secret each time it starts a fetch.
- The Secret is deleted when no authorized cache names a token any more, when the revision is mirrored, or with the revision.
- **In mirror mode nothing changes.** The copy exists only while the mirror Job runs, and only the Job reads it.

### Origin load and errors

- **`rollout.maxConcurrentNodes` is the Hugging Face rate-limit guard.** In direct mode, each node that holds a revision downloads it. A cache's `maxConcurrentNodes` (default 4) bounds how many of its nodes fetch at once, and each node makes at most `--workers` ranged reads at a time.
- **A 429 or 5xx from Hugging Face** fails the fetch. The node shows `Failed` with the error. The agent retries after the delay in `Retry-After` when there is one, and otherwise backs off from 10 s to 5 minutes. Chunks already written are kept.
- **`--hf-endpoint` is on the agent too**, for an in-house proxy of the Hub. The chart sets both binaries from `huggingFace.endpoint`.

## Consequences

- **ModelWarm runs with no cloud resources.** `helm install` with no bucket fills nodes straight from Hugging Face.
- **The token tradeoff.** In direct mode, every agent can read every copied token in the node namespace. The Secret names are made per revision at run time, and the chart cannot list them in a Role, so the rule covers the namespace. A node that holds no gated revision can still read every token. An agent is already privileged and root on its node, so a compromised agent owns the node either way. The tokens widen that reach to the Hugging Face accounts behind them. With the mirror on, only the mirror Job reads a token, and nodes have no access to Secrets at all.
- **Origin traffic grows with node count.** A revision on N nodes is downloaded N times. Behind a NAT gateway, every node's download is billed per GB.
- **`NodeCache.status.io.mirrorReadBps` is absent in direct mode.** No mirrored revision is placed, so there is nothing to probe.
- **More status.** `ModelRevision.status.origin`, and `source` and `credentialsSecret` on each `NodeCache` entry.

### When to turn the mirror on

- **Many nodes.** The origin is read once per revision, not once per node, and S3 in the nodes' region serves reads at 345 to 679 MB/s on the nodes measured.
- **Gated models in a shared cluster.** Tokens stay off the nodes.
- **Hugging Face rate limits or outages.** A mirrored revision fills new nodes while the Hub is slow or down.
- **Nodes far from the origin, or paying for egress.** Cross-region or NAT traffic is paid once, and an S3 gateway endpoint keeps the reads in region.
