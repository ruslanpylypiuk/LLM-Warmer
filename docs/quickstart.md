# Quickstart: a warm model in a pod

This page takes a cluster with no ModelWarm to a pod that mounts a model from its node's disk, warmed into RAM, with a report of where its start went. It installs v0.1.0 from the OCI chart, caches Qwen/Qwen2.5-0.5B-Instruct, and runs vLLM on it, or busybox if you have no GPU.

## 1. Prerequisites

- **Kubernetes 1.30 or later.** The chart uses `ValidatingAdmissionPolicy`, which is GA from 1.30.
- **Nodes with local NVMe**, mounted at the path you will give as `agent.storeHostPath` (default `/mnt/nvme/modelwarm`). The agent creates the directory if it is missing, and keeps every model it fetches there. Give the store a filesystem of its own if you can: a path that is not a mount puts it on the root disk, with the kubelet's and containerd's files. Placement adds a model to a node only if `placement.diskReservePercent` of the store's filesystem, 20% by default, stays free once the model is fetched, which keeps a shared disk above the kubelet's default eviction thresholds. A store on a filesystem of its own can use 0, with `agent.diskFloorPercent` 0 too: the agent keeps a floor of its own, 15% by default, which the chart requires to be 0 or below the reserve. The nodes need Linux 5.12 or later, for the read-only mounts the agent makes.
- **GPU nodes** with the NVIDIA device plugin, for vLLM. A cluster without GPUs, such as kind, runs the busybox check in step 6.
- **Helm** 3.8 or later, which installs charts from OCI registries, and `kubectl`.
- **Network access** to `huggingface.co` from the nodes and the controller.

## 2. Choose the nodes

Two selectors decide where models go, and they must agree:

| Selector | Set in | Default | What it picks |
|---|---|---|---|
| `agent.nodeSelector` | chart values | `nvidia.com/gpu.present: "true"` | Where the agent DaemonSet runs. It fetches models onto its node and mounts them into pods there. |
| `spec.placement.nodeSelector` | each `ModelCache` | none, required | Which nodes hold that model. |

Pick nodes for a `ModelCache` among those the agent runs on. A node the cache selects that has no agent keeps the cache from `Ready` for 5 minutes, until placement stops counting it.

The agent tolerates `nvidia.com/gpu:NoSchedule` (chart value `agent.tolerations`) and ModelWarm's own startup taint `modelwarm.io/warming:NoSchedule`.

**GPU nodes.** The NVIDIA GPU Operator labels GPU nodes `nvidia.com/gpu.present=true`. Check:

```bash
kubectl get nodes -l nvidia.com/gpu.present=true
```

If that lists none of your GPU nodes, label them, or replace the agent's selector with a values file. A key set to `null` removes it from the defaults:

```yaml
# values.yaml
agent:
  nodeSelector:
    nvidia.com/gpu.present: null
    node.kubernetes.io/instance-type: g5.2xlarge
```

**No GPU.** On a throwaway cluster such as kind, label one worker the way the chart expects, as the project's own e2e test does. Do not label a node without a GPU this way on a cluster that runs NVIDIA's GPU software, which reads the same label.

```bash
kubectl label node <node> nvidia.com/gpu.present=true
```

## 3. Install

The agent is privileged, because mounting models into pods needs `mount(2)`, so its namespace must allow privileged pods. The chart creates a second namespace, `<namespace>-node`, for the agents' reader pods and the token copies nodes read.

```bash
kubectl create namespace modelwarm-system
kubectl label namespace modelwarm-system pod-security.kubernetes.io/enforce=privileged
helm install modelwarm oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version 0.1.0 \
  --namespace modelwarm-system \
  --set agent.storeHostPath=/mnt/nvme/modelwarm \
  --wait --timeout 5m
```

To check that the chart and images were built by this repository's release workflow, see [Verifying a release](../SECURITY.md#verifying-a-release). Add `-f values.yaml` if you wrote one in step 2. On kind, use `--set agent.storeHostPath=/var/lib/modelwarm`. `helm show values oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version 0.1.0` lists every value.

```bash
kubectl -n modelwarm-system get deployment,daemonset
```

`modelwarm-controller` runs 2 replicas, and `modelwarm-agent` one pod per node its selector matches.

## 4. Cache a model

```bash
kubectl create namespace team-a
kubectl apply -f - <<'EOF'
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
metadata: {name: qwen, namespace: team-a}
spec:
  source:
    huggingFace:
      repo: Qwen/Qwen2.5-0.5B-Instruct
      include: ["*.json", "*.safetensors", "*.txt"]
  placement:
    nodeSelector: {nvidia.com/gpu.present: "true"}
EOF
```

If you changed the agent's selector in step 2, select the same nodes here. The controller resolves `main` to a commit and pins it, creates a cluster-scoped `ModelRevision` named `hf-<16 hex>` with every file's checksum, and places it on the matching nodes, at most 4 at a time (`spec.rollout.maxConcurrentNodes`). Each node's agent downloads the files from Hugging Face and verifies them. [Every field](api.md#modelcache).

## 5. Watch it go Ready

```bash
kubectl -n team-a get modelcache qwen -w
```

The columns are `REVISION`, the `ModelRevision` it resolved to, `DESIRED`, the nodes that should hold it, and `READY`, those that do. The cache is `Ready` when the two are equal and above 0. To wait for it:

```bash
kubectl -n team-a wait modelcache/qwen --for=condition=Ready --timeout=15m
rev=$(kubectl -n team-a get modelcache qwen -o jsonpath='{.status.resolvedRevision}')
kubectl get modelrevision "$rev"            # REPO, COMMIT
kubectl get nodecache                       # one per node a model was placed on; FREE is the store's free bytes
kubectl get nodes -l "rev.modelwarm.io/$rev=ready"
```

If it does not get there, `kubectl -n team-a describe modelcache qwen` shows why. `Resolved` is `False` with `Unauthorized`, `NotFound`, `RateLimited` or `Error` when the source did not resolve. `Ready` is `False` with `Pending` until nodes can fetch the revision, `NoNodes` when no matching node can take the revision, and `Warming` while nodes fetch. A node's progress and errors are in its `NodeCache`:

```bash
kubectl get nodecache <node> -o jsonpath='{range .status.revisions[*]}{.name} {.phase} {.bytes} {.message}{"\n"}{end}'
```

## 6. Give a pod the model

A pod names the cache in one annotation, `modelwarm.io/cache`. The webhook mounts the model read-only at `/models/<cache>`, sets `MODELWARM_MODEL_PATH` to that path and `HF_HUB_OFFLINE=1`, adds the cache's node selector, and prefers nodes that hold the model. It adds no tolerations, so a pod for a tainted GPU node needs its own. The annotation `modelwarm.io/mount-path` moves the mount, for an engine that expects a fixed path or a container that already mounts something at `/models/<cache>`. [What the webhook does](api.md#using-a-model-in-a-pod).

**vLLM, on a GPU:**

```bash
kubectl apply -f - <<'EOF'
apiVersion: apps/v1
kind: Deployment
metadata: {name: vllm, namespace: team-a}
spec:
  replicas: 1
  selector: {matchLabels: {app: vllm}}
  template:
    metadata:
      labels: {app: vllm}
      annotations:
        modelwarm.io/cache: qwen
        # modelwarm.io/mount-path: /models/qwen   # optional, the default
    spec:
      tolerations: [{key: nvidia.com/gpu, operator: Exists, effect: NoSchedule}]
      containers:
        - name: vllm
          image: vllm/vllm-openai:v0.35.0
          args: ["$(MODELWARM_MODEL_PATH)", --served-model-name=qwen, --max-model-len=8192]
          ports: [{name: http, containerPort: 8000}]
          # Ready means serving. A 1 s period keeps the probe from adding to the measured start.
          readinessProbe:
            httpGet: {path: /health, port: http}
            periodSeconds: 1
            failureThreshold: 600
          resources:
            limits: {nvidia.com/gpu: 1}
          volumeMounts: [{name: shm, mountPath: /dev/shm}]
      volumes:
        - {name: shm, emptyDir: {medium: Memory, sizeLimit: 2Gi}}
EOF
kubectl -n team-a rollout status deployment/vllm --timeout=10m
```

**busybox, without a GPU:**

```bash
kubectl apply -f - <<'EOF'
apiVersion: v1
kind: Pod
metadata:
  name: model-check
  namespace: team-a
  annotations: {modelwarm.io/cache: qwen}
spec:
  tolerations: [{key: nvidia.com/gpu, operator: Exists, effect: NoSchedule}]
  securityContext: {runAsNonRoot: true, runAsUser: 1000, seccompProfile: {type: RuntimeDefault}}
  containers:
    - name: check
      image: busybox:1.37
      command: [sh, -c, 'ls -l "$MODELWARM_MODEL_PATH" && exec sleep 3600']
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
EOF
kubectl -n team-a wait pod/model-check --for=condition=Ready --timeout=5m
kubectl -n team-a logs model-check
```

The files on the node are the ones the manifest names, and the mount is read-only:

```bash
kubectl -n team-a exec model-check -- sha256sum /models/qwen/model.safetensors
kubectl get modelrevision "$rev" -o jsonpath='{.spec.files[?(@.path=="model.safetensors")].digest}{"\n"}'
kubectl -n team-a exec model-check -- touch /models/qwen/x    # fails: Read-only file system
```

## 7. Read the cold-start report

Once a pod with a model is Ready, the controller writes where its start went on the pod, once, as the annotation `modelwarm.io/coldstart`: `totalSeconds` from creation to Ready, and `phaseSeconds` splitting it into scheduling, image pull, pod setup, and for vLLM the engine's own phases from its log. [Every field](api.md#how-long-a-pod-took-to-start).

```bash
pod=$(kubectl -n team-a get pod -l app=vllm -o name | head -1)    # or pod=pod/model-check
kubectl -n team-a get "$pod" -o jsonpath='{.metadata.annotations.modelwarm\.io/coldstart}{"\n"}'
```

`mwctl` prints the same breakdown for any pod, with where each number comes from. It needs only your kubeconfig, and works on pods ModelWarm did not touch. Install it from the release, checking its checksum:

```bash
os=$(uname -s | tr '[:upper:]' '[:lower:]'); arch=$(uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/')
curl -fsSLO "https://github.com/ruslanpylypiuk/LLM-Warmer/releases/download/v0.1.0/mwctl-$os-$arch"
curl -fsSLO https://github.com/ruslanpylypiuk/LLM-Warmer/releases/download/v0.1.0/sha256sums.txt
grep " mwctl-$os-$arch\$" sha256sums.txt | shasum -a 256 -c
sudo install -m 0755 "mwctl-$os-$arch" /usr/local/bin/mwctl
```

Or build it: `go install github.com/ruslanpylypiuk/LLM-Warmer/cmd/mwctl@v0.1.0`. Flags go before the pod:

```bash
mwctl coldstart -n team-a "$pod"
mwctl coldstart -n team-a -o json "$pod"
```

## 8. Gated models

A gated repo, such as `meta-llama/Llama-3.1-8B-Instruct`, needs a Hugging Face token from an account that accepted the model's license, in a Secret in the cache's namespace. The `ModelCache` names the Secret and the key in it:

```bash
kubectl -n team-a create secret generic hf-token --from-literal=token="$HF_TOKEN"
kubectl apply -f - <<'EOF'
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
metadata: {name: llama, namespace: team-a}
spec:
  source:
    huggingFace:
      repo: meta-llama/Llama-3.1-8B-Instruct
      include: ["*.json", "*.safetensors"]
      tokenSecretRef: {name: hf-token, key: token}
  placement:
    nodeSelector: {nvidia.com/gpu.present: "true"}
EOF
```

- The controller resolves the repo with this namespace's token. A missing Secret or key, or a token that cannot download the files, leaves `Resolved` `False` with `Unauthorized`, and the message says which.
- Each namespace proves access with its own token. Two namespaces that cache the same commit share one copy on the nodes, but a namespace without a working token cannot mount it.
- Without the mirror, the controller copies the token into the Secret `mw-cred-<revision>` in `modelwarm-system-node`, where the agents read it to download. With the mirror, the copy is in `modelwarm-system` for the mirror Job, and nodes never get the token.
- To rotate the token, update the Secret, or point `tokenSecretRef` at another one.

## 9. The S3 mirror (opt-in)

By default every node downloads each model from Hugging Face, and `spec.rollout.maxConcurrentNodes` bounds how many do so at once. With a mirror bucket, one Job per revision copies it from Hugging Face into S3, verifying every checksum, and the nodes read the bucket instead. Turn it on for many nodes, gated models, Hugging Face rate limits, or nodes far from the Hub ([decision 0002](decisions/0002-origin-direct-by-default.md)).

```yaml
# mirror.yaml
mirror:
  bucket: <bucket>                   # in the nodes' region
  prefix: modelwarm                  # the default
  serviceAccountAnnotations:         # on EKS, an IRSA role for the mirror Jobs
    eks.amazonaws.com/role-arn: arn:aws:iam::<account-id>:role/<mirror-role>
  nodeSelector: {}                   # where mirror Jobs run
  tolerations: []
```

```bash
helm upgrade modelwarm oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version 0.1.0 \
  --namespace modelwarm-system --reuse-values -f mirror.yaml
```

These values set the controller's `--mirror-bucket`, `--mirror-prefix`, `--mirror-node-selector` and `--mirror-tolerations`, and `--mirror-image` to the chart's controller image.

- **Mirror Jobs** run in `modelwarm-system` as the service account `modelwarm-mirror`. It needs `s3:GetObject`, `s3:PutObject` and `s3:AbortMultipartUpload` on `<bucket>/<prefix>/*`, and `s3:ListBucket` on the bucket.
- **Nodes** read the bucket with their own identity, the instance role, which needs `s3:GetObject` on `<bucket>/<prefix>/*`. With a bucket, the agent gets no rights to Secrets.
- The region comes from the AWS environment, or else from EC2 instance metadata.
- A cache stays `Pending` until its revision is mirrored. `kubectl -n modelwarm-system get jobs` shows the copies, and the revision's `Mirrored` condition their result: `kubectl get modelrevision "$rev" -o jsonpath='{.status.conditions[?(@.type=="Mirrored")]}'`.
- Turning the mirror on or off deletes nothing the nodes hold.

## 10. The compile cache (opt-in)

vLLM compiles the model's graphs and kernels at every start, 22 s of a 104 s start in the [baseline](baseline.md), and keeping what it compiled took 15 s off a start there. With the compile cache, the first pod of a namespace on a node leaves what it compiled on that node, and later pods of the same image, arguments, service account and GPU start with it ([decision 0003](decisions/0003-compile-cache.md)). It comes after v0.1.0. The operator turns it on for the cluster, and each namespace opts in:

```bash
helm upgrade modelwarm oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version <version> \
  --namespace modelwarm-system --reuse-values --set compileCache.enabled=true
kubectl -n team-a patch modelcache qwen --type=merge -p '{"spec":{"compileCache":"Capture"}}'
kubectl -n team-a wait modelcache/qwen --for=condition=CompileCache --timeout=2m
kubectl -n team-a rollout restart deployment/vllm    # pods created before the opt-in have no volume
```

- **The volume.** Each new engine pod gets a private writable volume at `/var/cache/modelwarm`, of `compileCache.volumeBytes`, and `VLLM_CACHE_ROOT` and `TRITON_CACHE_DIR` point into it. It starts with the tree an earlier pod of the same key left on the node, or empty.
- **The gate.** A pod is captured only if its engine image holds a digest (`vllm/vllm-openai:v0.35.0@sha256:<digest>`), it has a `readinessProbe`, no other container mounts the volume, and it shares no process namespace. Such a pod gets the readiness gate `modelwarm.io/compile-cache`. Once its containers are ready, the node's agent copies its volume into a tree, and only then is the pod Ready. Without an answer within 30 s (`compileCache.captureTimeout`) the gate opens anyway. A pod that fails a condition gets the volume and no gate, and is never captured. While no controller replica runs, a gated pod stays not Ready.
- **The result** is the reason of the gate's condition, `compileCache` in the cold-start report, and the metric `modelwarm_compile_cache_starts_total`. The first pod on a node says `Captured` and the next ones `Hit`. [Every result](api.md#the-compile-cache-result).

```bash
kubectl -n team-a get "$pod" -o jsonpath='{.status.conditions[?(@.type=="modelwarm.io/compile-cache")].reason}{"\n"}'
```

- **Opting out.** `compileCache: None` removes every tree of the namespace from every node. A pod admitted with the volume before then, and not yet started, fails its mount: delete it, and its controller creates one without the volume.

## 11. Image warming (opt-in)

A new node pulls the engine image only once it has the model, which took 251 s for vLLM on the playground after a 126 s fetch ([decision 0004](decisions/0004-image-warming.md)). With image warming, each node pulls the images its caches list while it fetches the model, and keeps the warming taint until the pull ends. It is built, off by default, and not measured on a GPU. It needs Kubernetes 1.35 or later, where `image` volumes are on by default, and containerd 2.1 or later on the nodes. The chart refuses to render it on an older cluster. The operator turns it on for the cluster, and each cache lists its pods' images, pinned by digest:

```bash
helm upgrade modelwarm oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version <version> \
  --namespace modelwarm-system --reuse-values --set imageWarm.enabled=true
kubectl -n team-a patch modelcache qwen --type=merge \
  -p '{"spec":{"images":["docker.io/vllm/vllm-openai:v0.11.0@sha256:<64 hex>"]}}'
kubectl -n team-a wait modelcache/qwen --for=condition=Images --timeout=2m
kubectl get nodecache -o custom-columns='NODE:.metadata.name,IMAGES:.status.images[*].phase'
```

- **The pull.** The agent pulls each image through a pod in the node namespace that mounts the image as a volume, so the kubelet pulls it with the node's own credentials, and nothing from the image runs. The image is `Pulling`, then `Present`. An image the node cannot pull, such as one that needs a pull secret, is `Failed` after `imageWarm.pullDeadline` (15 minutes), and the agent tries again with backoff. It stays `Failed` while the retries run, and is `Present` once one succeeds. The deadline counts from the reader's creation, and the kubelet pulls one image at a time by default, so set it to cover the node's pulls in a row. Pods still pull for themselves what the node could not.
- **The taint.** A node that joins with the warming taint keeps it while one of its images is `Pulling`, so the first pod there finds the image and the model. A `Failed` image does not hold it.
- **Bounds.** A cache lists at most 2 images and a node at most 8, those of the earliest caches first. A cache whose images did not all fit has `Images=False` with reason `TooManyImages`.
- **Turning it off.** `imageWarm.enabled=false` removes every node's image rows and pull readers, and each cache that lists images says `Images=False`, `Disabled`. Turn it off before you roll back to a release whose agent does not pull images, or the pull readers that ended stay in the node namespace. ModelWarm never deletes an image from a node: the kubelet's image garbage collection does.

## 12. Upgrade

`helm upgrade` never updates a chart's CRDs: helm applies them only at install. Apply the new version's CRDs first, or the API server drops the fields the new controller and agent write and refuses the new fields of a `ModelCache`. They then log `the cluster's CRDs are older than the binary` at ERROR.

```bash
helm pull oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version <version> --untar --untardir modelwarm-chart
kubectl apply --server-side --force-conflicts -f modelwarm-chart/modelwarm/crds/
helm upgrade modelwarm oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version <version> \
  --namespace modelwarm-system --reuse-values --wait --timeout 5m
```

`--force-conflicts` takes the CRDs' fields over from helm, which created them. From a clone of the repository, apply `charts/modelwarm/crds/` instead.

## 13. Uninstall

Remove the workloads that mount models, then the caches, so the agents delete the files from the nodes and the controller removes its node labels:

```bash
kubectl -n team-a delete deployment vllm --ignore-not-found
kubectl -n team-a delete pod model-check --ignore-not-found
kubectl delete modelcache --all --all-namespaces
kubectl get nodecache -o custom-columns='NODE:.metadata.name,REVISIONS:.status.revisions[*].name'
```

Wait until every node shows `<none>`. A revision a pod still mounts stays until that pod is gone. Then:

```bash
helm uninstall modelwarm --namespace modelwarm-system
kubectl delete crd modelcaches.modelwarm.io modelrevisions.modelwarm.io nodecaches.modelwarm.io
kubectl delete namespace modelwarm-system team-a
```

`helm uninstall` deletes `modelwarm-system-node` with the chart, but Helm never deletes CRDs, hence the second command. Each node keeps the directory at `agent.storeHostPath`, with a 1 GiB `.probe` file the agent measures the disk with. Delete it on each node to get the space back.
