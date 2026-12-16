# Phase 0 baseline: where vLLM cold-start time goes

Measured on 14 Dec 2026 (arms a–h), 15 Dec 2026 (arms i and i0, ModelWarm itself) and 16 Dec 2026 (arms j and b2), using `hack/baseline/run.sh` and `mwctl coldstart`. Rerun with `hack/baseline/run.sh <arm> 5`, then summarize with `hack/baseline/summarize.py`.

## Setup

- **Node:** one `g5.2xlarge` (NVIDIA A10G 24 GB, 8 vCPU, 32 GB RAM, 450 GB instance-store NVMe) in the `ruslan-playground-vms` k3s cluster. No L4 (g6) capacity was available in us-east-1 that day.
- **Engine:** `vllm/vllm-openai:v0.35.0`, with the image already on the node.
- **Model:** `Qwen/Qwen2.5-7B-Instruct`, bf16, 15.2 GB in 4 safetensors shards. Run with `--max-model-len 8192` and `--gpu-memory-utilization 0.90`.
- **Before every run:** the node's page cache is dropped, so files come from storage and not RAM. Arm e is the exception, because it measures warm RAM on purpose.
- **Measurement:** from pod creation to the Ready condition, with a 1 s readiness probe.

## Results

| Arm | Where the weights come from | Runs | Total, median (min–max) | Weight download | Weight load | Everything else |
|---|---|---|---|---|---|---|
| a | Hugging Face, downloaded at start | 5 | **202 s** (201–204) | 97.1 s | 1.8 s* | 103 s |
| b | In-region S3, `--load-format runai_streamer` | 5 | **120 s** (119–127) | — | 14.3 s | 106 s |
| c | Local NVMe copy, default loader | 5 | **147 s** (147–148) | — | 45.3 s | 102 s |
| d | Local NVMe copy, `runai_streamer` | 5 | **148 s** (148–150) | — | 45.3 s | 103 s |
| e | Local NVMe copy, already in page cache | 3 | **104 s** (103–104) | — | 1.7 s | 102 s |
| f | Arm b, with the torch.compile cache kept between starts | 3 | **104 s** (103–104) | — | 14.4 s | 89 s |
| g | Arm f, with the container image's files already in RAM | 3 | **76 s** (75–76) | — | 14.7 s | 61 s |
| h | Arm c, plus a warmer pod reading the shards into RAM from pod creation | 3 | **104 s** (104–105) | — | 1.9 s | 102 s |
| i | ModelWarm CSI volume, `warm: OnMount`: the agent's reader pod warms it on mount | 3 | **104 s** (104–104) | — | 1.8 s | 102 s |
| i0 | Arm i with `warm: None` | 3 | **147 s** (147–148) | — | 45.3 s | 102 s |
| j | Arm i as a user writes it: only the annotation `modelwarm.io/cache` | 5 | **104 s** (104–105) | — | 1.7 s | 102 s |
| b2 | Arm b again, right after arm j (`run.sh b 3`, results renamed) | 3 | **119 s** (118–119) | — | 14.3 s | 105 s |

\* In arm a the download leaves the files in page cache, so loading them reads from RAM.

"Everything else" is about the same in every arm, around 102–106 s:

| Phase | Median | What it is |
|---|---|---|
| runtime-import | 24.7 s | From container start to vLLM's first log line. Python imports torch and vLLM from the image on cold disk. |
| compile | 22.3 s | torch.compile plus the first profiling run. The compile cache sits inside the container and is lost on every start. |
| engine-init | 23.5 s | Model setup, KV-cache sizing, and CUDA graph capture. |
| engine-other | 28.3 s | Time the logs do not break down. Mostly the API server resolving config and tokenizer before the engine starts, plus process startup. |
| pod-setup + ready-wait | about 3.5 s | Kubernetes: sandbox, mounts, and the readiness probe. |

Runs repeat within about 1–3 s (spread above), so differences of 10 s or more between arms are real.

## ModelWarm warm-on-mount (arms i and i0)

Arms i and i0 run the same vLLM pod as arm c, with three differences: it runs in namespace `mw-bench`, `HF_HUB_OFFLINE=1` is set, and the model comes from a ModelWarm CSI volume (`csi: {driver: modelwarm.io, readOnly: true, volumeAttributes: {revision: hf-c30245698e321974}}`, mounted at `/models`) instead of a hostPath. ModelWarm was installed with its chart from the PR7b tree. A `ModelCache` for `Qwen/Qwen2.5-7B-Instruct` (include `*.json`, `*.safetensors`, `*.txt`; 11 files, 15.24 GB) was placed on the GPU node. The mirror Job copied it from Hugging Face in 317 s (48 MB/s), on the server node. The agent then fetched it from the mirror into `/mnt/nvme/modelwarm` in 131 s. `run.sh` sets the cache's `warm` before the runs and waits until placement has copied it into the node's `NodeCache`. The page cache is dropped before every run, as for arms c and h. Each run also saves the agent's warm log lines as `results/<arm>-<run>.warm.log`.

**Arm i meets the PR7b pass mark** (total ≤ 104 s, weight load ≤ 2 s), and matches arm h in every phase. The timeline of each run explains why:

| Run | Reader started after publish | Reader read 15.24 GB in | Reader finished after publish | vLLM's first shard read after publish | Margin |
|---|---|---|---|---|---|
| i-1 | 0.36 s | 45.0 s | 48.4 s | 57.0 s | 8.6 s |
| i-2 | 0.23 s | 45.0 s | 47.5 s | 58.0 s | 10.5 s |
| i-3 | 0.22 s | 45.0 s | 47.7 s | 57.8 s | 10.1 s |

- `NodePublishVolume` runs about 1 s after the pod is created, and the agent creates the reader pod 0.2–0.4 s later.
- The reader reads at 339 MB/s, the disk's cap (`fio` 345 MB/s, the agent's probe 325 MB/s). It cannot go faster on this disk.
- vLLM reads its first shard about 57 s after the mount, after imports (24.5 s) and config and tokenizer resolution. So the reader finishes about 10 s before it, and every shard comes from RAM: 15.24 GB in 1.8 s.
- The margin is thin. A model about 3.4 GB larger, or a disk 20% slower, would miss it, and the engine would wait on the reader's last shard instead. Reading in name order, which is the order vLLM loads shards in, means a late warm still leaves the earlier shards in RAM.

**Arm i0 equals arm c** (147 s, weight load 45.3 s): the agent logged `warm skipped reason="warm is None"` on every mount and started no reader. The CSI bind mount itself adds nothing measurable to the read path.

Checked live on the same node (not timed runs):

- Three pods mounting the revision at once started one reader. The other two publishes logged `warm skipped reason="a reader runs"`.
- `NodeCache.status.revisions[].residentBytes` read 10.16 GB during a warm (the 30 s refresh) and 15.24 GB 3 s after the reader finished. A pod mounting the revision after that logged `warm skipped reason=resident`.
- Every reader was deleted after it finished, and the agent recorded a `Warmed` Event on the NodeCache: `Read 15.24 GB of revision hf-c30245698e321974 into the page cache in 45.0s, 46s after the mount; 15.24 GB of 15.24 GB resident`.

## The annotation alone (arm j)

Arm j is the pod a user would write. Compared with arm i, its manifest has no model volume or mount, no offline variable and no node selector, only `modelwarm.io/cache: qwen` and the argument `$(MODELWARM_MODEL_PATH)`. The webhook adds the rest. ModelWarm ran from `main` at `7f39c07` in its default mode, without a bucket: the node fetched the 15.24 GB straight from Hugging Face in 143 s (106 MB/s).

**It meets both halves of the MVP pass mark, with nothing to spare.** The median is 104 s (the mark is 104 s or less), with 104, 104, 104, 105 and 105 s. It is 15 s faster than S3 streaming measured the same day, and 16 s faster than arm b on 14 Dec (the mark is 15 s). Kubernetes timestamps have a resolution of one second, so read "15 s" as 14 to 16: by the timestamps in vLLM's own logs, the difference is 14.7 s. The arms did not alternate: the 3 runs of b2 followed the 5 of arm j. Weight loading, the part ModelWarm controls, went from 14.3 s to 1.7 s; nearly all of what is left is imports, compile and engine start.

Checked live on the same node, not a timed run: a pod created while the node was still downloading waited in `ContainerCreating` and started when the download finished.

## Why the local disk lost to S3

- **The NVMe is slow on this instance.** A direct check with `dd` and the page cache dropped read the NVMe at **354 MB/s**. `fio` with direct I/O and a 32-deep queue confirms it as a device cap: 345 MB/s with 1 job, 328 MB/s with 4. Reading 4 files in parallel gave about the same (0.33 GB/s). Arms c and d hit exactly that limit: 15.2 GB / 45.3 s = 336 MB/s. The loader makes no difference, since arm d loads at the same speed as arm c.
- **The network to S3 is faster.** In-region S3 reached about **1.1–1.25 GB/s** (15.2 GB in about 12–14 s), close to the 10 Gbps link of a g5.2xlarge.
- **RAM is fastest by far.** With the files already in page cache, vLLM loaded 15.2 GB in **1.7 s** (arm e).

## Premise gate

The Phase 0 rule was: "if (b) is within 20% of (c), node-local prefetch is not the wedge." Here, arm b (S3 streaming) is **27 s faster** than arm c (local disk). So the gate is tripped for the plan's original idea, copying files onto node disk.

The data supports a narrower version of the premise:

1. **A disk copy alone is not enough.** It beats a Hugging Face download by 55 s, but it loses to in-region S3 streaming on this hardware. Whether local disk wins depends on the instance's disk bandwidth compared with its network bandwidth. That ratio has to be measured per instance type, not assumed.
2. **A copy kept warm in RAM wins.** Arm e is 16 s faster than S3, 43 s faster than local disk, and 98 s faster than Hugging Face. ModelWarm could control this: prefetch to local disk, then read the files into page cache shortly before or while the pod is scheduled. RAM is limited (32 GB here against a 15 GB model), so this needs placement and eviction decisions. That is the kind of coordination ModelWarm is meant to do.
3. **Weights are no longer the biggest cost once they're warm.** In arm e, 102 of 104 s are runtime import, compile, and engine init. Caching the compile output (Phase 4) and warming the image files (runtime import) are the next largest wins, about 47 s combined.

## Decision

Settled by arms f, g, and h in [decisions/0001](decisions/0001-warm-the-start-path.md). In short, warm the whole start path (weights, compile cache, image files) on the node, filled from a regional mirror.

## Proposed plan changes (superseded by decision 0001)

- Add **page-cache warming** to the agent in the MVP. After a revision is Ready on disk, the agent optionally reads it into RAM when a pod for it is about to start. It also reports per-node disk and network bandwidth, measured once at startup.
- Move **compile-cache capture and reuse** earlier, from Phase 4 to straight after the MVP. At 22 s per start, it now looks like the next biggest win.
- Track **runtime-import** (image files on cold disk) as a measured phase. A small experiment (warming the image layers' files) can show whether it is worth a feature.
- Rerun this baseline on g6 (L4) when capacity is available. g6 instance storage may compare differently with its network. The conclusion above holds for g5.2xlarge only.

## Not measured yet

- **g6 / L4.** No capacity on the day.
- **Larger models (30B+).** At larger sizes download time grows, while compile and init stay roughly fixed.
- **Image pull.** The vLLM image (9.3 GiB) pulled from Docker Hub in **301 s** on a fresh node. That is more than any phase above. It happens once per node, but it matters for autoscaling.
- **Hugging Face with a token.** All runs here were unauthenticated.
