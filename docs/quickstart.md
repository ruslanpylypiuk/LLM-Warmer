# Quickstart: a warm model in a pod

This page takes a cluster with no ModelWarm to a pod that mounts a model from its node's disk, warmed into RAM, with a report of where its start went. It installs v0.2.0 from the OCI chart, caches Qwen/Qwen2.5-0.5B-Instruct, and runs vLLM on it, or busybox if you have no GPU.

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

Pick nodes for a `ModelCache` among those the agent runs on. A node the cache selects that has no agent keeps the cache from `Ready` for 5 minutes, until placement stops counting it. After that the cache counts it in `status.nodes.silent`.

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
helm install modelwarm oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version 0.2.0 \
  --namespace modelwarm-system \
  --set agent.storeHostPath=/mnt/nvme/modelwarm \
  --wait --timeout 5m
```

To check that the chart and images were built by this repository's release workflow, see [Verifying a release](../SECURITY.md#verifying-a-release). Add `-f values.yaml` if you wrote one in step 2. On kind, use `--set agent.storeHostPath=/var/lib/modelwarm`. `helm show values oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version 0.2.0` lists every value.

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

The columns are `REVISION`, the `ModelRevision` it resolved to, `DESIRED`, the nodes that should hold it, and `READY`, those that do. The cache is `Ready` when the two are equal and above 0, and no matching node lacks room for the model. To wait for it:

```bash
kubectl -n team-a wait modelcache/qwen --for=condition=Ready --timeout=15m
rev=$(kubectl -n team-a get modelcache qwen -o jsonpath='{.status.resolvedRevision}')
kubectl get modelrevision "$rev"            # REPO, COMMIT
kubectl get nodecache                       # one per node a model was placed on; FREE is the store's free bytes
kubectl get nodes -l "rev.modelwarm.io/$rev=ready"
```

If it does not get there, `kubectl -n team-a describe modelcache qwen` shows why. `Resolved` is `False` with `Unauthorized`, `NotFound`, `RateLimited` or `Error` when the source did not resolve. `Ready` is `False` with `Pending` until nodes can fetch the revision, `NoNodes` when no matching node can take a revision, `NoRoom` when some matching node has no room for this one (`status.nodes.noRoom` counts them), and `Warming` while nodes fetch. A node's progress and errors are in its `NodeCache`:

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

If the pod does not get Ready, `mwctl explain -n team-a pod/model-check` ([section 7](#7-read-the-cold-start-report)) says what it waits on.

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
curl -fsSLO "https://github.com/ruslanpylypiuk/LLM-Warmer/releases/download/v0.2.0/mwctl-$os-$arch"
curl -fsSLO https://github.com/ruslanpylypiuk/LLM-Warmer/releases/download/v0.2.0/sha256sums.txt
grep " mwctl-$os-$arch\$" sha256sums.txt | shasum -a 256 -c
sudo install -m 0755 "mwctl-$os-$arch" /usr/local/bin/mwctl
```

Or build it: `go install github.com/ruslanpylypiuk/LLM-Warmer/cmd/mwctl@v0.2.0`. Flags go before the pod:

```bash
mwctl coldstart -n team-a "$pod"
mwctl coldstart -n team-a -o json "$pod"
```

`mwctl explain` reads the same phases and says which one cost the most, why as far as the cluster shows, and what to change. On a pod that is not Ready yet it says what the pod waits on: a node, a model that is not on its node yet, an image, or its readiness probe.

```bash
mwctl explain -n team-a "$pod"
mwctl explain -n team-a -o json "$pod"
```

On a kind cluster, with a stand-in engine that prints vLLM's log lines and a cache without the compile cache:

```
pod mw-explain/compiles on explain-worker: Ready 22s after it was created
largest phase: compile 15s (68%), the engine's compile; then runtime-import 2.8s, pod-setup 2s

bottleneck: the engine compiled for 15s
  why:      ModelCache tiny says compileCache: None, so the pod has no compile cache and the engine compiles at every start
  evidence: vllm log: torch.compile
  next:     kubectl -n mw-explain patch modelcache tiny --type=merge -p '{"spec":{"compileCache":"Capture"}}', with the operator's compileCache.enabled (quickstart 11)
```

It reads the pod, its events and engine log, its ModelCache, its node's NodeCache and that NodeCache's events, and, for a pod not scheduled yet, the nodes its cache selects. It writes nothing. What your kubeconfig may not read becomes a `note:` line, and the rest is explained from what it could read, so without ModelWarm it explains from the pod alone. It says `unknown` or `likely` where the evidence stops, and `Nothing found worth changing` for a normal start. The API server keeps events for an hour, so run it within an hour of the start.

## 8. Move to a new model version

A `ModelCache` keeps the commit it resolved when it was created, and its source cannot change: the API server refuses the edit ([the message](api.md#changing-the-source)). A new version of a model is a second `ModelCache`, created beside the first. The workload moves to it with its own rolling update, the one a new image starts, and `kubectl rollout undo` moves it back. ModelWarm does not watch or change the workload.

This works because a pod gets its revision once, when it is created, from the cache its annotation names. A Deployment keeps one ReplicaSet for each version of its pod template, so each ReplicaSet runs one revision, and a change of the annotation is a new version of the template.

Three habits make this easy. Use them from the first cache on:

- **A commit in `spec.source`, not a branch.** The cache keeps the commit only in its status. A cache that names `main` and loses its status, as after a restore from a backup, resolves `main` again and can land on a later commit.
- **The commit in the cache's name**, such as `qwen-a8b602d`. The name says which version a pod runs, and the next version gets a name of its own.
- **A fixed `modelwarm.io/mount-path`**, such as `/models/qwen`. The default path, `/models/<cache>`, changes with the cache's name, and so would every argument or setting that names the path. With a fixed path, a rollout changes one line of the template.

The example moves the `vllm` Deployment of step 6 from commit `a8b602d` of the model to `7ae5576`. It starts from a cache made with the habits, and points the Deployment at it, which is itself a rollout:

```bash
kubectl apply -f - <<'EOF'
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
metadata: {name: qwen-a8b602d, namespace: team-a}
spec:
  source:
    huggingFace:
      repo: Qwen/Qwen2.5-0.5B-Instruct
      revision: a8b602d9dafd3a75d382e62757d83d89fca3be54
      include: ["*.json", "*.safetensors", "*.txt"]
  placement:
    nodeSelector: {nvidia.com/gpu.present: "true"}
EOF
kubectl -n team-a wait modelcache/qwen-a8b602d --for=condition=Ready --timeout=15m
kubectl -n team-a patch deployment vllm --type=merge -p '{"spec":{"strategy":{"rollingUpdate":{"maxSurge":1,"maxUnavailable":0}},
  "template":{"metadata":{"annotations":{"modelwarm.io/cache":"qwen-a8b602d","modelwarm.io/mount-path":"/models/qwen"}}}}}'
kubectl -n team-a rollout status deployment/vllm --timeout=10m
kubectl -n team-a delete modelcache qwen      # the cache of step 4, which no pod names now
```

`maxUnavailable: 0` makes the rolling update start a new pod before it stops an old one, so the Deployment never runs short. It needs room for one pod more than the replicas, a spare GPU for vLLM: without it, the new pod stays `Pending` and the rollout waits. Then:

1. **Create the new cache beside the old one**, with the same selector:

   ```bash
   kubectl apply -f - <<'EOF'
   apiVersion: modelwarm.io/v1alpha1
   kind: ModelCache
   metadata: {name: qwen-7ae5576, namespace: team-a}
   spec:
     source:
       huggingFace:
         repo: Qwen/Qwen2.5-0.5B-Instruct
         revision: 7ae557604adf67be50417f59c2c2f167def9a775
         include: ["*.json", "*.safetensors", "*.txt"]
     placement:
       nodeSelector: {nvidia.com/gpu.present: "true"}
   EOF
   ```

2. **Wait for it to be Ready.** The nodes fetch the new revision beside the old one, at most `spec.rollout.maxConcurrentNodes` at a time, while the old pods keep serving.

   ```bash
   kubectl -n team-a wait modelcache/qwen-7ae5576 --for=condition=Ready --timeout=15m
   kubectl -n team-a get modelcache
   ```

   If some nodes cannot hold both versions, the new cache does not get to `Ready`: it says `NoRoom`, and `status.nodes.noRoom` counts those nodes. See [a node that cannot hold both](#a-node-that-cannot-hold-both-versions). To roll several caches on one pool, see [several caches at once](#several-caches-at-once).

3. **Point the workload at the new cache.** In Git, this is the one line of the annotation.

   ```bash
   kubectl -n team-a patch deployment vllm --type=merge \
     -p '{"spec":{"template":{"metadata":{"annotations":{"modelwarm.io/cache":"qwen-7ae5576"}}}}}'
   kubectl -n team-a rollout status deployment/vllm --timeout=10m
   kubectl -n team-a get pods -l app=vllm -L modelwarm.io/revision
   ```

   The new pods find the files on their nodes. The last command shows each pod's revision.

4. **Roll back if needed**, with the workload's own undo. The old cache still places its revision on every node, so the old pods start without a fetch.

   ```bash
   kubectl -n team-a rollout undo deployment/vllm
   kubectl -n team-a rollout status deployment/vllm --timeout=10m
   ```

   The workload runs the old revision again. Once the new version is fixed, point the workload at its cache with step 3 again. For a Deployment made with `kubectl apply`, kubectl warns that the undo does not update its `last-applied-configuration` annotation: put the cache the workload now runs in your manifest before its next apply.

5. **Delete the old cache last**, once the workload runs on the new cache and you will not roll back, and only after checking that no pod uses the old revision:

   ```bash
   old=$(kubectl -n team-a get modelcache qwen-a8b602d -o jsonpath='{.status.resolvedRevision}')
   kubectl -n team-a get pods -l "modelwarm.io/revision=$old"      # repeat until: No resources found
   kubectl -n team-a delete modelcache qwen-a8b602d
   kubectl get nodecache -o custom-columns='NODE:.metadata.name,REVISIONS:.status.revisions[*].name'
   ```

   Old pods that are still `Terminating` after the rollout count: they mount the files until they stop. Within seconds of the delete, the old revision leaves each node's `NodeCache` and its ready label, and each node deletes the files once no pod mounts them. A cache in another namespace that resolves to the same revision keeps them there. A pod that still mounts the files keeps reading them, but a new pod that names the deleted cache is refused, so an old pod that is deleted or evicted does not come back. That is the reason for the check. To go back after the delete, create the old cache again: its nodes fetch it again.

The [kind e2e test](../hack/e2e/run.sh) runs these steps in CI, with a Deployment of 2 replicas: no replica stops serving during the rollout and the undo, each ReplicaSet's pods carry one revision, the undo fetches nothing, and the old revision leaves the nodes once its last pod is gone.

### Several caches at once

Roll at most as many caches per pool at once as a node of the pool has free revision slots. A node lists at most 64 revisions, so its free slots are 64 minus the revisions its `NodeCache` lists now, and each new cache also needs room on its disk ([below](#a-node-that-cannot-hold-both-versions)). The node with the fewest free slots sets the number:

```bash
kubectl get nodecache -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.revisions[*].name}{"\n"}{end}' \
  | awk '{print $1, 64 - (NF - 1), "free slots"}'
```

Each new cache fills its pool `spec.rollout.maxConcurrentNodes` nodes at a time and takes a slot on each node it reaches, so a cache that starts later can take the last slots on nodes an earlier one has not reached yet. With more new caches in flight than a node has free slots, every node can fill up before any new cache is on its whole pool. Then no new cache gets to `Ready`, so step 5 never deletes an old one, and nothing moves. Every stuck cache says `Ready=False` with reason `NoRoom`, its `status.nodes` has `ready` equal to `desired`, `fetching` at 0 and `noRoom` above 0, and the pool's nodes list 64 revisions each:

```bash
kubectl get modelcache -A -o custom-columns='CACHE:.metadata.name,REASON:.status.conditions[?(@.type=="Ready")].reason,READY:.status.nodes.ready,DESIRED:.status.nodes.desired,FETCHING:.status.nodes.fetching,NOROOM:.status.nodes.noRoom'
```

To get out, delete the new caches you started last, until no more are left in flight than the nodes had free slots. Each delete frees its slots on the nodes it reached, and the others fill their pools. Create the deleted caches again once the first ones are `Ready` and their old caches are gone. Deleting old caches frees slots too, but a new pod of the old version is then refused.

### A node that cannot hold both versions

During a rollout each node holds both revisions, and placement gives the new one only to a node with room for it beyond `placement.diskReservePercent` of its disk (20% by default). A node without that room is left out of the new cache's `desired` and counted in its `status.nodes.noRoom`, and the cache stays `Ready=False` with reason `NoRoom`, so the wait of step 2 does not end. A new pod that lands there waits in `ContainerCreating`, with a `FailedMount` event that says the revision `is not placed on node` and points to the cache's status, until the node has room. Once the cache says `NoRoom`, the matching nodes whose `NodeCache` does not list the new revision are those without room:

```bash
kubectl get nodecache -o custom-columns='NODE:.metadata.name,FREE:.status.freeBytes,CAPACITY:.status.capacityBytes,REVISIONS:.spec.revisions[*].name'
```

Nothing is deleted to make room. A node that holds only one version at a time moves by node pool instead: give the new cache a selector for a new pool, such as a label that only the new nodes carry, and add nodes there. The webhook copies the cache's selector into each new pod, so the new pods run only on the new pool. Once the old pool runs no pod of the old revision, delete the old cache and then the old pool.

### The cache and the workload in one apply

If the new cache and the change of the annotation arrive together, as in one `kubectl apply -f` or one GitOps sync, the new pods do not wait for the cache to be Ready. Until the cache has resolved its commit, the webhook refuses them, and the ReplicaSet tries again. Then they start on nodes that are still fetching, and wait in `ContainerCreating` until the files are there. A pod on a node that the fetch has not reached yet shows `FailedMount` with `revision ... is not placed on node ...` until it does. With `maxUnavailable: 0` the old pods keep serving and the rollout takes as long as the fetch. With the default, 25%, the workload also runs that many pods short for as long. Apply the cache first, wait for `Ready`, then change the annotation.

### With a GitOps tool

A tool such as Argo CD or Flux applies what is in Git, so the steps above become commits: add the new cache, change the annotation once it is Ready, and delete the old cache in a later commit. A rollback is a revert of the annotation's commit, since the tool syncs the template from Git.

- **Do not force a change of the source.** Editing the source of the cache in Git fails to sync, because the API server refuses it. Forcing it deletes the cache and creates it again under the same name. Pods created before the new cache keep the old revision and pods created after it get the new one, in the same ReplicaSet, since the template did not change. On kind, a cache deleted and created again with another commit left one ReplicaSet with pods of both revisions after a scale-up. Argo CD forces with the sync options `Replace=true` and `Force=true`, and Flux with `spec.force: true` on the Kustomization or the annotation `kustomize.toolkit.fluxcd.io/force: enabled` on the object. This is from the tools' docs, not run here.
- **Make the tool wait for the cache's health before the workload.** Argo CD applies one sync wave after the other, and waits for each wave's resources to be healthy. Put the caches in an earlier wave, with the annotation `argocd.argoproj.io/sync-wave: "-1"`. Argo CD has no health check for a `ModelCache`, so give it one in the `argocd-cm` ConfigMap:

  ```yaml
  data:
    resource.customizations.health.modelwarm.io_ModelCache: |
      hs = {status = "Progressing", message = "waiting for Ready"}
      if obj.status ~= nil and obj.status.conditions ~= nil then
        for i, condition in ipairs(obj.status.conditions) do
          if condition.type == "Ready" and condition.status == "True" then
            hs.status = "Healthy"
            hs.message = condition.message
          end
        end
      end
      return hs
  ```

  With Flux, put the caches in a Kustomization of their own with `spec.wait: true`, and the workload in a second one with `spec.dependsOn` naming the first. Flux reads the health of a custom resource with the kstatus library, which takes a `ModelCache`'s `Ready` condition: in progress while it is `False`, current once it is `True`. kstatus also counts a cache with no status yet as current, so a check made in the instant after the create would pass. The controller wrote `Ready=False` within 0.1 s of the create on kind.

  The waves, the health check's key, `wait` and `dependsOn` are from the tools' docs, and neither tool was run here. The Lua script was run with gopher-lua 1.1.2, the Lua library and version Argo CD pins, and kstatus as a library, whose `Ready` rule Flux's copy of it shares, both against `ModelCache`s on kind: the script gives `Progressing` until `Ready` is `True` and then `Healthy`.

## 9. Gated models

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

## 10. The S3 mirror (opt-in)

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
helm upgrade modelwarm oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version 0.2.0 \
  --namespace modelwarm-system --reset-then-reuse-values -f mirror.yaml
```

These values set the controller's `--mirror-bucket`, `--mirror-prefix`, `--mirror-node-selector` and `--mirror-tolerations`, and `--mirror-image` to the chart's controller image.

- **Mirror Jobs** run in `modelwarm-system` as the service account `modelwarm-mirror`. It needs `s3:GetObject`, `s3:PutObject` and `s3:AbortMultipartUpload` on `<bucket>/<prefix>/*`, and `s3:ListBucket` on the bucket.
- **Nodes** read the bucket with their own identity, the instance role, which needs `s3:GetObject` on `<bucket>/<prefix>/*`. With a bucket, the agent gets no rights to Secrets.
- The region comes from the AWS environment, or else from EC2 instance metadata.
- A cache stays `Pending` until its revision is mirrored. `kubectl -n modelwarm-system get jobs` shows the copies, and the revision's `Mirrored` condition their result: `kubectl get modelrevision "$rev" -o jsonpath='{.status.conditions[?(@.type=="Mirrored")]}'`.
- Turning the mirror on or off deletes nothing the nodes hold.

### How many nodes fetch at once

`spec.rollout.maxConcurrentNodes` is 4 by default, with the mirror on too. On a large pool this limit, not the source, decides how long a rollout takes. These are the times until every node has a 65 GB model. They are calculated from the fetch rates of one instance type, a g5.2xlarge, and no run had more than 2 nodes ([decision 0006](decisions/0006-peer-fetch.md#the-problem-in-numbers)):

| Nodes | Hugging Face, 4 at once | Hugging Face, 16 at once | Mirror, 4 at once | Mirror, all at once |
|---|---|---|---|---|
| 10 | 28 min | 9 min | 53 min | 35 min |
| 100 | 3.9 h | 66 min | 4.3 h | 35 min |

The mirror times include the Job that fills the bucket, 26 minutes here. A node that joins later does not wait for it again.

- **With the mirror**, raise the limit up to the number of nodes in the pool.
- **Without the mirror**, raise it in steps, and stop if nodes start to fail with 429. Each node sends the Hub one request per file of the model, so the Hub's request quota limits how many nodes can start a fetch in 5 minutes. Past it the Hub answers 429, and the nodes wait for the next window. The quota belongs to the token, or to the public IP address without one, so caches that roll out together share it. Quotas as [the Hub](https://huggingface.co/docs/hub/rate-limits) gave them on 24 Dec 2026, and the nodes they allow for a model of 11 files, such as Llama-3.1-8B (calculated):

  | Hub plan | Requests per 5 minutes | Nodes per 5 minutes, 11 files |
  |---|---|---|
  | No token | 3,000 | 270 |
  | Free | 5,000 | 450 |
  | PRO | 12,000 | 1,090 |
  | Team | 20,000 | 1,810 |
  | Enterprise | 50,000 | 4,540 |

  No run had more than 2 nodes, so what else slows many nodes down, such as the NAT gateway or the Hub's CDN, is not measured.

- **On nodes that already serve pods**, raise it in steps and watch latency. A fetch uses the node's disk and network, and its effect on a serving pod has not been measured.
- **Behind a NAT gateway**, every node's download from Hugging Face is billed, whatever the limit. The mirror downloads once.

You can change the limit at any time, during a rollout too:

```bash
kubectl patch modelcache <name> --type=merge -p '{"spec":{"rollout":{"maxConcurrentNodes":16}}}'
```

## 11. The compile cache (opt-in)

vLLM compiles the model's graphs and kernels at every start, 22 s of a 104 s start in the [baseline](baseline.md), and keeping what it compiled took 27 s off a start there. With the compile cache, the first pod of a namespace on a node leaves what it compiled on that node, and later pods of the same image, arguments, service account and GPU start with it ([decision 0003](decisions/0003-compile-cache.md)). It is new in v0.2.0. After an upgrade from v0.2.0, the first start from each tree says `Stale` and the next pod captures a new one, because trees now hold one more file. The operator turns it on for the cluster, and each namespace opts in:

```bash
helm upgrade modelwarm oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version <version> \
  --namespace modelwarm-system --reset-then-reuse-values --set compileCache.enabled=true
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

## 12. Image warming (opt-in)

A new node pulls the engine image only once it has the model, which took 251 s for vLLM on the playground after a 126 s fetch ([decision 0004](decisions/0004-image-warming.md)). With image warming, each node pulls the images its caches list while it fetches the model, and keeps the warming taint until the pull ends. It is off by default. On the playground a new node was Ready after 396 and 400 s with it, against 572 s without ([baseline](baseline.md#the-rerun-with-the-taint-fix-1-jan)). It needs Kubernetes 1.35 or later, where `image` volumes are on by default, and containerd 2.1 or later on the nodes. The chart refuses to render it on an older cluster. The operator turns it on for the cluster, and each cache lists its pods' images, pinned by digest:

```bash
helm upgrade modelwarm oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version <version> \
  --namespace modelwarm-system --reset-then-reuse-values --set imageWarm.enabled=true
kubectl -n team-a patch modelcache qwen --type=merge \
  -p '{"spec":{"images":["docker.io/vllm/vllm-openai:v0.11.0@sha256:<64 hex>"]}}'
kubectl -n team-a wait modelcache/qwen --for=condition=Images --timeout=2m
kubectl get nodecache -o custom-columns='NODE:.metadata.name,IMAGES:.status.images[*].phase'
```

- **The pull.** The agent pulls each image through a pod in the node namespace that mounts the image as a volume, so the kubelet pulls it with the node's own credentials, and nothing from the image runs. The image is `Pulling`, then `Present`. An image the node cannot pull, such as one that needs a pull secret, is `Failed` after `imageWarm.pullDeadline` (15 minutes), and the agent tries again with backoff. It stays `Failed` while the retries run, and is `Present` once one succeeds. The deadline counts from the reader's creation, and the kubelet pulls one image at a time by default, so set it to cover the node's pulls in a row. Pods still pull for themselves what the node could not.
- **The taint.** A node that joins with the warming taint keeps it while one of its images is `Pulling`, so the first pod there finds the image and the model. A `Failed` image does not hold it.
- **The image's disk.** The vLLM image is 10 GB packed and 26 GB unpacked, and the node writes both. On a disk of about 130 MB/s the pull took over 4 minutes, and the first engine started slowly after it. Keep images on a fast disk: local NVMe, which Karpenter's `instanceStorePolicy: RAID0` sets up for containerd on EKS, or a gp3 volume with more than the default 125 MiB/s. The gain is not measured here ([baseline](baseline.md#the-root-disk-sets-the-pace-2-jan)).
- **Bounds.** A cache lists at most 2 images and a node at most 8, those of the earliest caches first. A cache whose images did not all fit has `Images=False` with reason `TooManyImages`.
- **Turning it off.** `imageWarm.enabled=false` removes every node's image rows and pull readers, and each cache that lists images says `Images=False`, `Disabled`. Turn it off before you roll back to a release whose agent does not pull images, or the pull readers that ended stay in the node namespace. ModelWarm never deletes an image from a node: the kubelet's image garbage collection does.

## 13. Nodes from an autoscaler

An autoscaler adds a node for a pod that uses a model when no node has room for it. The node must join with the startup taint `modelwarm.io/warming:NoSchedule`. Placement then gives it the caches whose selector matches it, and the controller removes the taint once each of them is Ready there. The pod waits in `Pending` until then, and binds to a warm node.

This was run with Karpenter v1.15.3 and its KWOK provider on kind, by [hack/autoscale/run.sh](../hack/autoscale/run.sh). The nodes there have no kubelet and no agent. KWOK marks them Ready and their pods Running, and the script writes each node's `NodeCache` status in the agent's place. Karpenter, the scheduler, the webhook and the controller are the real ones. No cloud node, GPU or real fetch took part. Cluster Autoscaler was not run. Its part below comes from its docs and source.

### Karpenter

Put the startup taint and the label your caches select on in the NodePool's template:

```yaml
apiVersion: karpenter.sh/v1
kind: NodePool
metadata:
  name: gpu
spec:
  template:
    metadata:
      labels:
        nvidia.com/gpu.present: "true"      # the key and value of the caches' placement.nodeSelector
    spec:
      nodeClassRef: {group: karpenter.k8s.aws, kind: EC2NodeClass, name: gpu}   # your provider's NodeClass
      taints:
        - {key: nvidia.com/gpu, effect: NoSchedule}
      startupTaints:
        - {key: modelwarm.io/warming, effect: NoSchedule}
      expireAfter: 168h
  disruption:
    consolidationPolicy: WhenEmpty
    consolidateAfter: 10m
```

What the run showed (measured, unless the line says otherwise):

- **The webhook's `nodeSelector` picks the NodePool.** A pod with the annotation got a node of this NodePool 1 s after it was created, though another NodePool weighed more. Karpenter makes a node for a selector only when a NodePool sets that label, so the label goes in `template.metadata.labels` or in `requirements`. Karpenter puts those labels on the node when it registers it, in the same write that swaps its `karpenter.sh/unregistered` taint for the startup taints (read: `pkg/controllers/nodeclaim/lifecycle/registration.go`).
- **The preferred ready label does not slow Karpenter.** No new node can have the label, so Karpenter drops it in the same pass and logs `relaxing soft constraints`.
- **The pod waits, and Karpenter adds no second node.** Karpenter counts a node with a startup taint as capacity, and nominates it for the pod (`Pod should schedule on: nodeclaim/...`). One NodeClaim stayed for the pod while its node warmed. The NodeClaim is `Initialized` only after the taint goes.
- **Without a controller the taint stays.** With the controller at 0 replicas and the model Ready on the node, the taint stayed and the pod waited. The new leader removed it 1 to 3 s after the controller came back. The webhook refuses pods that use a model until its Service has a ready endpoint, a few seconds later.
- **Several new nodes warm in waves.** With `rollout.maxConcurrentNodes: 1`, two new nodes for two pods warmed one after the other. The second kept its taint, with nothing placed, until the first was Ready. With the default of 4, up to 4 new nodes fetch at once (read).
- **Consolidation removes an empty warm node.** With `consolidateAfter: 20s`, Karpenter deleted an empty warm node 41 to 50 s after it last had a pod or its model became Ready, over three runs. The garbage collector deleted its `NodeCache` with it. Its models go with the node, so the next node fetches them again. Set `consolidateAfter` to how long you want an idle warm node kept.

Pitfalls:

- **A node that never warms is never replaced.** A node whose fetch fails, or whose agent never reports, keeps the taint. Karpenter deletes a node that does not register within 15 minutes, but has no timeout for one that registers and never loses a startup taint (read: `liveness.go`). It does not consolidate it, even empty (read: `statenode.go`, measured for 60 s). It makes no other node for the pods that wait, which it has nominated for this node. The run kept such a node for 16 minutes. It goes only when `expireAfter` passes or you delete its NodeClaim. A failed fetch keeps the cache `Ready=False` with `Warming`. A node whose agent never reports does not: after 5 minutes placement stops counting it, and the cache can say `Ready` while the node keeps its taint and the pod waits. The cache counts such a node in `status.nodes.silent`, and its `Ready` message ends with `1 matching node is not counted, as its agent has not reported within 5m0s`. The NodeClaims show both cases, with `Initialized=Unknown` and reason `StartupTaintsExist`:

  ```bash
  kubectl get nodeclaim -o custom-columns='NAME:.metadata.name,NODE:.status.nodeName,INITIALIZED:.status.conditions[?(@.type=="Initialized")].reason'
  ```

  Read the node's `NodeCache` status for the reason, then fix it, or delete the NodeClaim to get a new node.
- **A node too small for a model loses its taint, and the pod lands there without it.** Once the agent reports a disk with no room for a revision above `placement.diskReservePercent`, placement takes the revision off the node, and the node no longer waits for it. If no other cache holds the taint, it goes, and the pending pod binds there. The cache says `NoRoom`. With a real kubelet the pod then waits in `ContainerCreating` with `FailedMount`, as in [A node that cannot hold both versions](#a-node-that-cannot-hold-both-versions) (inferred). Give the NodePool's instances a store with room for every cache that selects them.
- **With the mirror on, a new cache does not hold the taint until it is mirrored.** Placement does not wait for a revision nodes cannot fetch yet, so a node that joins then loses its taint at once, and a pod admitted then can bind there and wait at the mount (read: `unfetchable` in `internal/controller/placement/plan.go`, not run).

### Cluster Autoscaler

These points are from the Cluster Autoscaler FAQ and the source of `sigs.k8s.io/cluster-autoscaler` v0.0.0-k8s.v1.37.1, `pkg/utils/taints/taints.go`. They were not run.

- Register each node with the taint and the label, with the kubelet flags `--register-with-taints=modelwarm.io/warming=:NoSchedule` and `--node-labels`. A node that joins with the taint, but without a label a cache selects, loses the taint at once, because no cache targets it (read: `plan.go`).
- Run Cluster Autoscaler with `--startup-taint=modelwarm.io/warming`, or `--startup-taint-prefix=modelwarm.io/`. Its built-in prefixes, `startup-taint.cluster-autoscaler.kubernetes.io/` and the deprecated `ignore-taint.cluster-autoscaler.kubernetes.io/`, do not match ModelWarm's taint. With the flag, it counts a node with the taint as unready but expected to become ready, and leaves the taint out of the node templates it scales from. Without it, a template made from a warming node keeps the taint, so a pending pod does not seem to fit the group (inferred).
- Cluster Autoscaler stops while more nodes are unready than 3 or 45% of all nodes, whichever is more (`--ok-total-unready-count`, `--max-total-unready-percentage`). Warming nodes count as unready. It also removes an unready node that has been unneeded for `--scale-down-unready-time`, 20 minutes by default. A node that never warms may therefore be removed and replaced in a loop (inferred).

## 14. Upgrade

`helm upgrade` never updates a chart's CRDs: helm applies them only at install. Apply the new version's CRDs first, or the API server drops the fields the new controller and agent write and refuses the new fields of a `ModelCache`. They then log `the cluster's CRDs are older than the binary` at ERROR.

```bash
helm pull oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version <version> --untar --untardir modelwarm-chart
kubectl apply --server-side --force-conflicts -f modelwarm-chart/modelwarm/crds/
helm upgrade modelwarm oci://ghcr.io/ruslanpylypiuk/llm-warmer/charts/modelwarm --version <version> \
  --namespace modelwarm-system --reset-then-reuse-values --wait --timeout 5m
```

`--force-conflicts` takes the CRDs' fields over from helm, which created them. From a clone of the repository, apply `charts/modelwarm/crds/` instead.

`--reset-then-reuse-values`, in Helm 3.14 or later, keeps the values you set and takes the new chart's defaults for the rest. With `--reuse-values` the new chart does not get the defaults of the values it added, and the upgrade from v0.1.0 fails with `nil pointer evaluating interface {}.enabled`. A failed upgrade like that changes nothing.

From v0.1.0, two defaults are new. Placement leaves 20% of each node's store filesystem free (`placement.diskReservePercent`), so a node with less free space gets no new model, and keeps those it has. The agent starts no fetch that would leave less than 15% free (`agent.diskFloorPercent`). The compile cache and image warming are off until you turn them on. Pods that run keep their model through the upgrade. This was run on kind, from the public v0.1.0, with one node and one small model.

## 15. Uninstall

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
