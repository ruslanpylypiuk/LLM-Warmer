# 3. Life of a pod

At the end of this page you know what the webhook adds to a pod and when it refuses one, how the pod reaches a node that holds the model, what the agent does when the kubelet asks for the volume, how the weights get into memory, and where the cold-start report comes from.

[Page 2](02-life-of-a-model.md) left the `qwen` cache Ready. This page follows a pod in `team-a` that uses it. The pod asks for the model with one annotation.

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: vllm
  namespace: team-a
  annotations:
    modelwarm.io/cache: qwen
spec:
  containers:
    - name: vllm
      image: vllm/vllm-openai:v0.35.0
      args: ["$(MODELWARM_MODEL_PATH)"]
      resources:
        limits: {nvidia.com/gpu: 1}
```

## The whole path

```mermaid
sequenceDiagram
    participant A as API server
    participant W as Webhook
    participant S as Scheduler
    participant K as Kubelet
    participant G as Agent
    participant R as Reader pod
    participant E as Engine container
    A->>W: review the new pod
    W-->>A: add volume, mount, variables, label, affinity
    S->>A: bind the pod to a node with the model
    K->>G: NodePublishVolume
    G->>G: authorize, lock, bind mount read-only
    G-->>K: mounted
    G->>R: create the reader
    K->>E: start the container
    R->>R: read every file once
    E->>E: load weights from the page cache
    Note over A,E: the controller writes the cold-start report once the pod is Ready
```

## Step 1: the webhook rewrites the pod

An admission webhook is an HTTPS endpoint that the API server calls before it stores an object. A mutating webhook may change the object or refuse it. ModelWarm's webhook is named `pods.modelwarm.io`. It runs in every controller replica and sees only pod creation. The API server calls it only for pods that carry the annotation or already have a `modelwarm.io` volume. Every other pod in the cluster passes without a call.

The code is one file, [internal/webhook/pod.go](../../internal/webhook/pod.go). For the `vllm` pod it reads the `qwen` cache and makes these changes.

| Change | Value for the example | Why |
|---|---|---|
| Node selector | `nvidia.com/gpu.present: "true"`, copied from the cache's placement | The model exists only on the nodes the cache selects |
| Preferred node affinity | The label `rev.modelwarm.io/hf-c30245698e321974=ready`, weight 100 | Among the selected nodes, prefer one where the files are verified |
| Volume | `modelwarm-model`, a read-only CSI volume with the attribute `revision` | This is the request the agent serves |
| Volume mount | `/models/qwen`, read-only, in every container | Init containers get no mount |
| Environment | `MODELWARM_MODEL_PATH=/models/qwen` and `HF_HUB_OFFLINE=1` | The engine finds the files and does not call the Hub |
| Label | `modelwarm.io/revision=hf-c30245698e321974` | The controller finds the pod by this label later |

The two variables go first in the list, so the container's own variables and arguments can refer to them. The annotation `modelwarm.io/mount-path` changes the mount path. A container that sets `HF_HUB_OFFLINE` itself keeps its value.

The webhook writes the revision name into the pod. The pod keeps that revision for its whole life, whatever happens to the cache afterwards.

The webhook refuses the pod when it cannot give it a working volume. The main cases are these.

- The namespace has no `ModelCache` with the name in the annotation, or the cache has no resolved revision yet.
- The pod's own node selector conflicts with the cache's.
- A container already mounts something at the model path, or the pod already uses a reserved volume name.
- The pod declares a `modelwarm.io` volume by hand for a revision that its namespace is not authorized to use. The answer is the same whether the revision exists or not.

The reason for refusing is that the alternative is worse. A pod with a volume that can never mount would wait in `ContainerCreating` with no clear message. The webhook has `failurePolicy: Fail`, so if no controller replica answers, pods that ask for a model are refused too. [The API reference](../api.md#using-a-model-in-a-pod) has the full list of changes and refusals.

## Step 2: the scheduler picks a node

ModelWarm does not change the scheduler. Three things the scheduler already understands steer the pod.

- The node selector limits the pod to the cache's nodes.
- The preferred affinity ranks nodes that hold a verified copy first. It is a preference, not a requirement. A node carries at most 16 ready labels, so a node can hold the model without having the label.
- The warming taint keeps the pod off a new node that is still fetching. The webhook adds no toleration for it.

If the pod still lands on a node that is fetching the revision, the mount in the next step waits for the fetch. The pod stays in `ContainerCreating` and starts when the fetch ends.

## Step 3: the agent mounts the revision

The kubelet on the chosen node sees the CSI volume and calls `NodePublishVolume` on the agent, over a Unix socket on the node. The request carries the pod's namespace, name and UID, because the driver is registered with `podInfoOnMount: true`. The handler is in [internal/agent/csi/server.go](../../internal/agent/csi/server.go). It does the following.

1. **Authorize.** The agent reads its own `NodeCache` and looks up the revision's entry. The pod's namespace must be in the entry's `authorizedNamespaces`. If not, the call fails. When the spec has no entry for the revision and the revision's `ModelRevision` authorizes the namespace, it fails with `FailedPrecondition`, `revision <rev> is not placed on node <node>`, so the pod's events point to the cache's status. Otherwise it fails with `PermissionDenied` and the same message whatever the revision's state. This check comes before the agent looks at the disk, so a namespace learns nothing about revisions it may not use.
2. **Lock.** The agent takes the revision's lock in the store. A running fetch holds the same lock, so a pod that arrives during a fetch waits here. If the kubelet's deadline passes first, the call fails with `DeadlineExceeded` and the kubelet calls again.
3. **Authorize again.** Access can be removed while the pod waits.
4. **Find the files.** The store returns the revision's directory only if its completion marker is present. If not, the call fails with `FailedPrecondition` and the kubelet calls again later.
5. **Bind mount.** A bind mount makes an existing directory appear at a second path, without a copy. The agent mounts the revision's directory onto the path the kubelet gave. The mount is set read-only, `nosuid` and `nodev` before it becomes visible. This uses the mount API of Linux 5.12 and later ([mounter_linux.go](../../internal/agent/csi/mounter_linux.go)).

The call can be repeated safely. The agent checks the node's mount table first and returns success if the target already holds the right mount.

Two components check authorization, and they read different objects. The webhook reads the `ModelRevision` at creation and gives a readable message. The agent reads its `NodeCache` at mount time, after any wait. The controller copies the authorized namespaces from the first object to the second. The agent reads the `ModelRevision` too, but only to choose the message of a refusal.

The agent also counts which pods use a revision. It reads the node's mount table for this, so the count survives an agent restart. The agent does not delete a revision that a pod still mounts, even if placement removed it from the `NodeCache`.

## Step 4: the reader warms the page cache

Still holding the lock, the handler tells the warmer about the mount. The warmer is in [internal/agent/warm/warm.go](../../internal/agent/warm/warm.go). It starts no reader in three cases: the entry says `warm: None`, a reader for this revision already runs on the node, or at least 95% of the revision's bytes are in the page cache already.

Otherwise it creates the reader pod. [Page 1](01-concepts.md#why-a-separate-reader-pod) explains why this is a pod and not a thread in the agent. The reader has these properties.

- It runs in the node namespace and is pinned to this node by `nodeName`, so the scheduler is not involved.
- It runs the agent image with the `warm` subcommand and mounts the revision's directory read-only.
- It runs as a non-root user with no capabilities and no service account token.
- It has no memory limit, and a deadline of one hour.
- It reads the files one at a time in name order, which is the order engines load weight shards in.

The mount call returns without waiting for the reader. The reader and the engine container then run at the same time. In the baseline the agent created the reader 0.2 to 0.4 s after the mount, and the reader read the 15.24 GB in 45.0 s. vLLM asked for its first weight file about 57 s after the mount, so every read came from memory and the weight load took 1.8 s.

When the reader finishes, the agent deletes it and records an Event named `Warmed` on the `NodeCache`. A second pod that mounts the revision afterwards starts no reader, because the bytes are already resident.

## Step 5: Ready and the cold-start report

The engine starts, loads the model from `/models/qwen`, and passes its readiness probe. The pod is Ready.

A reconciler in the controller, [internal/controller/coldstart](../../internal/controller/coldstart/reconciler.go), watches pods that have the revision label. When such a pod becomes Ready, it reads the pod's status, its events and the engine's log, and builds a timeline. The timeline splits the start into phases such as scheduling, image pull, runtime import, weight load, compile and engine initialization. The arithmetic is a pure function in [internal/coldstart](../../internal/coldstart/timeline.go) that takes timestamps and returns durations.

The reconciler writes the result once, as the annotation `modelwarm.io/coldstart` on the pod. It then updates two Prometheus histograms, `modelwarm_coldstart_seconds` and `modelwarm_coldstart_phase_seconds`. It writes no breakdown for a pod whose container restarted, or one it first saw more than an hour after the engine started, because the numbers would not describe a cold start.

You read the report from the annotation. `mwctl coldstart -n team-a pod/vllm` works out the same breakdown from the pod, its events and its log, so it also works for a pod without a model. [The API reference](../api.md#how-long-a-pod-took-to-start) describes the format.

## When the pod goes away

The kubelet calls `NodeUnpublishVolume`, and the agent removes the bind mount. The files stay in the node store and the pages stay in memory until the kernel needs the memory. The next pod on this node mounts the same directory.

Next: [4. The node store](04-node-store.md) explains how the files get onto the disk safely.
