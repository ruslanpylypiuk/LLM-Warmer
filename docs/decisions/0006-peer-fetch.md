# 0006: Peer-to-peer fetch is not built now, and a fleet is filled by a wider wave

Status: accepted, 24 Dec 2026, with all five recommendations in [Decisions for the owner](#decisions-for-the-owner). DS1 is built: the quickstart says [how many nodes should fetch at once](../quickstart.md#how-many-nodes-fetch-at-once). DS2 is built, as [the Hub client change](#the-hub-client-change-ds2) describes. It covers the last part of the roadmap item "Lifecycle and distribution". It answers the question that [0005](0005-rollouts-and-disk-cleanup.md#left-for-the-second-half) left open, whether the opt-in mirror already covers what peers were for. It replaces the first and last points of the Phase 3 outline in [PLAN.md](../PLAN.md#later-phases-outline-planned-in-detail-when-phase-1-lands).

Every claim carries one of three labels. **Measured** means run on 24 Dec 2026 on a 4-core VM. The runs went against the public Hub with headers and single bytes only, over loopback, or on a two-node kind cluster (Kubernetes v1.35.0). No GPU and no cloud were used. Numbers measured earlier on a GPU instance are quoted from [baseline.md](../baseline.md) and [PLAN.md](../PLAN.md) and say so. **Read** means read in code at commit `5ba7506`, with file and line, or on a public page, with its link. **Inferred** means neither. Every fleet time and every dollar figure is inferred. They come from a model whose inputs are listed.

## Recommendation

1. Do not build peer-to-peer fetch now.
2. A fleet is slow because of the wave, `rollout.maxConcurrentNodes`, and not because of where the bytes come from. The mirror with the wave raised to the pool size fills 1000 nodes in the time of one mirror Job plus one node, and it takes the Hub tokens off the nodes.
3. In direct mode the wave is held down by the Hub's request quota, and the agent spends one request per 64 MiB chunk where one per file would do. Fix that in the Hub client, and tell users in the docs how far the wave can go.
4. Peers would add a listener on every GPU node, serving load on inference nodes, new API fields and new placement logic. The users they would serve are those with a thin or paid path to the origin, many nodes, and no bucket or Hub proxy. No such user is known.
5. The smallest peer design is written down below with its security model and its tests, so that it can be built when such a user appears.

## The question

Every node of a pool needs the same bytes. In direct mode each node reads them from Hugging Face. The Phase 3 outline says to fetch each blob once per cluster and let agents serve it to each other.

1. How long does it take to warm 2, 10, 100 and 1000 nodes today, and what does it cost in origin traffic?
2. Which parts of that does something that exists already fix?
3. If peers are built, what is the smallest version, and how does a serving agent know that the caller may read the bytes?

## What limits a fleet today

### One node

A node fills at the rate of its disk, from either source (measured earlier, on g5.2xlarge with a 15.24 GB model).

| Fact | Number | Where |
|---|---|---|
| Fetch from Hugging Face | 140.9 s in one run. In three later runs the fetch ended 133 to 134 s after the node was labelled | [baseline.md](../baseline.md) |
| Fetch from the S3 mirror | 147 to 156 MB/s, then 33 s of verification, about 130 s in all | [PLAN.md](../PLAN.md), "Agent throughput" |
| NVMe write cap | 166 to 175 MB/s | same |
| NVMe read cap | 325 to 345 MB/s | same, and baseline.md |
| S3 in the region | 1.1 to 1.25 GB/s | baseline.md |

So on this instance no source can fill a node faster than another. A peer reads from the same kind of disk, at 345 MB/s at most, and shares that among the nodes it serves.

### The wave

`placement.Plan` lets `maxConcurrentNodes` nodes of a cache fetch at once, 4 by default (read: `internal/controller/placement/plan.go:401`, `api/v1alpha1/modelcache_types.go:130-133`). The limit does not look at the source, so it holds in mirror mode too. The mirror section of the quickstart does not tell users to raise it (read: `docs/quickstart.md:372-392`). [0002](0002-origin-direct-by-default.md) names the wave as the guard against the Hub's rate limit.

### The Hub's quota in direct mode

The Hub counts requests to `/resolve/` in fixed windows of 5 minutes (read: [Hub rate limits](https://huggingface.co/docs/hub/rate-limits)).

- **Before DS2 the agent spent one request per chunk** (measured). `/resolve/` answers 302 to a signed CDN address. The response carries `ratelimit-policy: "fixed window";"resolvers";q=3000;w=300` for an anonymous caller. Eight ranged reads through `/resolve/`, as the agent makes them (read: `internal/source/hf/hf.go:172-197,206-212`), took eight from the remaining count. Three ranged reads sent straight to the signed address returned 206 and took none. The signed address said it was valid for 3600 s.
- **A chunk is 64 MiB and a node runs 8 workers** (read: `internal/store/ensure.go:21-22`). A 16 GB model is 239 chunks. A node that takes 133 s for 15.24 GB makes about 512 requests per window over its whole cycle, and about 671 while it downloads at 150 MB/s (inferred).
- **So the quota sets the widest useful wave** (inferred from the two points above).

| Hub plan | Requests per 5 minutes | Widest wave |
|---|---|---|
| Anonymous, per public IP | 3,000 | 4 to 5 |
| Free | 5,000 | 7 to 9 |
| PRO | 12,000 | 17 to 23 |
| Team | 20,000 | 29 to 39 |
| Enterprise | 50,000 | 74 to 97 |
| Enterprise Plus | 100,000 | 149 to 195 |

The table counts one request per chunk, as the client made them before DS2. DS2 makes it one per file.

The quota is per token, or per public IP without one, and the wave is per cache. Two caches that roll at once share one quota. Past the quota the agent waits and retries (read: `hf.go:257-283`, `internal/agent/nodecache/decide.go:412-420`), so a wider wave gives no more speed. An anonymous cluster moves at most 0.67 GB/s in total, whatever its size. The page marks the anonymous and Free numbers as subject to change.

### The mirror

One Job per revision copies the model to a bucket, and agents read the bucket with the node's cloud identity. The Job reads each file as one stream with 4 files at a time (read: `internal/controller/mirror/copy.go:15,40`). It copied 15.24 GB in 359 s, 42 MB/s (measured earlier, PLAN.md). That is the mirror's weak point. A first rollout of a 140 GB model waits about 55 minutes for the Job (inferred). The bucket has room for the rest. S3 documents at least 11,000 GET requests per second per prefix (read: [S3 performance](https://docs.aws.amazon.com/AmazonS3/latest/userguide/optimizing-performance.html)), and 1000 nodes at 150 MB/s make about 2,200 (inferred).

### What a peer transfer costs

Probes with a scratch program, kept outside the repository. A server offers one blob over HTTP with `Range`, and a client fetches it as the agent does, with 8 workers and 64 MiB chunks.

| Probe | Conditions | Result |
|---|---|---|
| Plain HTTP, loopback | 2 GiB blob on tmpfs, 5 runs, both ends on the same 4 cores, the machine busy | 1866 MB/s median (1339 to 2819). Server 0.15 CPU-seconds per GB |
| Mutual TLS 1.3 with pinned keys, loopback | same | 619 MB/s median (482 to 965). Server 1.90 CPU-seconds per GB (1.84 to 2.02), client 1.16 |
| Mutual TLS between pods on two kind nodes | 512 MiB blob, 4 runs, kindnet | 392 to 912 MB/s. Server 2.57 to 2.75 CPU-seconds per GB |
| A client with a key that is not pinned | kind | Refused in the handshake: `remote error: tls: bad certificate` |
| NetworkPolicy that admits only labelled pods to the port | kind | An unlabelled pod's connection timed out. Labelled pods still fetched |
| A projected token with the audience `modelwarm-peer`, sent to TokenReview | kind, one run | Authenticated, with the node name in `authentication.kubernetes.io/node-name`. The API server refused the same token as a login. After the pod was deleted the review called the token invalid. A plain service account may not create a TokenReview |

Every sha256 matched. The limit in each transfer was CPU, so MB/s on this VM says little about a GPU node. The CPU cost per GB is the result. Serving two nodes at 150 MB/s each over TLS takes 0.6 to 0.8 of a core on the serving node (inferred from the rows above).

## The problem in numbers

Inputs, each with its source:

- One node takes 133 s per 15.24 GB from the origin and 130 s from the mirror. The mirror Job runs at 42 MB/s. Time grows in step with size. All three are measured on one instance type and scaled (inferred).
- Models of 16, 65 and 140 GB take one node 2, 9 and 20 minutes. The Job takes 6, 26 and 55 minutes.
- A wave is a batch. Each batch takes one node's time.
- With peers, 4 nodes read the origin first. After that, every node that holds the model serves 2 others at once. The fan-out of 2 is the read cap over the write cap, 345 over 170 MB/s.
- A NAT gateway charges $0.045 per GB in us-east-1, and traffic between zones costs $0.01 per GB on each side (read: pages that quote [VPC pricing](https://aws.amazon.com/vpc/pricing/), see [Unconfirmed](#unconfirmed)). A gateway endpoint to S3 has no charge (read: [S3 gateway endpoints](https://docs.aws.amazon.com/vpc/latest/privatelink/vpc-endpoints-s3.html)).

Time until every node is Ready (inferred, the model above):

| Model | Nodes | Direct, wave 4 | Direct, wave 16 | Mirror, wave 4 | Mirror, wave = nodes | Peers, fan-out 2 |
|---|---|---|---|---|---|---|
| 16 GB | 2 | 2 min | 2 min | 9 min | 9 min | 2 min |
| 16 GB | 10 | 7 min | 2 min | 13 min | 9 min | 5 min |
| 16 GB | 100 | 58 min | 16 min | 63 min | 9 min | 9 min |
| 16 GB | 1000 | 9.7 h | 2.4 h | 9.6 h | 9 min | 16 min |
| 65 GB | 2 | 9 min | 9 min | 35 min | 35 min | 9 min |
| 65 GB | 10 | 28 min | 9 min | 53 min | 35 min | 19 min |
| 65 GB | 100 | 3.9 h | 66 min | 4.3 h | 35 min | 38 min |
| 65 GB | 1000 | 39.4 h | 9.9 h | 38.9 h | 35 min | 66 min |
| 140 GB | 2 | 20 min | 20 min | 75 min | 75 min | 20 min |
| 140 GB | 10 | 61 min | 20 min | 1.9 h | 75 min | 41 min |
| 140 GB | 100 | 8.5 h | 2.4 h | 9.2 h | 75 min | 81 min |
| 140 GB | 1000 | 84.8 h | 21.4 h | 83.8 h | 75 min | 2.4 h |

How to read it:

- **Direct, wave 16** needs a PRO plan or higher today. With one request per file it would fit the anonymous quota (inferred: a 16 GB model in about 15 files costs a wave slot about 32 requests per window in place of 512).
- **Mirror** times include the Job. A second pool, or a node that joins later, does not pay it again.
- **The mirror at the default wave is no faster than direct mode.** The wave is the whole difference between 9.6 h and 9 min.
- **Peers** beat the mirror for the first rollout of a large model on few nodes, because the Job is slow. They lose from about 100 nodes up.
- No run had more than 2 nodes. A wave of 1000 has not been tried in any mode.

Traffic for one rollout (inferred, AWS prices, a cluster in private subnets behind a NAT gateway):

| Path | Bytes from the origin | 16 GB, 100 nodes | 16 GB, 1000 nodes | 65 GB, 1000 nodes | 140 GB, 1000 nodes |
|---|---|---|---|---|---|
| Direct | nodes × size | $72 | $720 | $2,925 | $6,300 |
| Mirror, S3 through a gateway endpoint | 1 × size | $0.72 | $0.72 | $2.92 | $6.30 |
| Peers, same zone | 4 × size | $2.88 | $2.88 | $11.70 | $25.20 |
| Peers across 3 zones with no zone preference, added | two thirds of the transfers cross a zone | $20 | $212 | $863 | $1,859 |

A NAT gateway carries 5 Gbps and scales to 100 Gbps (read: [NAT gateway basics](https://docs.aws.amazon.com/vpc/latest/userguide/nat-gateway-basics.html)). That is 4 nodes at 150 MB/s at first and 83 at most (inferred). A cluster without a NAT gateway pays none of these fees. The mirror also pays for the bucket's storage.

### Who this hurts today

No user has reported any of this. The groups are inferred from the tables.

| Who | What they meet | What helps |
|---|---|---|
| A pool of 2 to 10 nodes | Minutes, in any mode | Nothing is needed |
| A node that joins alone, as with an autoscaler | One node's time, bound by its disk | Nothing. A peer would not be faster |
| A fleet with the mirror on and the wave left at 4 | Hours, for no reason. 100 nodes and 65 GB take 4.3 h where 35 min would do | One line in the `ModelCache`, and docs that say so |
| A fleet in direct mode with no token or a Free token | A wave of 4 to 9, whatever they set. 100 nodes and 65 GB take 3.9 h | One request per file, or the mirror |
| A fleet in direct mode behind a NAT gateway | A fee that grows with the node count | The mirror |
| A fleet with a thin or paid path to the origin, many nodes, and no bucket and no Hub proxy | Hours and fees, and the mirror is closed to them | Peers. This is the only group that needs them |

## Decision

1. **Peer-to-peer fetch is not built now.** The outline stays in PLAN.md and points here.
2. **The docs give the numbers and say how to set the wave** (DS1). With the mirror, raise `maxConcurrentNodes` to the size of the pool. In direct mode, raise it by Hub plan with the table above. The default stays 4.
3. **The Hub client asks `/resolve/` once per file** and reads the chunks from the signed address until it expires (DS2). On a 429 it also reads the `RateLimit` header, which says how many seconds are left in the window (read: the rate limits page). Before DS2 it read only `Retry-After` (read: `hf.go:270,275-283`). Built.
4. **The mirror stays the answer for large fleets and for gated models.** Two gaps in it wait for a user who asks: a bucket on S3-compatible storage (DS3), and parallel ranged reads in the Job (DS4), which PLAN.md already lists as an open risk.
5. **No Dragonfly transport, no Spegel and no OCI route are added.** The PLAN line "Pluggable transport" is withdrawn.
6. **This record is opened again** when a user has more than about 20 nodes in a pool, a thin or paid path to the origin, and neither a bucket nor a Hub proxy. Below about 20 nodes a wave of 16 covers the pool in two batches, and the NAT fee for a 65 GB model is under $60 (inferred). It is also opened again if a run on GPU nodes shows a peer filling a node at least 20% faster than the mirror.
7. **If peers are built, they are built as described below.** They are opt-in and for direct mode only. They serve whole verified blobs only, and the controller chooses who may serve.

### What this decision does not do

- It does not make the first rollout of a large model through the mirror fast. The Job is the slow part until DS4.
- It does not lower the NAT fee of direct mode. Only one origin read per cluster does that, which means the mirror or peers.
- It does not help a cluster that can have no bucket and no proxy, beyond the wider wave that DS2 allows.
- It does not measure what a fetch does to a pod that serves on the same node. With the wave at the pool size, every node writes its disk and uses its network at the same time, during a rollout too. DS1 says so in the docs, and tells a pool that is serving to raise the wave in steps.
- It does not change the default wave. A wider default would break anonymous clusters until DS2 lands, and after that the safe width is still not measured.

## Alternatives considered

| Alternative | What it gives | What it costs | Verdict |
|---|---|---|---|
| **Raise `maxConcurrentNodes` and document it** | Time falls in step with the wave, in both modes. No code | In direct mode the Hub quota caps it (table above) and the NAT fee still grows with the node count. Every node still holds the Hub tokens (read: 0002, "The token tradeoff") | Do it now, as DS1 |
| **One `/resolve/` request per file** | In direct mode the quota stops binding for most fleets. The widest wave is then set by the NAT gateway and the CDN | A change to how every node talks to the Hub. The CDN's rate per node and per cluster is not measured. Hugging Face also caps bytes per account through a separate egress allowance (read: [download analytics](https://huggingface.co/docs/hub/download-analytics)), with no numbers found per plan | Do it now, as DS2 |
| **The existing mirror** | One origin read per revision. No Hub token on any node. The bucket serves any wave. No fee inside the region | Needs a bucket and a node identity that may read it. S3 only, with the default credential chain and no endpoint setting (read: `internal/source/s3/s3.go:75-85`, `charts/modelwarm/values.yaml:23-28`). The Job runs at 42 MB/s | Keep. It is what large fleets should use |
| **A pull-through cache of the Hub in the cluster**, for example [Olah](https://github.com/vtuber-plan/olah) | One origin read per block, no bucket. `huggingFace.endpoint` already exists as a chart value (read: `values.yaml:15`, `cmd/agent/main.go:94`) | Measured with Olah 0.5.6 on loopback, one run, with the two request shapes ModelWarm uses. A ranged read of `/resolve/` returned 206 with the Hub's bytes, and the second read came from the cache. The revision request with `?blobs=true` came back without `size`, `blobId` and `lfs`, which the controller needs to build a manifest (read: `hf.go:72`). A cached read still sent one HEAD to the Hub. So it works for the agents and not for the controller, and the chart has one endpoint for both. It is one more service to run, and the token goes to it | Not now. A second endpoint value for agents is a small change if a user asks |
| **Dragonfly as the transport** | Piece-level peer-to-peer, a CNCF graduated project, with native `hf://` downloads in `dfget` since 2026 (read: [CNCF, April 2026](https://www.cncf.io/blog/2026/04/06/peer-to-peer-acceleration-for-ai-model-distribution-with-dragonfly/), [v2.5.0](https://www.cncf.io/blog/2026/06/30/dragonfly-v2-5-0-is-released/), [the Hugging Face integration](https://d7y.io/docs/operations/integrations/hugging-face)) | A manager, a scheduler, seed peers, a client on every node, MySQL and Redis (read: [Helm install](https://d7y.io/docs/getting-started/installation/helm-charts/)). ModelWarm installs one controller and one DaemonSet. The docs read here do not say how one peer decides that another may read a gated model. Not run | No. A user who already runs Dragonfly can ask, and the `source.Source` interface is where it would plug in (read: `internal/source/source.go:15-18`) |
| **Spegel** | A stateless peer mirror with no extra store (read: [Spegel](https://github.com/spegel-org/spegel)) | It serves what containerd holds, which is OCI content. ModelWarm's store is not that. Private images become readable by every node without a pull secret, and the FAQ says no good answer exists for that (read: [FAQ](https://spegel.dev/docs/faq/)). The README warns of an evolving API and no guaranteed support | No. It fits only the OCI route, and it removes the access check |
| **Models as OCI artifacts**, mounted as image volumes or as KServe Modelcars | The registry and the kubelet do the distribution. Image volumes are stable since Kubernetes 1.36 (read: [image volumes](https://kubernetes.io/docs/tasks/configure-pod-container/image-volumes/), [Modelcars](https://kserve.github.io/website/docs/model-serving/storage/providers/oci)) | Someone must package every model as an image and run a registry for it. It replaces the fetch and the store, not only the transport. PLAN.md lists OCI as a later source, and that is a different piece of work | No, not as an answer to this question |
| **Built-in peers between agents** | No bucket and no new service. Origin traffic of 4 model sizes. Faster than the mirror for a first rollout on up to about 100 nodes | A listener on every GPU node. Serving load on nodes that run inference. New API fields, placement logic and a second container. The Hub tokens stay on the nodes. See the design below | Not now. Built when decision 6 fires |

## The smallest peer design, if it is built

This section is the answer to "what is the smallest version worth building". Nothing in it is built or planned.

### Who picks the peer, and where that is stored

- **The controller lists who may serve.** Placement already knows which nodes are Ready for a revision, and it reads the zone from the Node. It writes up to 256 holders into `ModelRevision.status.peers`, under its own field manager.
- **Why there.** A `NodeCache` at its largest has 223 bytes to spare in its spec (measured: `TestLargestNodeCacheFitsInEtcd`), so a peer list per node does not fit. The largest `ModelRevision` is 1,420,902 bytes of the 1,572,864 allowed (measured: `TestLargestRevisionFitsInEtcd`), which leaves 151,962. A holder is a node name and a zone, 341 bytes at the longest names, so 256 holders take 87,296 bytes at worst (inferred). The agent already reads the `ModelRevision` of each revision it fetches (read: `internal/agent/nodecache/reconciler.go:318-335`).
- **Each agent publishes its own address and key** in `NodeCache.status.peer`. The status has 128 KiB reserved (read: `api/v1alpha1/nodecache_types_test.go:19`). The controller does not copy them. A fetching agent reads the holder's `NodeCache` by name, which its role allows today (read: `charts/modelwarm/templates/agent.yaml:16-25`).
- **One writer per field** stays true. Placement writes `status.peers` and `spec.revisions[].source`. An agent writes its own status. No agent lists all `NodeCache`s, so "agents watch one object each" holds.
- **The fetching agent picks from the list.** It takes a holder in its own zone first, then any other if cross-zone transfer is on.

### The shape of the wave

- `maxConcurrentNodes` keeps its meaning. It is the number of nodes that read the origin at once. They are the seeds. With several zones, the first seeds go to zones that have no holder.
- A node gets `source: Peer` once a holder exists. The number of nodes fetching from peers at once is the fan-out, 2 by default, times the number of listed holders.
- 1000 nodes take 7 rounds with a list of 256 holders, and 11 rounds with 64 (inferred). That is why the list is 256 long.

### What is served

- **Whole verified blobs only.** A blob enters `blobs/<alg>/<hex>` after its full hash matched (read: `internal/store/ensure.go:431-458`). The server serves from that directory and from nowhere else. It serves a blob only as part of a revision that this node reports Ready.
- **By digest, with `Range`.** The request names the revision and the blob. The client is the store's existing fetch loop behind the `source.Source` interface, so chunks, resume and the final hash are unchanged.
- **Not served.** Partial blobs, compile caches, images and manifests. The manifest comes from the API server, as today.

### Fallback to the origin

The agent never changes its source by itself. The spec names it (read: `internal/agent/nodecache/decide.go:216-218`). A node that cannot finish from peers reports the revision `Failed` with a peer reason. Placement then rewrites the entry to `source: Origin` when one of the `maxConcurrentNodes` slots is free. This keeps the origin load under the controller's limit, and it costs one more `NodeCache` write per fallback.

### Limits on serving

A serving node also runs inference. On the measured instance the disk reads 345 MB/s, and a late warm reader turned a 1.7 s weight load into 15.4 s and 50.3 s (measured earlier, baseline.md). The server is limited in four ways.

- **The server is a second container in the agent pod.** It is not root and not privileged. It mounts the store read-only and has its own CPU and memory limits. Blobs are world-readable (read: `ensure.go:451`). The CPU limit caps TLS work and with it the byte rate. Page cache filled by serving is charged to this container and reclaimed inside its limit (inferred from the 0.99 GB the agent's 512 MiB limit left resident, PLAN.md).
- **It pauses** while a warm reader runs on the node or a mount is being published. A paused server answers 503 and the caller moves to another holder.
- **It serves at most the fan-out number of callers**, and at most half of the read rate the agent measured, `status.io.diskReadBps`.
- **It does not drop pages after serving.** The same pages may be the warmed weights of a pod.

### Zones

Traffic between zones costs $0.02 per GB, both sides counted. That is less than the NAT fee and more than S3 through a gateway endpoint. Cross-zone transfer is off by default. Each zone then needs its own seeds.

### Data shapes

```yaml
apiVersion: modelwarm.io/v1alpha1
kind: NodeCache
metadata: {name: gpu-a-7}
spec:
  revisions:
    - name: hf-<16 hex>
      source: Peer                    # new value, beside Origin and Mirror
status:
  peer:                               # new, written by this node's agent
    address: 10.42.7.19:8443          # the server container's pod IP and port
    key: sha256:<64 hex>              # hash of the public key in its serving certificate
---
apiVersion: modelwarm.io/v1alpha1
kind: ModelRevision
metadata: {name: hf-<16 hex>}
status:
  peers:                              # new, written by placement, up to 256
    - {node: gpu-a-1, zone: us-east-1a}
    - {node: gpu-b-3, zone: us-east-1b}
```

```
GET /v1/revisions/hf-<16 hex>/blobs/sha256/<64 hex>     with Range
200 or 206   the bytes
403          the caller's NodeCache spec does not list the revision
404          this node does not hold the revision Ready, or the blob is not part of it
503          serving is paused or all slots are taken
```

## Trust and security

### What an agent may do today

It may get, list and watch every `NodeCache`, get every `ModelRevision`, and write the status of its own node's `NodeCache` only. A ValidatingAdmissionPolicy compares the object's name with the node name in the token (read: `agent.yaml:16-25,40-62`). In direct mode it may also get the Secrets of the node namespace, which hold a copy of the Hub token of every gated revision (read: `agent.yaml:100-117`, 0002). It may not read Nodes and may not create TokenReviews. Its pod is privileged and runs as root, and it is not on the host network.

### How a serving agent knows the caller may read a revision

The rule is the one PLAN.md sketched. A node may read a revision when the controller has put that revision in the node's `NodeCache.spec`. The server can check this with the rights it has today, by reading the caller's `NodeCache` by name. What it lacks is proof of which node is calling. The namespace check at mount time is not touched (read: [ARCHITECTURE.md](../ARCHITECTURE.md), section 8).

Gated models need nothing more. The controller resolved the revision with the user's token, and it places the revision only on nodes that a cache with that token selects. As with the mirror, bytes that are already in the cluster keep spreading after a Hub token is revoked.

### How the caller proves its node

| Option | How it works | New RBAC | Weak point |
|---|---|---|---|
| **A. Keys pinned through the API** | Each server container makes a key pair at start and publishes the hash in its own `NodeCache.status.peer`. Both sides of a connection present self-signed certificates. Each side reads the other's `NodeCache` and compares the hash | None | Trust rests on the status policy. A stolen agent API token can publish its own key and address for its node |
| **B. TokenReview** | The caller sends a projected service account token with the audience `modelwarm-peer`. The server asks the API server who it is and reads the node name from the answer (measured on kind) | `create` on `tokenreviews` for every agent | A bearer token can be replayed by whoever receives it (read: [the Kubernetes 1.37 post](https://kubernetes.io/blog/2026/08/28/kubernetes-v1-37-pod-certificates-and-cluster-trust-bundles/)). A false holder would collect tokens that are good at every other holder. It still needs server certificates |
| **C. Pod Certificates** | The kubelet makes the key and asks for a certificate for the pod. A signer in the ModelWarm controller issues it. Node restriction stops a node asking for another node's pods (read: the same post) | Controller: read `podcertificaterequests`, write their status, `sign` for its signer name, write a `ClusterTrustBundle`. Agent: none | Needs Kubernetes 1.37, where the feature is GA. It is off by default in 1.35. Kubernetes ships no signer, so ModelWarm would hold a CA key |
| **D. cert-manager or SPIRE** | An outside issuer gives each agent pod a certificate | Whatever the issuer needs | A dependency on every user cluster. ModelWarm issues its own webhook certificate to avoid one (read: ARCHITECTURE.md, section 8) |
| **E. The CSR API with a ModelWarm signer** | The agent creates a CertificateSigningRequest and the controller approves and signs it | Agent: `create` on `certificatesigningrequests`. Controller: `approve` and `sign` | The request is authenticated by the agent's API token, so it has A's weak point with more RBAC and a CA key |

Choose A if peers are built before Kubernetes 1.37 is the oldest supported version, and C after. A handshake with pinned keys worked on kind and refused an unknown key (measured). In A no token leaves a pod, so a false holder collects nothing.

### NetworkPolicy

The chart would ship a policy that admits only agent pods to the peer port. The agent pod is not on the host network (read: `agent.yaml`), so a pod policy applies to it. kind enforces it (measured). A cluster whose network plugin does not enforce policies is left with mutual TLS alone. The listener is off unless peers are on.

### What an attacker gains, compared with today

Peers run in direct mode only. Today's column is direct mode.

| Attacker holds | Today | With peers, option A |
|---|---|---|
| An agent's API token | Reads every copied Hub token, and with them every gated model from the Hub. Writes false status for its own node | The same. It can also publish a key and an address for its node. With them it can fetch from peers the revisions in that node's spec, which are bytes the Hub tokens already give it. It can also pose as a holder and serve wrong bytes. The digest check catches them, and each victim loses the transfer of one blob before it goes to the origin |
| A whole node | The above, and the node's disk | The same as the row above |
| A pod with no token | Reaches the agent's metrics and health ports | Reaches one more port, where the policy does not block it. It gets no bytes without a pinned key. The risk is a bug in the handshake or the HTTP server, which is why that code runs in a container with no privileges |
| Any of them | | Can hold serving slots on a holder, up to the per-caller limit |

With option C the first row loses its new part, since an API token alone cannot obtain a certificate.

The Hub tokens stay on every node, because any node may fall back to the origin. Only the mirror removes them.

### The Hub client change, DS2

Built on 24 Dec 2026, in `internal/source/hf/hf.go`.

- **One `/resolve/` request per file.** The `Source` that `Client.Source` returns keeps, for each file, the address where the first `/resolve/` answer ended after its redirects. The file's other chunks are read from that address. A Hub or a proxy that answers with the bytes itself leaves the `/resolve/` URL as the address, so every chunk asks `/resolve/`, as before DS2.
- **The readers of a file share one answer.** The store reads up to 8 chunks of a file at once. The first reader asks `/resolve/`, and the others wait for its answer. If the first reader's context ends before the answer comes, a waiting reader asks again. An error such as a 429 goes to every reader that waits for that answer, and the next reader asks again.
- **An expired address costs one request.** When the CDN refuses an address with 401 or 403, the readers it refused drop it, one of them asks `/resolve/` again, and each refused chunk is tried once more. A second refusal fails the chunk, and the fetch is retried as before.
- **An address belongs to one fetch.** The agent makes a `Source` for each fetch, with that fetch's token. So no address is shared between tokens, repos or commits, and each fetch passes the Hub's access check again for every file it reads. A `Source` keeps at most 256 addresses.
- **The token goes to the origin only.** It is sent to the endpoint's host and scheme only, and it is still dropped on a redirect to any other (read: `do` and `tokenToOriginOnly` in `hf.go`).
- **An address stays in memory.** It is a bearer credential for one file for up to an hour. Go's `*url.Error` names the URL a request failed at, which after a redirect is the signed address (read: `net/http/client.go` in Go 1.27). Before DS2 such an error could reach a node's status and log. The client now cuts that URL down to its scheme and host. It quotes an error body only when the origin sent it, because a CDN's error page can repeat the address.
- **A 429 waits for the end of the window.** The client waits for the longer of `Retry-After` and the `t` parameter of `RateLimit`. The Hub sends `RateLimit` in the form `"resolvers";r=<remaining>;t=<seconds until reset>` (read: the [rate limits page](https://huggingface.co/docs/hub/rate-limits), and measured on four `/resolve/` probes).

## Checked against the limits

| Limit | Result |
|---|---|
| etcd object size | Nothing changes now. With peers, `NodeCache.spec` gains no field and one enum value, `Peer`, which is shorter than the two it stands beside. So the 223 spare bytes hold (inferred). `ModelRevision` grows by at most 87,296 of its 151,962 spare bytes (inferred). A size test would pin both |
| One writer per field | Kept, as described above |
| Writes at 1000 nodes | This decision adds none. With peers, one rollout makes the same 1000 `NodeCache` spec writes as today, one more for each fallback, and one `ModelRevision` status write per plan pass while the list grows, 256 at most. A status write stores the whole object again, so a revision of the largest size would add up to 364 MB of etcd history before compaction (inferred). Each fetch reads a few `NodeCache`s by name |
| RBAC in user clusters | Nothing new. Peers with option A would add nothing either |
| A wave equal to the pool | 1000 nodes fetching at once has not been run. The API server load of 1000 agents reporting progress together is not measured |
| The Hub | DS2 lowers the request count. It does not raise the bytes a cluster may pull, which the CDN, the NAT gateway and the account's egress allowance bound |

## Failure modes

For the peer design, all inferred from the code paths named:

| Case | What happens |
|---|---|
| A holder dies during a transfer | The read fails. The store's fetch loop keeps the chunks that are done and asks the next holder for the rest. After three holders the revision is `Failed` and placement moves the node to the origin |
| A holder is slow | A stream under a minimum rate for 30 s is dropped and the next holder is tried |
| A holder drops the blob | A stream that is open finishes, since the file stays readable until it is closed. A new request gets 404 and the caller moves on |
| A holder restarts | It publishes a new key and address. A caller with the old ones fails the handshake, reads the `NodeCache` again and retries once |
| A holder serves wrong bytes | The blob fails its hash and never enters `blobs/`. The partial file is deleted (read: `ensure.go:438-442`). The node reports `Failed` and names the holder, and placement moves it to the origin. The cost is one blob's transfer, since the manifest has one hash per file and none per chunk |
| The list is stale | Entries are tried in turn. Placement removes a holder whose `NodeCache` is gone or no longer Ready |
| No holder in the zone | The node waits for a seed slot, unless cross-zone transfer is on |
| The serving node gets a pod | Serving pauses while the reader runs. Callers get 503 and move on |
| The policy is missing or not enforced | Other pods reach the port and fail the handshake |

For DS2:

| Case | What happens | Label |
|---|---|---|
| The signed address expires during a file | The CDN refuses the read. One reader asks `/resolve/` again, and each refused chunk is tried once more | measured, unit test |
| The CDN refuses the new address too | The chunk fails with `Unauthorized` after two `/resolve/` requests, and the fetch is retried as before DS2 | measured, unit test |
| The Hub stops redirecting, or answers the bytes itself | Every chunk asks `/resolve/`, as before DS2 | measured, unit test |
| A proxy stands at `huggingFace.endpoint` | A proxy that does not redirect is read as before DS2. Olah answered ranged reads without a redirect | measured, one run of Olah and a unit test |
| The Hub redirects to its own host first | A file that is not in LFS redirects to `/api/resolve-cache/` on the Hub's host. The client follows the chain and keeps its end. The quota counted the `/resolve/` request only | measured |
| The first reader of a file gives up | A reader that waits for its answer asks `/resolve/` again and reads the chunk | measured, unit test |
| The quota is still hit | The client waits for the longer of the `RateLimit` and `Retry-After` waits | measured for the headers, in a unit test. No real 429 was provoked |

## Test plan with pass marks

### DS2

Results of 24 Dec 2026. The unit tests are in `internal/source/hf/hf_test.go`. They passed 60 runs in a row with `-race`, and `make race` passed.

| Check | Pass mark | Result |
|---|---|---|
| Unit, a fake Hub that redirects and counts | One `/resolve/` request per file. Chunks are read from the redirect target | Passed. Two files in 11 chunks, 8 readers at once: 2 requests to `/resolve/` and 11 to the CDN. Through a redirect on the Hub's host first: 4 and 11. A Hub that answers with the bytes: 11 and 0 (`TestSourceAsksResolveOncePerFile`) |
| Unit, the fake CDN refuses after expiry | One new `/resolve/` request, and the file completes with the right hash | Passed. The address expires during the first 8 chunks, which are read at once. There are 2 requests to `/resolve/` in all, and the digest matches (`TestSourceResolvesAgainWhenTheAddressExpires`) |
| Unit, headers | No request to the CDN host carries `Authorization`. A 429 with only a `RateLimit` header waits its `t` seconds | Passed (`TestSourceAsksResolveOncePerFile`, `TestA429WaitsForTheQuotaWindow`) |
| Unit, added for DS2 | Readers outlive the first reader's context. An address serves no other token or commit. A source keeps at most 256 addresses. No error names a signed address | Passed (`TestSourceReadersOutliveTheFirstReadersContext`, `TestSourcesShareNoAddress`, `TestSourceKeepsAddressesOfBoundedNumber`, `TestErrorsNeverNameASignedAddress`) |
| Live, a small public model, anonymous | The remaining count in `ratelimit` falls by no more than the number of files plus 2 | Passed. `hack/storefetch` fetched `hf-internal-testing/tiny-random-gpt2` with the e2e's include, 6 files, in 64 KiB chunks, so its weights took 7 chunks. Between a probe before and a probe after, `r` fell by 7: 6 for the fetch and 1 for the second probe. The client before DS2 made it fall by 13 on the same fetch |
| kind e2e | Passes unchanged | Passed, all 31 steps, with `placement.diskReservePercent=10` and `agent.diskFloorPercent=5`. With the CI values the run stopped at its 12th step. The VM's shared disk had 15.87 GB of 82.09 GB free, under the 20% reserve, so placement gave a second cache no node. The first cache had fetched from the Hub in 1 s |

### Peers, if built

On this VM with kind, at no cost:

| Check | Pass mark |
|---|---|
| Three workers, a 350 MB model, wave 1, a local origin that counts bytes | The origin serves the model once, within 5%. The other two nodes become Ready from peers |
| A caller whose spec does not list the revision | 403 and no body bytes |
| A caller with a key that is not in its `NodeCache` | The handshake fails |
| A pod without the agent's labels | Cannot connect |
| The holder is deleted during a transfer | The fetching node becomes Ready, from another holder or the origin, and its files verify |
| A holder with one flipped byte in a blob | The fetching node never lists that blob, ends Ready from the origin, and its status names the holder |
| A warm reader runs on the holder | The served-bytes counter does not move while it runs |
| Size tests | `NodeCache` still reports 223 spare bytes. The largest `ModelRevision` with 256 holders fits |
| `Plan` benchmark at the envelope | Within 10% of the 316 ms that 0005 measured, and no write when nothing changed |

Only real hardware can show:

| Question | Pass mark, set now |
|---|---|
| Does a peer fill a node faster than the mirror, on an instance with a fast disk? | Peers are worth their cost only if a node fills at least 20% faster |
| 16 nodes and a 65 GB model, peers against the mirror with the wave at 16, the Job included | Peers finish in at most 0.8 of the mirror's time |
| What does serving two callers do to a pod on the serving node? | Weight load time and p99 time per token stay within 10% of the same pod on a node that serves nobody |
| TLS cost on the instance's own cores at its real link speed | Under one core at the capped rate |
| Cross-zone transfer | The measured rate, and the bill for a known byte count, match the $0.02 per GB above |
| DS2 at a wide wave | 16 nodes fetch anonymously with no 429 |

## PRs in landing order

| PR | What | Verify | Operator review |
|---|---|---|---|
| DS1, built | Docs only. Shorter forms of the tables above in the quickstart's mirror section, and a link to them in api.md at `rollout.maxConcurrentNodes`. PLAN.md Phase 3 rewritten to match this record | `make check` | no |
| DS2, built | `internal/source/hf` remembers the signed address per file, and reads `RateLimit` on a 429 | The DS2 marks, passed | **yes**: it changes how every node talks to the Hub |
| DS3, waits for a user | Chart values for an S3 endpoint and for credentials from a Secret | A kind run against a local S3-compatible server | **yes**: a new credential path |
| DS4, waits for a user | Parallel ranged reads in the mirror Job | The Job's rate on a GPU node, against 42 MB/s | no |
| PF1 to PF4, only after decision 6 fires | The API fields and size tests. The server container and the peer source. Placement of holders and the fallback. The chart, the policy and the kind checks | The peer marks | **yes**, each one |

DS1 can land alone and carries most of the value. DS2 can be dropped without harm to DS1, and the docs then keep the quota table.

## Unconfirmed

- Every fleet time comes from one instance type with a slow NVMe, scaled by size and node count. On faster disks the source may matter, and the Hub CDN's rate per node above 150 MB/s is not measured.
- No user has said they cannot use a bucket. The group that needs peers is inferred.
- One signed address served all 7 chunks of a 453,864-byte file, read by the store's 8 workers. On five larger public models, of 0.4 GB and up, three 1 MiB ranges read at one address each matched the same ranges read through `/resolve/`, all from one CDN host. Reuse of an address close to its expiry was not tried on the real CDN. A unit test covers the refusal that expiry would bring, so the CDN's real answer to an expired address, assumed to be 401 or 403, is not confirmed. It answered 403 to an address whose expiry or signature had been changed. The Hub can change this, and its quotas, at any time.
- Whether a 429 from the Hub carries `Retry-After` is not known. None was provoked. Four `/resolve/` probes all carried `RateLimit`, and the client waits for the longer of the two.
- The number of files per model sets the request count after DS2. Two listings recorded from the Hub have 7 files (Qwen2.5-0.5B, 21 chunks) and 11 files (Llama-3.1-8B, 249 chunks) for `*.json`, `*.safetensors` and `*.txt`. Larger models have more shards. They were not counted.
- The NAT and cross-zone prices are the us-east-1 rates as other pages quote them. The AWS pricing page loads its numbers with a script and was not read directly. How fast a NAT gateway scales from 5 to 100 Gbps was not read.
- Pod Certificates, Dragonfly, Spegel and KServe facts are from their pages. None was run. Olah was run once, on loopback, with two request shapes and one small public model.
- How Dragonfly decides which peer may read a gated model was not found in the pages read.
- Which managed clusters enforce NetworkPolicy without extra setup was not checked.
- That page cache filled by a second container is reclaimed inside that container's limit is from memory. So are the exact verbs a Pod Certificates signer needs.
- The 341 bytes per holder and the 364 MB of etcd history are arithmetic, not a test.
- The transfer probes ran on a busy 4-core VM with both ends on the same cores. The MB/s figures do not carry to a GPU node.

## Decisions for the owner

| # | Decision | Recommendation |
|---|---|---|
| 1 | Do we build copying of model files between nodes now? | No. A wider wave and the bucket mirror fill a large fleet sooner and at lower cost, and they add no open port on GPU nodes. The design is kept in this record |
| 2 | Do the docs tell users to raise `maxConcurrentNodes`, to the pool size with the mirror and by Hub plan without it, with the default left at 4? | Yes. It is the cheapest fix and needs no code |
| 3 | Do we change the Hub client to ask Hugging Face for a download link once per file, where it now asks once per 64 MiB piece? | Yes. It lets clusters without a paid Hub plan run a wider wave. It needs your review, because it changes how every node talks to the Hub |
| 4 | What makes us open this again? | A user with more than about 20 nodes in a pool, a thin or paid link to Hugging Face, and no bucket and no Hub proxy. Or a GPU run where a peer fills a node at least 20% faster than the mirror |
| 5 | Do we drop "Dragonfly as a pluggable transport" from the plan, and leave the two mirror gaps (S3-compatible storage, a faster Job) until a user asks? | Yes to both |

## Sources

- Code at commit `5ba7506`, cited by file and line above.
- [PLAN.md](../PLAN.md): the Phase 3 outline, the agent and mirror throughput, the scale envelope, the open risks. [baseline.md](../baseline.md): the two-node run and the disk and S3 rates. [0002](0002-origin-direct-by-default.md): the wave as the rate-limit guard and the token tradeoff. [0005](0005-rollouts-and-disk-cleanup.md): the question this record answers.
- Hugging Face: [Hub rate limits](https://huggingface.co/docs/hub/rate-limits), [download analytics](https://huggingface.co/docs/hub/download-analytics).
- AWS: [VPC pricing](https://aws.amazon.com/vpc/pricing/), [NAT gateway basics](https://docs.aws.amazon.com/vpc/latest/userguide/nat-gateway-basics.html), [gateway endpoints for S3](https://docs.aws.amazon.com/vpc/latest/privatelink/vpc-endpoints-s3.html), [S3 performance](https://docs.aws.amazon.com/AmazonS3/latest/userguide/optimizing-performance.html).
- Kubernetes: [Pod Certificates and ClusterTrustBundles in 1.37](https://kubernetes.io/blog/2026/08/28/kubernetes-v1-37-pod-certificates-and-cluster-trust-bundles/), [service account tokens and node claims](https://kubernetes.io/docs/reference/access-authn-authz/service-accounts-admin/), [image volumes](https://kubernetes.io/docs/tasks/configure-pod-container/image-volumes/).
- Dragonfly: [the CNCF post of April 2026](https://www.cncf.io/blog/2026/04/06/peer-to-peer-acceleration-for-ai-model-distribution-with-dragonfly/), [v2.5.0](https://www.cncf.io/blog/2026/06/30/dragonfly-v2-5-0-is-released/), [the Hugging Face integration](https://d7y.io/docs/operations/integrations/hugging-face), [the Helm install](https://d7y.io/docs/getting-started/installation/helm-charts/).
- [Spegel](https://github.com/spegel-org/spegel) and its [FAQ](https://spegel.dev/docs/faq/). [Olah](https://github.com/vtuber-plan/olah). [KServe Modelcars](https://kserve.github.io/website/docs/model-serving/storage/providers/oci).
- The probes: a scratch Go program for the transfers, `curl` for the Hub and the proxy, a wave model in Python. They are not in the repository.
