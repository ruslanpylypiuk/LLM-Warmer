# 0004: An image is pulled when its cache is placed, and the pages a start reads from it are read at mount, by a reader pod that mounts the image as a volume

Status: accepted, 21 Dec 2026, with the choices in [Decisions for the owner](#decisions-for-the-owner). Amended on 22 Dec by the IW0 probe: only the pull is built. [What IW0 settled](#what-iw0-settled) lists the changes. Builds on [0001](0001-warm-the-start-path.md), which named image files as the third part of the start path and left open how the agent warms them. IW1, the API, and IW2, the pull, are built: the pull is off by default (the chart's `imageWarm.enabled`), passes the kind e2e, and was measured on a GPU on 23 Dec, where it met one of its three marks, and again on 1 Jan after a fix, where it met two ([What arm p showed](#what-arm-p-showed)). A probe on kind on 21 Dec checked how `image` volumes and `mincore` behave ([What the kind probe showed](#what-the-kind-probe-showed)). Each number says whether it is measured, with its source, or inferred. The IW0 probe in [PRs in landing order](#prs-in-landing-order) ran before any code, and its results amend this record, as CC0 amended [0003](0003-compile-cache.md). [Unconfirmed](#unconfirmed) lists what rests on reading and not on a run.

## What IW0 settled

The probe ran on 22 Dec on two g5.2xlarge nodes. The numbers are in [baseline.md](../baseline.md#image-warming-probe-iw0-22-dec). Where this section and the rest of the record differ, this section wins.

- **IW3 and IW4 are not built.** Check 4 gave 89 s, and arm m's mark is 85 s or less and at least 20 s better than arm j. [Decisions for the owner](#decisions-for-the-owner), item 6, set this rule before the run.
- **IW2 stays, and may be worth more than this record says.** After a fresh pull 95.3% of the start set is resident, and still is after 10 minutes. So a pull that ends before the pod arrives should also give that first start warm image files (inferred: no start was timed after such a pull).
- **The saving at mount is real, and smaller than the mark.** Arm m0, with everything cold, is 16 s better than arm j. The image is on a gp3 volume that reads at 132 MB/s, where this record assumed 339 MB/s. On a faster image disk arm m could meet its mark. That is not measured, and it is what would reopen IW3 and IW4.
- **IW1 is smaller.** It leaves out `spec.imageProfiles` and `status.images[].profile`, which only a profile needs. No recording pod runs as UID 0.
- **A node lists at most 8 images, not 32, and a row holds only the image.** 32 rows do not fit in etcd's limit on an object beside the other bounds of a `NodeCache`. A row's namespace and revision were for the read at mount. A pull's message holds at most 128 characters.
- **The fetch and the pull can run together.** Each took as long as it does alone.
- **The late reader in `untainted` is explained.** The kubelet mounts a pod's volumes before it pulls its image, and the mount waits for the fetch. The pull then pushed the weights out of RAM. Holding the taint until the pull ends should avoid both. Arm p showed that it does not leave the weights in RAM ([What arm p showed](#what-arm-p-showed)).
- **`warm: Keep` is not next.** Arms m and m0 are equal, so weights in RAM before the mount add nothing at this image disk speed. This answers item 5.

## What arm p showed

Arm p ran twice on 23 Dec, and its control once. The numbers are in [baseline.md](../baseline.md#the-image-pull-on-a-new-node-arm-p-23-dec).

- **The pull works and saves time.** The replica had no `image-pull` phase, and was Ready 454 and 425 s after the node was labelled, against 526 s in the control.
- **The taint goes 55 s after the pull, not 5 s.** `Present` waited for the pull reader's end, and containerd took 52 s to clean up the ended container before the kubelet could report it. What blocked it is not established. The reader was reported as running before that. Since this run the image is `Present` once the reader's container has started, which needs the image to be on the node ([The pull](#the-pull)). Measured on 1 Jan: the taint goes 1.4 and 1.2 s after the later of the fetch and the pull, so this mark is met.
- **The replica is Ready 191 and 162 s after the pull, not 110 s.** 55 s of it is the point above. The rest is the weights: they were not in RAM at the mount, and the reader finished about when the engine asked for them, or after.
- **A pull that ends before the mount does not keep the weights in RAM.** This record and IW0 expected it to. The control shows that they are not there right after a fetch either.
- **Item 5 is open again.** `warm: Keep` was put aside because the import from a cold image disk hid the weights. After a fresh pull the import takes 9.9 s, so the weights are what the start waits for. Reading them while the taint is still on is an option. It is not designed.
- **The rerun of 1 Jan still misses 110 s.** The replica was Ready 138 and 137 s after the pull. With the taint gone at once, the pod starts in the first minute after the pull, and its imports are slower there. The weights reader ended 17 and 28 s before the engine asked, but only 10.8 and 12.3 GB of 15.24 GB were in RAM. So reading the weights earlier helps only if they then stay in RAM. The root volume's 132 MB/s is the likely limit, of the pull and of the start right after it ([baseline](../baseline.md#the-root-disk-sets-the-pace-2-jan)). The next measurement is a node with its images on a faster disk, before any code.

## The question

A vLLM start on a warm node takes 105 s (arm j3, measured, [baseline.md](../baseline.md)). Arm g took 28 s off a start with the image's files already in RAM. A new node spent 251 s on the image pull, after the 126 s it waited for the model. Three questions follow.

1. How does a node get the image before a pod needs it?
2. How do the pages a start reads from the image get into RAM in time?
3. Can the agent do both without running a tenant's image, and without a right it does not have today?

## What the baseline shows

Every number in this section is measured unless it says inferred. The sources are [baseline.md](../baseline.md) and the files under `hack/baseline/results`.

### Where arm g's 28 s went

Medians of 3 runs each, from `results/f-*.json` and `results/g-*.json`.

| Phase, as the tracer names it | Arm f | Arm g | Saved |
|---|---|---|---|
| `pod-setup`, at 1 s resolution | 2.0 s | 1.0 s | 1.0 s |
| `runtime-import` | 24.8 s | 9.1 s | 15.7 s |
| `engine-init`, before the weights | 2.8 s | 1.8 s | 1.0 s |
| `weight-load`, from S3 | 14.4 s | 14.7 s | -0.3 s |
| `compile` | 14.5 s | 11.1 s | 3.4 s |
| `engine-init`, after the compile | 13.2 s | 12.0 s | 1.2 s |
| `engine-other` | 30.1 s | 24.5 s | 5.6 s |
| `ready-wait` | 2.0 s | 1.7 s | 0.3 s |
| Sum | 103.8 s | 75.9 s | 27.9 s |

- **22 s of the saving come before the engine's first weight read.** The streamer's first progress line is 58.0 s after the container starts in `f-2.log`, and 36.0 to 36.1 s after it in `g-1.log`, `g-2.log` and `g-3.log`.
- **4.4 s come after it.** From that line to `Application startup complete` takes 43.6 s in `f-2.log` and 39.2 s in `g-1.log`.

### What was in RAM in arm g

Arm g is arm f without the `drop_caches` before each run (`hack/baseline/run.sh`, lines 75 to 79). Its RAM held every page the start before it had read. That is more than the image's files.

- **Files from outside the image.** The NVIDIA runtime mounts the driver's libraries from the host into the container. The kept compile cache is a hostPath. Both stayed in RAM too.
- **No weights on disk.** Arms f and g stream the weights from S3 in 14.4 to 14.7 s. The page cache held no 15.24 GB of weights, and the disk had no weights to read.

So 28 s is the most that warm image files can give. No run has separated the image's share, and no run has had the image's files and 15.24 GB of weights in the page cache of the 32 GB node together.

### The saving runs into the weights reader

ModelWarm's weights come from the node's disk, through the reader pod that `internal/agent/warm` starts at mount. From `j-1.log`, `j-1.warm.log` and the arm i table:

| Event, in seconds after `NodePublishVolume` returns | Arms i and j |
|---|---|
| The agent creates the weights reader | 0.2 to 0.4 |
| The engine's container starts | 1.5 |
| The weights reader's first read, at the latest | 2.5 to 3.4 |
| The weights reader finishes, after 45.0 s at the disk's cap of 339 MB/s | 47.3 to 48.4 |
| The engine reads its first shard | 57.0 to 58.0 |
| The engine has loaded the weights | 59.2 |

The reader wins by 8.6 to 10.5 s today. With warm image files the engine reaches its first shard 22 s sooner, about 36 s after the publish (inferred). The reader still needs 48 s. The engine then waits on the disk for the last shards.

| Start on the playground's g5.2xlarge | Estimate | How it is inferred |
|---|---|---|
| Arm j today | 105 s | Measured, arm j3 |
| Image files and weights both in RAM before the engine asks | 77 s | 105 s less arm g's 28 s |
| Image files in RAM in time, weights read at mount, on two devices | about 90 s | The weights are loaded when the reader ends, about 49 s after the publish against 59.2 s. Add the 4.4 s that come after the weights |
| The same on one device, with the image's files beside the weights | about 90 s plus the start set's size at 339 MB/s | One device serves both readers |
| Each row with the compile cache of [0003](0003-compile-cache.md) | 15 s less | CC0, one run |

- **The disk bounds the cold start.** 15.24 GB at 339 MB/s takes 45 s whatever the engine does. On this node class the full 28 s needs the weights in RAM before the mount.
- **The imports do not share that bound today.** `runtime-import` takes 24.8 s in arm j, with the weights reader at the disk's cap, and 24.6 s in arm c, with no reader. So the image's files are probably not on the capped NVMe (inferred). The repo does not record where the playground keeps containerd's root. The CSI test fixture shows k3s's default, `/var/lib/rancher/k3s/agent/containerd`.

### What a new node costs

From `results/twonode-untainted` and `results/twonode-newnode`:

- **The pull came after the fetch.** In `untainted` the replica waited 126 s for the model, then 251 s for the 9.3 GiB image, and was Ready after 548 s. The kubelet mounts volumes before it pulls images. On 14 Dec the same pull took 301 s.
- **With the image present, the new node's replica took 241 s.** In `newnode` it waited 141 s `Pending` on the taint, and was Ready 99 s after it was scheduled.
- **A new node without the image, under the taint, would take about 491 to 541 s (inferred).** 141 s, then a pull of 251 to 301 s, then 99 s. No run has measured it.
- **The weights reader started late.** In `untainted` its container started one second after the engine's pull ended, 4.5 minutes after the agent created the pod. The cause is not established.
- **A pull did not leave the node fully warm.** Right after its pull, the `untainted` replica imported in 16.8 s, between cold (24.8 s) and warm (9.1 s). It is one run, and the weights were read from disk during it.
- **Pages from an earlier start did not all stay.** In `newnode`, gpu2 had run the same image 3.5 minutes before, and its page cache was not dropped. `runtime-import` still took 25.6 s, the cold number, while `engine-other` took 24.7 s, arm g's number. It is one run, and the repo does not explain it. Memory pressure that evicts the pages a start read first is the likely cause (inferred).

## Decision

This record uses four words. The start set is the pages of an image's files that one engine start reads. A profile is the list that names them, for one image digest on one node. The image reader is the pod that pulls, records or reads an image. The weights reader is the reader pod of today.

1. **ModelWarm pulls the image ahead and reads its start set at mount, and the two are separate wins.** Pulling the image ahead puts its files on the node's disk, which is worth the shorter of the fetch and the pull on a new node, 126 to 141 s here (inferred). Reading the start set puts the pages in RAM, which is worth up to 28 s.
2. **A `ModelCache` names its images, pinned by digest.** `spec.images` holds at most two. The default is none, and then nothing in this record happens.
3. **The agent pulls an image when placement lists it, while the node fetches the model.** It creates an image reader on its own node. The pod mounts the image as a Kubernetes `image` volume, so the kubelet pulls it with the node's own credentials. Nothing from the image runs. The agent gets no CRI socket.
4. **The warming taint also waits for the image.** A node that lacks a 9.3 GiB image is colder than one that lacks the weights.
5. **A profile is recorded from a real start.** When a pod that runs a listed image is Ready, the controller asks that node's agent for a profile. An image reader lists the resident pages of the image's files with `mincore`. ModelWarm knows nothing about the engine.
6. **At mount the agent reads the start set, beside the weights reader.** An image reader reads the profile's pages, 16 files at a time. The two readers are separate pods, so neither waits for the other.
7. **A profile stays on its node, holds at most a set number of bytes, and is written once.** A new node has no profile.

**What this design does not do.** It does not put the weights in RAM before the mount. So on the playground it is expected to reach about 90 s on a cold node, and 77 s only when the weights are already resident (both inferred). [Decisions for the owner](#decisions-for-the-owner) asks whether `warm: Keep` is the next item.

## What "warm image files" means

containerd unpacks each layer into a directory of its overlayfs snapshotter. A container's root filesystem is an overlay mount over those directories. overlayfs keeps no page cache of its own for a file that it has not copied up. A read goes to the layer's file, and the pages belong to that file's inode. Every mount that shares the layer shares the pages.

- **An `image` volume is one more mount of the same layers.** A page that the image reader reads through the volume is the page that the engine reads through its root filesystem. This holds for the overlayfs snapshotter, which is the default of containerd and of k3s. It is measured on kind, in the next section.
- **The whole image is too much.** The image is 9.3 GiB as pulled. Its unpacked size is not recorded. Read whole at the NVMe's 339 MB/s, even 9.3 GiB takes 29 s, and it does not fit in 32 GB beside 15.24 GB of weights and the engine. The reader must read only what a start reads.
- **Only a real start says what a start reads.** This answers the question [0001](0001-warm-the-start-path.md) left open. Running the image once with a no-op import cannot get arm g's 28 s, because 12 of them are outside the imports. A recorded profile covers them, and needs no knowledge of the engine.
- **`mincore` records pages, not reads.** It also reports a page that is resident for another reason, such as one the unpack wrote. The byte cap in [The profile](#the-profile) refuses a profile that such pages inflate.

### What the kind probe showed

Measured on 21 Dec 2026 on kind with Kubernetes 1.35.0, containerd 2.2.0, overlayfs and Linux 7.0. One pod ran `alpine:3.22` by digest. A second pod on the same node mounted that image as a volume, with one container as UID 65532 and one as UID 0, both with every capability dropped. The file was the image's `libcrypto.so.3`, 1222 pages, dropped from the page cache first.

| Question | Result |
|---|---|
| Does a container's read show through the volume? | Yes. After the first pod read 1 MiB, UID 0 counted 320 resident pages, against 0 before. The 64 pages over 1 MiB are the kernel's readahead (inferred) |
| Does `mincore` work for a non-root reader? | No. UID 65532 was told that all 1222 pages were resident. Since Linux 5.2 the kernel says so to a caller that neither owns the file nor may write it, and returns no error |
| Does it need a capability? | No, for a file that root owns. UID 0 had none |
| Is the volume `noexec`? | No. The mount options have no `noexec`, and a binary of the image ran from the volume |

So a record runs as UID 0 with no capability. A non-root record would list the whole image, and the cap would refuse every profile.

## The image reader

One pod shape does three jobs, told apart by its arguments. It is the weights reader's shape with other volumes. The example is the read job. A pull has the `image` volume only. A record runs as UID 0, still with every capability dropped.

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: mw-image-<12 hex of the digest>-<8 hex of the node name>
  namespace: modelwarm-system-node
  labels: {app.kubernetes.io/name: modelwarm-warm, modelwarm.io/image: <12 hex of the digest>}
spec:
  nodeName: <the agent's node>
  restartPolicy: Never
  activeDeadlineSeconds: 3600
  automountServiceAccountToken: false
  tolerations: [{operator: Exists}]
  securityContext: {runAsNonRoot: true, runAsUser: 65532, runAsGroup: 65532, seccompProfile: {type: RuntimeDefault}}
  containers:
    - name: warm
      image: <the agent image>
      args: [warm, --image=/image, --profile=/profile/profile, --keep-free=<bytes>]
      resources: {requests: {cpu: 100m, memory: 32Mi}}          # no limit, as for the weights reader
      volumeMounts:
        - {name: image, mountPath: /image, readOnly: true}
        - {name: profile, mountPath: /profile, readOnly: true}  # read-write for a record only
      securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
  volumes:
    - name: image
      image: {reference: docker.io/vllm/vllm-openai@sha256:<64 hex>, pullPolicy: IfNotPresent}
    - name: profile
      hostPath: {path: <store>/profiles/<64 hex>, type: Directory}
```

| Job | Arguments | When the agent starts it | What it does |
|---|---|---|---|
| Pull | `warm --image=/image` | An image is in the spec and not `Present` | Its container can start only when the kubelet has pulled the image. It opens the volume's root and exits |
| Record | `warm --image=/image --record=/profile/profile` | The controller asks for a profile | It walks the volume, lists the resident pages of each regular file, and writes the profile |
| Read | `warm --image=/image --profile=/profile/profile --keep-free=<bytes>` | A pod mounts a revision that the image is listed for | It reads the profile's page ranges, 16 files at a time |

- **One name per image and node.** Two jobs for one image never run together. A mount that finds an image reader running starts none, as a mount that finds a weights reader does today.
- **The reader does not trust the image.** The image is a tenant's data. The reader opens each name without following a symbolic link, without blocking, and checks on the open descriptor that it is a regular file. It skips everything else. It stops at a set number of files, which is set from IW0's count.
- **The reader does not trust the profile.** A read opens each listed path below the volume's root in the same way, and reads nothing else.
- **A record skips files that root does not own.** Without `CAP_FOWNER`, `mincore` calls every page of such a file resident. IW0 counts how many of the start set's files that leaves out.
- **`mincore` reads nothing.** A record maps each file and asks the kernel which pages are resident. It adds no page to the cache.

## The pull

- **The agent pulls as soon as placement writes the image.** That is the reconcile that adds the revision, so the pull and the fetch start together. The fetch runs in the agent and the pull in the kubelet.
- **`Present` means the pull reader's container started.** The kubelet starts it only once it has pulled the image and mounted the volume, so the agent does not wait for the reader to end, and deletes it at once. A reader that fails, is evicted or passes its deadline after that leaves the image `Present`, as does one whose start the kubelet no longer shows. `pullSeconds` runs from the reader's creation to its container's start. The agent reports `Pulling`, `Present` or `Failed` per image in its status. After a restart it keeps each image's last phase from its own status, because the store's disk does not show a pull. On arm p, waiting for the end cost 52 s ([What arm p showed](#what-arm-p-showed)).
- **A pull that takes too long fails.** An image that is not `Present` 15 minutes after the agent created its pull reader is `Failed`, with a message. The agent deletes the reader and tries again with the fetch's backoff, 10 s doubling to 5 minutes. The image stays `Failed` through the retries, so they do not hold the taint again. 15 minutes is three times the 301 s pull (inferred allowance), and the chart sets it.
- **The taint waits for `Pulling` only.** Placement keeps the warming taint while an image of a cache that targets the node is `Pulling`, or has no status yet and placement wrote it less than 5 minutes ago. That is the rule placement already uses for a node whose agent does not report. A `Failed` image does not hold the taint.
- **The ready label does not change.** `rev.modelwarm.io/<revision>=ready` still says that the weights are on the node.
- **Placement does not read `Node.status.images`.** The kubelet lists at most 50 images there by default, and reports no pull error. The agent's status is the one source.
- **ModelWarm never deletes an image.** The kubelet's image garbage collection owns the node's images. Removing an image from a cache removes its rows and its profile, and leaves the image.
- **The node's credentials only.** The image reader has no pull secret. It pulls what the kubelet can pull without one: a public image, or one that the node's credential provider or the runtime's registry configuration covers.

## The profile

A profile is one file, `<store>/profiles/<64 hex of the digest>/profile`. Each line holds a path below the image's root and the page ranges of that file that were resident.

**When the controller asks.** The cold-start reconciler already handles each pod with a model once, when it is Ready. It adds a request to the node's `NodeCache.spec.imageProfiles` when all of these hold.

1. No container of the pod has restarted.
2. The pod's `ModelCache` lists an image, and a container of the pod names an image with the same digest.
3. The node's status shows that image `Present`, with no profile.
4. No request for that digest is open on the node.

The controller removes a request when the agent has answered it, and after 10 minutes without an answer.

**When a record counts.** The agent writes a profile only when both of these hold.

1. The resident pages add up to no more than `imageWarm.maxBytes`.
2. At least one page is resident.

A record over the cap is answered `Refused`. The next Ready pod on that node causes a new request. On a node that has just pulled the image, the pages the unpack wrote may still be resident, and the record is refused until they have gone.

- **A profile is written once.** Nothing merges or replaces it. Removing the image from every cache that lists it deletes the profile, and listing it again records a new one.
- **A profile is shared by digest.** Two namespaces that list one image use one profile on a node. A profile holds file names of an image that both already name.
- **A late record is harmless.** If the agent restarts, the reader runs a minute later and lists more pages, all within the cap.
- **A probe that passes too early gives a short profile.** The later phases of the start are then read cold, as today.

## The read at mount

`Warmer.OnPublish` gets the revision and the pod's namespace from the kubelet, as today. It starts the weights reader as today. It also starts an image reader for each row of `NodeCache.spec.images` when all of these hold.

1. The row names the revision and the pod's namespace.
2. The revision's entry says `warm: OnMount`.
3. The image is `Present` and has a profile.
4. No image reader of that image runs.

- **The namespace check keeps tenants apart.** Revisions are shared across namespaces. Without the check, an image that namespace B lists would be read at every mount of namespace A.
- **The agent cannot skip a resident start set.** It sees a revision's files and skips the weights reader at 95% resident. It does not see an image's files. So a mount always starts the image reader, one short pod per mount. A read of resident pages costs little. Arm e's engine read 15.2 GB from the page cache in 1.7 s.
- **The reader reads only when the node has room.** It reads `MemAvailable` from `/proc/meminfo`. If that is less than the profile's bytes plus `--keep-free`, it reads nothing and says so in its result. The agent passes the revision's bytes that are not yet resident as `--keep-free`, so the weights come first.

## The order of events

On a new node, with a model and an image listed:

| Step | Today | With this design |
|---|---|---|
| Placement writes the node's `NodeCache` | The agent fetches the model | The agent fetches the model, and the kubelet pulls the image for the pull reader |
| The model is `Ready` | The taint goes. The pod mounts, then waits 251 to 301 s for its own pull | The taint stays while the image is `Pulling` |
| The image is `Present` | | The taint goes |
| The pod mounts | The weights reader starts | The weights reader starts. An image reader starts too when the node has a profile, which a new node does not |
| The pod is Ready | | The controller asks for a profile, and an image reader records it |

- **The fetch and the pull overlap.** They ran one after the other in `untainted` because a pod's own pull starts after its mount.
- **The weights reader never waits for an image.** The image reader is another pod. An image that is missing or slow to mount delays only the image reader.
- **The kubelet pulls one image at a time by default.** While a 9.3 GiB pull runs, another pod on the node that needs a pull waits for it. Under the taint only DaemonSet pods start there.
- **On one device the two readers share its rate.** The image reader has 16 files open and the weights reader one, so the start set goes first, and the weights end later by the start set's read time. On two devices neither slows the other.

## Alternatives considered

| Design | How it works | Why not |
|---|---|---|
| **1. Image volume in a reader pod (chosen)** | The kubelet pulls and mounts the image. The agent image's `warm` reads it | |
| 2. The agent pulls through the CRI socket | The agent mounts containerd's socket and calls `PullImage` | The socket starts any container on the node. Its path differs per distribution, and CRI-O has another. The kubelet's credential providers do not apply to a pull it did not make, and its pull queue does not see it |
| 3. A pre-pull pod that runs the image | A pod whose container is the engine image, with a no-op command | Something from the tenant's image must run, or ModelWarm must inject a binary into it. The `modelwarm-readers` policy would have to admit any image as a container, in a namespace that enforces Pod Security `privileged` |
| 4. Run the image once with a no-op import | [0001](0001-warm-the-start-path.md)'s open question | It is design 3 with engine knowledge added. It covers the 15.7 s of imports and not the other 12 s. It needs CPU for the import itself, with no memory limit, on a tenant's code |
| 5. A hostPath of containerd's snapshot directories | The weights reader's mechanism, pointed at the layers | The path and the layout belong to the runtime. Finding an image's layers needs containerd's metadata, so the socket again. It does not pull |
| 6. Read the whole image | No profile | The image does not fit in RAM beside the weights, and takes longer to read than the engine's imports |

How the agent learns the image:

| Source | Why not |
|---|---|
| **`ModelCache.spec.images` (chosen)** | It exists before the first pod, so a new node pulls during its first fetch. It is bounded, and leaving it empty turns the feature off |
| The images of the pods that use the cache | Nothing is known until a pod exists, which is the pod that pays for the pull. The set grows with every rollout and needs an expiry. It needs the engine container picked, and `coldstart.PickEngine` knows only vLLM |
| A volume attribute that the webhook writes | The agent would act on a string from the pod. It still needs a list from the controller to check it against |

When the profile is recorded:

| Trigger | Why not |
|---|---|
| **A request from the controller when the pod is Ready (chosen)** | The agent cannot read pods, and only a start that reached Ready has read the whole start set |
| A fixed time after the mount | A pod that fails its start would leave a short profile, and a profile is written once |
| At unmount | A pod that served for days has lost the pages it read once at import |

## Data shapes

```yaml
apiVersion: modelwarm.io/v1alpha1
kind: ModelCache
spec:
  images:                          # new, at most 2, each must hold a digest
    - docker.io/vllm/vllm-openai@sha256:<64 hex>
  warm: OnMount                    # unchanged. None still pulls, and reads and records nothing
status:
  conditions: [Resolved, Ready, CompileCache, Images]    # Images is new, written by placement
---
apiVersion: modelwarm.io/v1alpha1
kind: NodeCache
spec:
  revisions: [...]                 # unchanged
  images:                          # new, written by placement, at most 32 rows
    - ref: docker.io/vllm/vllm-openai@sha256:<64 hex>
      revision: hf-c30245698e321974
      namespace: team-a
  imageProfiles:                   # new, written by the cold-start reconciler, at most 8
    - {digest: "sha256:<64 hex>", podUID: ...}
status:
  images:                          # new, one per distinct ref in spec.images
    - ref: docker.io/vllm/vllm-openai@sha256:<64 hex>
      phase: Present               # Pulling | Present | Failed
      pullSeconds: 251
      profile: {phase: Ready, files: 9000, bytes: 2500000000, pod: ..., at: ...}   # Ready | Refused
```

- **No new kind.** An image's state on a node is rows in that node's `NodeCache`, as [PLAN.md](../PLAN.md) asks of per-node state.
- **A row per namespace, revision and image.** Placement writes one for each image of each cache that targets the node, the earliest cache first, up to 32. A cache whose rows did not fit has `Images=False` with the reason.
- **`spec.imageProfiles` has its own field manager.** Placement applies `spec.revisions` and `spec.images`. The cold-start reconciler applies the requests. One manager that applied the spec without the other's list would delete it, as [0003](0003-compile-cache.md) found for `captures`.
- **Each row keeps one writer.** The controller writes the spec, and the agent writes the status.
- **The API server refuses an image without a digest.** The pattern is a reference that ends in `@sha256:` and 64 hex characters. A tag before the digest is allowed.
- **The sizes and counts in the example are invented.**

On the node, the store gains one directory:

```
/var/lib/modelwarm/
  profiles/<64 hex of the digest>/profile     the profile, written by an image reader
```

The agent makes each directory, owned by root and readable by all, and deletes it when no row names the digest and no image reader runs. The agent never reads a profile. It checks that the file exists, without following a link.

## Trust and security

- **The agent's RBAC does not change.** It may already create, read and delete pods in the node namespace. The controller's does not change either.
- **The `modelwarm-readers` policy widens in three places.** A reader's volume may also be an `image` volume whose `reference` ends in `@sha256:` and 64 hex characters. A reader may mount read-write one hostPath, under `<store>/profiles/`. A reader whose only volumes are one `image` volume and that hostPath may run as UID 0. Everything else stays: the agent's own node, the agent image, the `warm` subcommand, no environment, non-root for every other reader, no capability, no host namespace, no service account token.
- **The chart renders the wider rule only with `imageWarm.enabled`.** A CEL expression that names a field the API server's pod schema lacks may not compile, and the policy fails closed, which would stop the weights reader too (inferred). IW2 checks the chart on the oldest Kubernetes it supports.
- **A stolen agent token gains nothing new.** It can make its own node pull any image by digest and mount it read-only into an agent-image container that has no capability, as UID 0 at most. The agent itself is a privileged root container. Root on that node can already pull any image.
- **Nothing from the image runs.** The container that reads the volume is the agent image, and the policy fixes its command. The mount itself does not prevent it: Kubernetes' 1.31 announcement says `noexec`, and containerd 2.2.0 did not set it on kind.
- **A pre-pulled image gives a tenant no image it could not get.** The node pulled it with the node's credentials, which every pod on the node already pulls with.
- **A tenant can fill a node's image disk.** Each cache lists at most two images, and nothing counts their bytes against placement's free-space check. A tenant that may create pods on those nodes can already do this. The operator's switch is the control.
- **A profile is data.** A wrong or forged one makes an unprivileged reader read other pages of the same read-only image, up to the cap. The writable directory holds one image's profile, and only a record can write it. The agent never opens the file.

## Page cache and switches

- **A profile holds at most `imageWarm.maxBytes`.** The proposed default is 4 GiB, a placeholder until IW0 measures a start set. It is the most page cache one image takes.
- **A mount reads only the images that the pod's namespace lists for the revision.** One cache lists at most two.
- **The weights come first.** See `--keep-free` in [The read at mount](#the-read-at-mount).
- **The pages are page cache.** The reader has no memory limit, for the reason [0001](0001-warm-the-start-path.md) gives. The kernel reclaims the pages under pressure. 0001's risk of kubelet eviction from `active_file` pages grows by the start set.

The switches:

- **An operator turns the feature on.** The chart's `imageWarm.enabled` is off by default. Off, placement writes no image row, the policy stays as it is today, and `spec.images` gives `Images=False` with reason `Disabled`.
- **A tenant opts in by listing an image.** An empty `spec.images` is the default.
- **`warm: None` keeps the pull and drops the rest.** No profile is recorded, and nothing is read at mount.
- **Removing the image undoes it.** Its rows and its profile go on the next reconcile.

## Failure modes

| Failure | Effect | Recovery |
|---|---|---|
| The image cannot be pulled: a wrong digest, a registry that needs a pull secret, or a registry that is down | The pull reader stays in `ContainerCreating`, and the image is `Pulling` | `Failed` after 15 minutes, with a message. The taint goes. The agent retries with backoff. Pods pull for themselves, as today |
| The cluster has no `image` volumes: a Kubernetes below 1.35 without the feature gate, or a runtime without support | The API server refuses the reader, or its container never starts | `Failed`, with the API server's message or the deadline. Everything else works as today |
| The kubelet's garbage collection removes a pre-pulled image | The status still says `Present` | The next image reader pulls it again, at the next mount, while the engine's container waits for the same pull. The weights reader is not delayed |
| A large pull holds the kubelet's pull queue | Other pods on the node that need a pull wait | Under the taint, only DaemonSet pods. An operator can raise the kubelet's `maxParallelImagePulls` |
| The agent restarts during a pull or a read | The reader goes on. Readers have no owner | The new agent finds it by its label, reports it, and deletes it: a pull reader once its container has started, a read reader when it ends |
| No profile on the node: a new node, a refused record, or no pod has been Ready yet | No read at mount. The start is as today | The next Ready pod causes a request |
| The profile came from a start with another model or other flags | Some reads are wasted and some pages are read cold | None in version 1 |
| The node is short of RAM | The image reader reads nothing | The start is as today. The Event says so |
| The agent is down when the controller asks | No profile | The controller removes the request after 10 minutes. The next Ready pod causes a new one |
| The controller is down | No requests | Pulls and reads go on. They need only the agent |
| The pages a start read are evicted before the record | A short profile | None in version 1. IW0 measures whether this happens on a 32 GB node |
| Another snapshotter, where a volume does not share pages with a container | The read does not help the engine | Turn the feature off. Version 1 is checked on overlayfs only |
| The engine's own pull runs while a pre-pull runs, because a pod landed first | Both wait for one pull | The kubelet and the runtime pull each layer once (inferred) |

## Measurement

The node class, model and flags are the baseline's. The baseline's pod names the image by tag, and these arms name it by digest. The page cache is dropped before each run unless a row says otherwise. Arms j, m and m0 run in one session and alternate.

| Arm | Setup | Pass mark |
|---|---|---|
| m | Arm j with the image listed and a profile on the node. After the drop, the weights are read into RAM before the pod is created, as arm e does. Only the image's files are cold | Median 85 s or less, and at least 20 s better than arm j |
| m0 | Arm m without reading the weights first. Everything is cold | At least 10 s better than arm j. The time of the first shard read and the time the weights reader ends are reported |
| p | `twonode.sh newnode` with the image listed, and gpu2 without the model and without the image | The replica's `image-pull` phase is 0 s. gpu2 loses the taint within 5 s of the later of the fetch's end and the pull's end. The replica is Ready within 110 s of that |

- **Where 85 s comes from.** The floor is 77 s (inferred above). The image reader's first read comes up to 2 s after the engine's container starts, as the weights reader's does today. Until the reader has passed the engine, the engine imports at cold speed, which does 9.1 s of work in 24.8 s. An allowance of 8 s covers a start set of about 3.6 GB at 339 MB/s (inferred). IW0 runs this arm by hand first, and its result replaces the allowance.
- **Where 10 s comes from.** The estimate is about 15 s on two devices. The baseline calls a difference of 10 s or more real.
- **Where 110 s and 5 s come from.** In `newnode` the replica was Ready 99 s after it was scheduled, and the taint went 1 s after the fetch's end. A start on gpu1 takes 105 s.
- **An arm m or m0 run without an `ImageWarmed` Event is void.**
- **The compile cache adds a row when CC5b lands.** Arm m with a kept tree is expected at about 62 s (inferred). [0001](0001-warm-the-start-path.md) expected 60 to 65 s.

GPU runs needed:

1. **IW0, before any code, about 3 GPU-hours (estimate), two nodes for checks 6 to 8.**
2. **Arms j, m and m0, 5 runs each, and arm p twice, about 2 GPU-hours (estimate).**

## PRs in landing order

| PR | What lands | Verify |
|---|---|---|
| IW0 probe | `hack/baseline` only, written into `baseline.md`. (1) Where containerd keeps the image on gpu1, on which device, that device's read rate with `fio`, and the image's unpacked size and file count. (2) The start set: after a drop and one arm j start, the resident pages of the image's files, in bytes and files, by top directory, and the resident bytes of the host's NVIDIA libraries. (3) The floor: arm j twice with no drop between, which is arm g on ModelWarm's path. `runtime-import` of the second start, `MemAvailable` and `residentBytes` at Ready. (4) Arm m by hand: a pod created with the engine's pod reads the start set from check 2. (5) Arm m0 by hand. (6) After a fresh pull on gpu2, the resident share of the start set, at once and after 10 minutes. (7) On gpu2 with no model and no image, the fetch and a pull started together, each against its time alone. (8) Why the weights reader started late in `untainted`: the kubelet's `serializeImagePulls` and `maxParallelImagePulls`, and its log and containerd's during a repeat. (9) A pod with an `image` volume of the engine image by digest, as UID 65532, on the playground's Kubernetes and containerd: that it starts, its mount options, that a read through it makes the page resident for a container of the image, that `mincore` through it as UID 0 shows what a container read, how many files root does not own, and the time to walk the whole image. (10) The profile's size on disk | Each item that [Unconfirmed](#unconfirmed) says IW0 settles is settled, or this record is amended before IW1. Check 4 meets arm m's mark, or IW3 and IW4 are not built |
| IW1 API | `ModelCache.spec.images` and the `Images` condition. `NodeCache` `spec.images`, `spec.imageProfiles` and `status.images`. `api.md` | envtest matrix: an image without a digest, a third image, a 33rd row and a changed request are refused. `make crdcheck` |
| IW2 pull | Placement writes the rows, sets `Images`, and holds the taint for `Pulling`. The agent's pull reader, its phases and Events. The policy admits an `image` volume by digest. Chart `imageWarm.enabled` and `pullDeadline` | Unit: `Plan` holds the taint for `Pulling`, and not for `Failed` or for a silent agent after 5 minutes. kind e2e: a listed image is `Present` and on the worker, a digest that does not exist is `Failed` and the taint goes, a reader with a tag, or a pull reader as UID 0, is refused by the policy, and with the switch off no row is written. `chartcheck`: the agent's rights are unchanged. GPU: arm p |
| IW3 record | The request from the cold-start reconciler. The reader's walk and `--record`. The profile directory, and the policy's one writable path. `status.images[].profile` | Unit: the walk skips a link, a device and a FIFO, and stops at its bounds. kind e2e with a stand-in engine that reads one file of its image: after Ready the profile lists that file, a pod that restarted causes no request, a record over the cap is `Refused` |
| IW4 read at mount (review-gated) | `OnPublish` starts the image reader. `--profile` and `--keep-free`. Events `ImageWarmed` and `ImageWarmSkipped`. Chart `imageWarm.maxBytes`. `ARCHITECTURE.md` sections 3, 6 and 8, `api.md`, the quickstart | kind e2e: after a drop, a mount in the listing namespace gives `ImageWarmed` with the profile's bytes, a mount in another namespace starts no image reader, and the weights reader starts while an image reader waits for a missing image. GPU: arms j, m and m0 in `baseline.md` |

IW1 follows IW0. IW2 needs IW1. IW3 needs IW2, and IW4 needs IW3. IW2 is worth its 126 to 141 s on a new node (inferred) whatever check 4 says. Of IW0's results it needs only check 9. IW4 changes what happens at every mount of an opted-in cache, so it waits for operator review, as PR8 did.

## Not in this design

- **Weights in RAM before the mount, `warm: Keep`.** The full 28 s on the playground's disk needs it. It holds a model's size of page cache on every idle node, which is the reason [0001](0001-warm-the-start-path.md) deferred it.
- **The start set kept in RAM between starts.** The agent has no way to see whether an image's pages are resident without a pod.
- **Profiles on other nodes.** A new node records its own after its first start. Sending a profile between nodes needs a place to keep one, and it is the next step if IW0 check 6 shows that a new node starts cold.
- **Learning images from pods or workload templates,** and a webhook hint that names a pod's image.
- **Images pinned by tag.**
- **Registries that need a pull secret from the tenant's namespace.** It needs the secret copied where every agent can read it, which is the tradeoff [0002](0002-origin-direct-by-default.md) records for tokens.
- **The host's NVIDIA libraries,** and any file outside the image that a start reads.
- **Other snapshotters and CRI-O.** Lazy-pulling snapshotters change what "present" means.
- **Counting image bytes in placement, and removing images.**
- **A reader that is already running at mount.** It would save the 2 to 3 s a reader pod takes to start, and needs a long-lived pod with the layers mounted.
- **Replacing or merging a profile.**

## Unconfirmed

IW0 has settled these ([What IW0 settled](#what-iw0-settled)):

- **The start set's size, and how much of it is the image.** Nothing in the repo measures it. The cap's default and arm m's allowance depend on it.
- **That the start set, 15.24 GB of weights and the engine fit in 32 GB.** `newnode` suggests that import pages were evicted.
- **That a reader which starts after the engine still wins.** This is arm m by hand.
- **Where the playground keeps the image, and that device's rate.**
- **Whether a fresh pull leaves the start set resident.** One confounded run says partly.
- **Why the weights reader started late in `untainted`.**
- **That `image` volumes work on the playground's k3s as they do on kind.** The README names Kubernetes 1.37. The repo does not record the playground's version or its containerd's.
- **That the fetch and the pull do not slow each other much.**

IW0 does not settle:

- **Other engines, images and node classes.** One image on one A10G node.
- **A node whose containerd and store share one device,** as the EKS setup in [ARCHITECTURE.md](../ARCHITECTURE.md) section 9 would. The estimate for it is in the table above.
- **Whether the kubelet's image garbage collection counts an image that only a volume uses.**
- **The CEL behaviour on an API server without the `image` field.** IW2 checks it.

## Decisions for the owner

Accepted by the owner on 21 Dec 2026 as this record proposes them. IW0 then answered items 5 and 6: `warm: Keep` is not next, and IW3 and IW4 are not built.

1. **A record as UID 0.** `mincore` needs it. The pod has no capability, runs the agent image, and mounts one image read-only and one profile directory. Without it there is no profile, and only the pull (IW2) is left.
2. **The Kubernetes floor for this feature.** `image` volumes are on by default from Kubernetes 1.35 and need containerd 2.1 or later. The chart's floor stays 1.30 with the feature off. The alternative for older clusters is design 3 with the agent's binary copied into the tenant's image, which widens the reader policy to any image.
3. **A field or the pods.** This record chooses `ModelCache.spec.images`. The user keeps it in step with the workload by hand.
4. **The taint waits for the image.** It changes when a new node takes pods, for caches that list an image.
5. **Whether `warm: Keep` is next.** Without it the playground is expected at about 90 s cold, not 77 s (both inferred). IW0 checks 3 to 5 give the measured numbers to decide on.
6. **Whether IW3 and IW4 are built if check 4 misses arm m's mark.** This record says no, and keeps IW2.
7. **The operator switch is off by default,** as `compileCache.enabled` is.

## Sources

This repository:

- `hack/baseline/run.sh` for how arm g ran, and `hack/baseline/results/{f,g,j}-*.json`, `{f-2,g-1,g-2,g-3,j-1}.log` and `j-1.warm.log` for the phase medians and the timelines.
- `hack/baseline/results/twonode-untainted` and `twonode-newnode` for the new node's phases.
- `internal/agent/warm/warm.go`, `internal/store/resident.go` and `charts/modelwarm/templates/node-namespace.yaml` for the weights reader, `mincore`, and the reader policy.

Kubernetes and containerd:

- [Kubernetes v1.33: Image Volumes graduate to beta](https://kubernetes.io/blog/2025/04/29/kubernetes-v1-33-image-volume-beta/): the volume source, read-only, and containerd's support from 2.1.
- [Feature gates](https://kubernetes.io/docs/reference/command-line-tools-reference/feature-gates/): `ImageVolume` is alpha in 1.31, beta and off in 1.33, and on by default from 1.35. A secondary source reports it stable in 1.36.
- [Kubernetes 1.31: Read Only Volumes Based On OCI Artifacts](https://kubernetes.io/blog/2024/08/16/kubernetes-1-31-image-volume-source/): the volume is mounted read-only and `noexec`. The kind probe found no `noexec`.
- [KEP-4639: OCI images as VolumeSource](https://www.kubernetes.dev/resources/keps/4639/).
- [containerd 2.1.0](https://github.com/containerd/containerd/releases/tag/v2.1.0): "Add OCI/Image Volume Source support".
- [KEP-3673: Kubelet limit of parallel image pulls](https://kep.k8s.io/3673): `serializeImagePulls` and `maxParallelImagePulls`.

Linux:

- `can_do_mincore` in `mm/mincore.c`, added in Linux 5.2: who gets the true answer.
- [Overlay filesystem](https://docs.kernel.org/filesystems/overlayfs.html) in the kernel documentation.
- [OverlayFS storage driver](https://docs.docker.com/engine/storage/drivers/overlayfs-driver/) in the Docker documentation: containers that share a layer share the page cache of its files.
