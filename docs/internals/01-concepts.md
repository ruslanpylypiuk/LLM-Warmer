# 1. Concepts

At the end of this page you know why a model server takes minutes to start, which part of that time ModelWarm removes, why it needs a separate reader pod to do it, and what the three ModelWarm objects are. The page ends with a glossary for the pages that follow.

You need basic Kubernetes: pods, nodes, labels, taints and custom resources. You do not need to know CSI or the Linux page cache. This page explains both.

## Why a start is slow

A model server such as vLLM does four things before it answers a request. It imports its Python runtime. It gets the weight files of the model. It reads those files and copies them to the GPU. It compiles and sets up the engine.

The project measured each part. The setup was one node with an NVIDIA A10G GPU and a local NVMe disk, vLLM 0.35.0, and the model Qwen2.5-7B-Instruct, which is 15.2 GB. The page cache was dropped before every run. The table gives the median time from pod creation to Ready. [The baseline](../baseline.md#results) has every arm and the method.

| Where the weights come from | Total | Weight download | Weight load |
|---|---|---|---|
| Hugging Face, downloaded at start | 202 s | 97.1 s | 1.8 s |
| Local NVMe disk, not in memory | 147 s | none | 45.3 s |
| Local NVMe disk, already in memory | 104 s | none | 1.7 s |
| ModelWarm volume, read into memory at mount | 104 s | none | 1.8 s |

The download costs 97 s. A copy on the local disk removes it, but the load then takes 45.3 s, because this disk reads at about 345 MB/s. The same files load in under 2 s when they are already in memory.

The other 102 s or so are the same in every row. They are the runtime import (24.7 s), the compile step (22.3 s), engine initialization (23.5 s), other engine startup (28.3 s), and about 3.5 s of pod setup and readiness wait. Where the weights sit does not change them.

So ModelWarm does two things for weights. It puts the files on the node's disk before any pod asks for them. It gets them into memory while the server is still importing its runtime. A third, opt-in feature keeps the output of the compile step between starts. [Page 5](05-compile-cache.md) covers it.

## The page cache

When a program reads a file, the Linux kernel keeps the contents in memory that nothing else is using. This memory is the page cache. A later read of the same file, by any process on the node, comes from memory and does not touch the disk. The kernel drops cached pages when it needs the memory for something else.

Nothing has to hand the cached data to the model server. If some process on the node has read the weight files, the server's own reads are fast.

The server gives ModelWarm time to do this. In the measured runs vLLM opened its first weight file about 57 s after the volume was mounted, because it imports its runtime and resolves its configuration first. A reader that started at the mount read the 15.24 GB in 45.0 s and finished 8.6 to 10.5 s before vLLM needed the files. The margin is thin. A larger model or a slower disk would miss it, and the baseline says so.

## Why a separate reader pod

The agent is the ModelWarm program that runs on every node, and it could read the files itself. It does not, because of how Linux accounts for memory.

Kubernetes puts each container in a control group, or cgroup. A cgroup is the kernel's unit for limiting resources, and a container's memory limit is enforced there. The kernel charges a page of page cache to the cgroup whose process first read it. The agent has a memory limit of 512Mi. Pages it read would count against that limit, so the agent cannot keep 15 GB of weights cached on its own account.

The agent therefore starts a short-lived pod with no memory limit on its own node. This reader pod reads every file of the model once and exits. The pages stay cached after it exits, charged to the parent cgroup. The agent then deletes the pod.

The measurement supports the design. A hand-made warmer pod gave 104 s. ModelWarm's reader gave the same 104 s. With warming turned off, the same volume gave 147 s, which is the cold disk again. The package comment in [internal/agent/warm/warm.go](../../internal/agent/warm/warm.go) states the reason in the code.

## The two programs

The Helm chart installs two programs.

- The **controller** is a Deployment with two replicas. It resolves model names to exact file lists, decides which node holds which model, and serves the admission webhook that rewrites pods.
- The **agent** is a DaemonSet, so one agent pod runs on each node you select. It downloads and verifies files into a directory on the node's disk, called the node store. It is also the node's CSI plugin.

CSI is the Container Storage Interface. It is the API through which the kubelet asks a plugin on the node to mount a volume into a pod. ModelWarm registers a driver named `modelwarm.io`. Its volumes are ephemeral inline volumes, which means the pod spec declares them directly and no PersistentVolume or claim exists. The kubelet calls the plugin's `NodePublishVolume` method to mount one and `NodeUnpublishVolume` to remove it.

## The three objects

ModelWarm adds three custom resources. You write the first. The controller and the agents write the other two.

| Object | Scope | Written by | What it holds |
|---|---|---|---|
| `ModelCache` | Namespace | You | A request: keep this model on these nodes |
| `ModelRevision` | Cluster | The controller | One exact commit of a repository: every file with its size and checksum, and the namespaces that may mount it |
| `NodeCache` | Cluster, one per node | The controller writes `spec`, the agent writes `status` | `spec` lists the revisions the node must hold. `status` reports what is on its disk |

This guide follows one example through the next four pages. It is a `ModelCache` named `qwen` in the namespace `team-a`.

```yaml
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
metadata: {name: qwen, namespace: team-a}
spec:
  source:
    huggingFace:
      repo: Qwen/Qwen2.5-7B-Instruct
      include: ["*.json", "*.safetensors", "*.txt"]
  placement:
    nodeSelector: {nvidia.com/gpu.present: "true"}
```

The [quickstart](../quickstart.md#4-cache-a-model) uses a smaller model of the same family so that it finishes fast. The example here uses the model from the baseline, so that the measured numbers apply to it.

The split into three objects follows who owns what. A `ModelCache` belongs to a team and names a branch such as `main`. A `ModelRevision` is immutable content. Two namespaces that ask for the same commit and the same files share one revision and one copy on each disk. A `NodeCache` is one node's work list and report. Each agent watches only its own. [The API reference](../api.md) lists every field and limit.

## Glossary

| Term | Meaning |
|---|---|
| Agent | The ModelWarm pod on each node. It fetches, verifies, mounts and warms |
| Blob | One file's content in the node store, named by its checksum |
| Cold start | The time from pod creation to the pod being Ready |
| Compile cache | The files an engine writes during its compile step, kept by ModelWarm between starts when you opt in |
| Controller | The ModelWarm Deployment. It runs the reconcilers and the webhook |
| CSI | Container Storage Interface, the API between the kubelet and a volume plugin on the node |
| Manifest | The list of a revision's files, each with path, size and checksum |
| Mirror | An optional S3 bucket that holds one verified copy of each revision for the nodes to fetch from |
| Node store | The directory on a node's disk where the agent keeps verified model files |
| Origin | The place a model comes from. Today that is Hugging Face |
| Page cache | Kernel memory that holds the contents of files that were read |
| Placement | The controller's decision about which node holds which revision |
| Reader pod | The short-lived pod that reads a revision into the page cache |
| Reconciler | A loop that compares what an object asks for with what exists, and acts on the difference |
| Revision | One commit of a model repository with a fixed file list. The object is a `ModelRevision` |
| Warming taint | The taint `modelwarm.io/warming`, which keeps pods off a new node until its models are ready |
| Webhook | The admission webhook in the controller that adds the model volume to a pod |

Next: [2. Life of a model](02-life-of-a-model.md) follows the `qwen` cache from `kubectl apply` to Ready.
