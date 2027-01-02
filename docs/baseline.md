# Phase 0 baseline: where vLLM cold-start time goes

Measured on 14 Dec 2026 (arms a–h), 15 Dec 2026 (arms i and i0, ModelWarm itself), 16 Dec 2026 (arms j and b2), 20 Dec 2026 (arms j3 and b3, the compile cache probe and the two-node test) and 22 Dec 2026 (arms j4, k0 and k, and the image warming probe). 7B and 14B on a faster node were measured on 30 Dec 2026. The runs use the scripts in `hack/baseline` and `mwctl coldstart`. Rerun the first arms with `hack/baseline/run.sh <arm> 5`, then summarize with `hack/baseline/summarize.py`.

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
| j3 | Arm j again on 20 Dec, ModelWarm from `main` at `d22d962` (`SAVE_AS=j3 run.sh j 5`) | 5 | **105 s** (105–106) | — | 1.7 s | 103 s |
| b3 | Arm b again, right after arm j3 (`SAVE_AS=b3 run.sh b 3`) | 3 | **120 s** (119–120) | — | 14.3 s | 106 s |
| j4 | Arm j on 22 Dec, the image named by digest, alternated with k0 and k | 5 | **105 s** (104–141) | — | 1.8 s | 103 s |
| k0 | Arm j4 with `compileCache: Capture` and no tree on the node | 5 | **106 s** (105–107) | — | 1.8 s | 104 s |
| k | Arm k0 again, started from its tree | 5 | **90 s** (89–92) | — | 1.8 s | 88 s |

\* In arm a the download leaves the files in page cache, so loading them reads from RAM.

"Everything else" is about the same in every arm, around 102–106 s:

| Phase | Median | What it is |
|---|---|---|
| runtime-import | 24.7 s | From container start to vLLM's first log line. Python imports torch and vLLM from the image on cold disk. |
| compile | 22.3 s | torch.compile plus the first profiling run. The compile cache sits inside the container and is lost on every start. |
| engine-init | 23.5 s | Model setup, KV-cache sizing, and CUDA graph capture. |
| engine-other | 28.3 s | Time that vLLM reports no duration for. [Where it goes](#where-engine-other-goes-31-dec): mostly two more Python processes that import vLLM again. |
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

## Arms j and b again (20 Dec)

Arm j3 is arm j on gpu1 with ModelWarm from `main` at `d22d962`, and arm b3 is arm b right after it, in PR10's order: 5 runs of j3, then 3 of b3, not alternated, so that the two days compare. The page cache was dropped before every run, and in every j3 run the agent's reader read the 15.24 GB in 45.0 s before vLLM asked for it.

**Nothing measurable changed since 16 Dec, and there is still no margin.** Arm j3's median is 105 s (105–106 s), and arm b3's is 120 s (119–120 s). Against PR10's mark, 105 s misses 104 s or less by 1 s, and the lead of 15 s meets 15 s or more with nothing to spare.

- **The second is not in vLLM.** From container start to vLLM's last engine marker, by vLLM's own timestamps, arm j3 took 100.70 s (median, 100.59–101.22 s) and arm j 100.85 s (100.64–101.44 s). Every phase is within 0.2 s of 16 Dec.
- **It is in the two Kubernetes ends.** Pod creation and the Ready condition have timestamps truncated to the second. The readiness probe, every 1 s, passed 0.59 s (median, 0.03–0.96 s) after vLLM logged `Application startup complete.`, against 0.33 s (0.18–0.60 s) on 16 Dec. `summarize.py` prints this probe lag per arm. A difference of 1 s is the resolution of the measurement, so arm j sits on the mark and falls on either side of it by chance.
- **By vLLM's timestamps the lead over arm b is 14.6 s** (115.29 s against 100.70 s), and 14.0 s on 16 Dec by the same measure. 12.6 s of it is the weight load. The rest is the streamer's own setup, in `engine-other`.
- **What limits arm j is vLLM's own start.** ModelWarm's part, the weight load, is 1.7 s: 15.24 GB from page cache. The other 103 s are imports (24.7 s), compile (22.2 s), engine init (23.4 s) and the rest of vLLM's start (28.7 s). No placement of weights shortens them. A margin needs the next parts of the start path. The compile cache took 15 s off this start in CC0 (105 s to 90 s, one run each).

## Compile cache probe (CC0, 20 Dec)

The ten checks that [decision 0003](decisions/0003-compile-cache.md) asks for before any compile cache code. They ran on gpu1 with ModelWarm from `main` at `d22d962`, through `hack/baseline/cc0.sh` (check 9 through `hack/baseline/twonode.sh`). Every engine pod is arm j's pod with the cache root as 0003 designs it: one volume at `/var/cache/modelwarm`, `VLLM_CACHE_ROOT=/var/cache/modelwarm/vllm` and `TRITON_CACHE_DIR=/var/cache/modelwarm/triton`. The volume is a hostPath on the NVMe unless a row says otherwise. Arm f streamed the weights from S3. These pods take them from ModelWarm, because that is where the feature runs. The model path is therefore `/models/<cache>`. The page cache was dropped before each start. A capture is what the agent would do at `ContainersReady`: copy `vllm/torch_compile_cache` and `triton`, hash every file, and sync each file and directory once (`cc0node.py capture`). A kept start gets an unsynced copy of a capture with open modes, as the agent's publish would give it. Logs, traces, inventories and diffs are in `hack/baseline/results/cc0/`.

| Run | Model | Cache root | Total | vLLM `init engine` (compilation) | Trace (Dynamo) |
|---|---|---|---|---|---|
| `cc0-qwen-cold` | Qwen2.5-7B-Instruct | empty | 105 s | 42.74 s (22.12 s) | 13.24 s |
| `cc0-qwen-kept` | Qwen2.5-7B-Instruct | copy of that capture | 90 s | 27.52 s (14.49 s) | 13.31 s |
| `cc0-qwen-nonroot` | Qwen2.5-7B-Instruct | the same, as uid 1000 in a PSA `restricted` namespace | 93 s (2 s of it the init container) | 27.55 s (14.52 s) | 13.35 s |
| `cc0-qwen-implvllm` | Qwen2.5-7B-Instruct, `--model-impl=vllm` | empty | 105 s | 42.88 s (22.21 s) | 13.24 s |
| `cc0-qwen3-cold` | Qwen3-8B | empty | 108 s | 46.53 s (20.97 s) | 5.72 s |
| `cc0-qwen3-kept`, `-kept2` | Qwen3-8B | copy of that capture | 79 s, 79 s | 17.90 s, 17.92 s (0.24 s) | none, loaded |
| `cc0-qwen-readonly` | Qwen2.5-7B-Instruct at `/models/other` | read-only copy of the Qwen2.5 capture | failed after 82 s | | |
| `cc0-qwen-small` | Qwen2.5-7B-Instruct | an 8 MiB tmpfs | failed after 87 s | | |

One run per row, two for the kept Qwen3 start, which repeated to 0.02 s. The totals of cold and kept starts are as close to arm j and arm f as the baseline's own spread: 105 s against arm j's 104 s, and 15 s saved against arm f's 16 s.

**(1) The tree is 14 MiB for Qwen2.5 and 30 MiB for Qwen3, in about 430 files.** Kinds are directories and regular files only.

| Model | Files | Bytes | Of which |
|---|---|---|---|
| Qwen2.5-7B-Instruct (Transformers backend, no ahead-of-time file) | 429 | 14.0 MiB | `triton/`: 393 files, 9.1 MiB, 49 kernels of 8 files each and one launcher `.so`. `torch_compile_cache/<hash>/rank_0_0/`: `backbone/` 2 files (`computation_graph.py`, `cache_key_factors.json`), `inductor_cache/` 33 files, 4.3 MiB (14 kernel `.py`, 10 `.best_config`, 3 `.kernel_perf`, 3 `fxgraph` and 3 `aotautograd` entries). `vllm/modelinfos/`: 1 file of 1 KB. |
| Qwen3-8B (vLLM's own class, ahead-of-time path) | 420 | 29.5 MiB | `triton/`: 393 files, 13.9 MiB. `torch_compile_cache/<hash>/rank_0_0/backbone/`: the same 2 files, and no `inductor_cache`. `torch_compile_cache/torch_aot_compile/<64 hex>/`: `rank_0_0/model`, 9.4 MiB, and `inductor_cache/` with 23 files, 5.6 MiB. `vllm/modelinfos/`: 1 file. |

- **No `vllm_compile_cache.py` and no `transformed_code.py` on either path,** and no `locks/` directory after a cold start.
- **`vllm/modelinfos/` is outside the two captured subtrees.** It caches the model class's inspection, 1 KB. Every start here wrote it, because no kept tree held it. The agent captures it [since 31 Dec](#where-engine-other-goes-31-dec).
- **The engine also writes outside its volumes.** In the image filesystem, each start wrote `/root/.config/vllm/usage_stats.json`, `/tmp/vllm_dist_<id>`, CUDA's `/root/.nv/ComputeCache/.metadata` (8 bytes, no kernels) and an empty `/root/.cache/flashinfer/0.7.6.post1/86/flashinfer_jit.log`. None is compiled code. FlashInfer's directory is under `HOME`, not under `VLLM_CACHE_ROOT`.
- **Moving the cache root does not change vLLM's hash.** `cc0-qwen-cold` hashed to `4b32bde3a8`, arm j's hash, though arm j kept its caches at other paths.

**(2) A start on a kept tree writes nothing in the two captured subtrees.** Diffs of the whole root before the start and at Ready:

- Qwen2.5, as root and as uid 1000: one new file, `vllm/modelinfos/<class>.json`, outside the subtrees. No lock file, and no other new or changed file.
- Qwen3: the same file and the empty directory `vllm/dummy_cache`, as the source predicts.

**(3) A request adds nothing.** One completion request of 16 tokens changed no file under the root, on the cold and on the kept pod of both models. vLLM compiles its sampler kernels before Ready. The Triton cache's modification times show 21 Inductor kernels during the compile, then 25 of vLLM's own kernels (sampling, penalties, input preparation) between the profiling run and the CUDA graph capture, then `_topk_topp_kernel` and `_gumbel_sample_kernel` in the warm-up after the capture.

**What the 7.5 s outside the compile phase is.** It is those 27 kernels of vLLM's own, compiled by Triton on first use, attributed by the modification times above:

| Stretch of the start (Qwen2.5) | Cold | Kept | Saved | Triton kernels compiled in it, cold |
|---|---|---|---|---|
| End of the compile and profiling run to the end of CUDA graph capture | 13.47 s | 10.60 s | 2.9 s | 25 of vLLM's own, from 00:09:36.6 to 00:09:40.6 |
| From there to the end of engine init, the warm-up | 7.02 s | 2.29 s | 4.7 s | 2, the last at 00:09:54.1 |

The kept tree holds them, because Triton writes them into `TRITON_CACHE_DIR`. The time per kernel is inferred from the gaps, not timed.

**(4) The ahead-of-time path skips the trace, and saves 29 s a start on Qwen3-8B.** The kept starts log `Directly load AOT compilation from path .../torch_aot_compile/<64 hex>/rank_0_0/model`, have no Dynamo line, and spend 0.24 s in compilation instead of 20.97 s. The start goes from 108 s to 79 s, where Qwen2.5 goes from 105 s to 90 s and still traces for 13.3 s. `--model-impl=vllm` does not put Qwen2.5 on that path. vLLM resolves `Qwen2ForCausalLM`, still writes the Transformers backend's model info, traces for the same 13.24 s and writes no ahead-of-time file. The flag only changes vLLM's hash, to `605f6d5b0f`. The same run set `TORCHINDUCTOR_CACHE_DIR` in the pod. vLLM overwrote it: the directory it named was created and stayed empty, and every Inductor file went to `rank_0_0/inductor_cache`.

**(5) The engine accepts a tree it does not own.** `cc0-qwen-nonroot` ran as uid 1000 with `runAsNonRoot`, no capabilities and `RuntimeDefault` seccomp, in a namespace that enforces PSA `restricted`, with `HOME=/tmp`. PSA `restricted` forbids a hostPath, so its root was an `emptyDir` that a root process on the node filled while an init container waited, as the agent would fill the pod's volume: files owned by root, directories `0777`, files `0666`. It hit: the graph compiled in 0.32 s and `init engine` took 27.55 s, as the kept start as root did.

**(6) The capture takes 0.2 s.** `cc0.sh copytime` copied the Qwen2.5 tree (428 files, 14.0 MiB) with a sha256 of each file, from the pod's root on NVMe to NVMe, 5 times per mode, alternating:

| Sync | Median of 5 | Range |
|---|---|---|
| None | 0.059 s | 0.058–0.059 s |
| One `syncfs` of the destination | 0.071 s | 0.070–0.073 s |
| One `fsync` per file and per directory, as designed | 0.180 s | 0.171–0.183 s |
| The same, after the page cache was dropped | 0.254 s | one run |

The Qwen3 capture took 0.201 s for 419 files and 29.5 MiB. The sync per file is bound by the NVMe's flush latency, about 0.24 ms for each of the 510 syncs. `syncfs` is cheaper here, but it flushes the whole filesystem, so a capture during a model fetch would wait on the fetch's dirty pages. The same copy into an `emptyDir` on the root EBS with one `syncfs` took 1.02 s.

**(7) A read-only root fails a start whose hash it does not hold.** `cc0-qwen-readonly` mounted a copy of the Qwen2.5 capture read-only, with the model at `/models/other`, so the hash was `9b2a544b8f`. vLLM logged `Error saving model info cache` (`EROFS` on `modelinfos`) and went on, then failed at `os.makedirs` of `.../torch_compile_cache/9b2a544b8f` with `[Errno 30] Read-only file system`. The engine did not start and the pod ended `Failed` after 82 s.

**(8) A full volume fails the start.** `cc0-qwen-small` had an 8 MiB tmpfs as its root. The graph compiled (7.89 s), then vLLM raised `[Errno 28] No space left on device` from `vllm/compilation/backends.py` line 1239, the engine failed, and the container exited 1, 87 s after it started. vLLM does not fall back to running without the cache.

**(9) Two replicas of one Deployment share the hash.** See [the two-node test](#two-gpu-nodes-20-dec).

**(10) The agent container reads both files.** An ephemeral container in the agent pod on gpu1 read them through the agent process's root (`cc0.sh nvidia`). The agent is privileged, requests no GPU, and has no `NVIDIA_VISIBLE_DEVICES`. `/proc/driver/nvidia/version` reads `NVRM version: NVIDIA UNIX Open Kernel Module for x86_64 620.70.10`, so the major version is 620. `/proc/driver/nvidia/gpus/0000:00:1e.0/information` reads `Model: NVIDIA A10G`.

**Triton's default directory in the image is `/root/.triton/cache`.** Triton 3.8.0 in `vllm/vllm-openai:v0.35.0` gives `knobs.cache.dir` that value with `TRITON_CACHE_DIR` unset.

## Two GPU nodes (20 Dec)

Phase 1's two-node test ([PLAN.md](PLAN.md), PR6), on two g5.2xlarge nodes. gpu1 held ModelCache `mw-bench/qwen`, Ready. gpu2 was a new spot node with an empty NVMe and, for the first run, no vLLM image. A Deployment of 2 replicas asked for the model with the annotation alone, as arm j does. Each replica takes a whole GPU, so one fits on each node. ModelWarm ran from `main` at `d22d962`. Rerun with `hack/baseline/twonode.sh newnode` or `untainted`. The timelines, traces and logs are in `hack/baseline/results/twonode-*`.

**A new node joins tainted, warms, and loses the taint when it is Ready (`newnode`).** One patch gave gpu2 the label that the cache selects and the taint `modelwarm.io/warming:NoSchedule`, as a node that Karpenter's `startupTaints` creates arrives with both.

| Time | What happened |
|---|---|
| 00:39:35 | gpu2 labelled and tainted. The Deployment created |
| 00:39:41 | gpu2 `Fetching`, taint kept. The second replica `Pending`: `0/3 nodes are available: 1 Insufficient nvidia.com/gpu, 1 node(s) didn't match Pod's node affinity/selector, 1 node(s) had untolerated taint(s)` |
| 00:41:21 | The first replica Ready on gpu1, 105 s after creation |
| 00:41:56 | gpu2's fetch complete: 15.24 GB from Hugging Face in 140.9 s |
| 00:41:57 | The controller removed the taint. The ready label was on gpu2 by the next poll, 1 s later |
| 00:41:58 | The second replica scheduled on gpu2. The mount started the warm reader |
| 00:42:45 | The reader finished, 44.1 s of reading |
| 00:43:37 | The second replica Ready, 241 s after creation and 99 s after it was scheduled, weight load 1.72 s |

The ready label ended on both GPU nodes and not on the server. Both replicas hashed to `4b32bde3a8`, and their `cache_key_factors.json` files were equal, which settles CC0 check (9).

**A taint that comes before the cache's selector is removed at once (`untainted`).** The first run tainted gpu2 a second before the cache's selector matched it. The controller removed the taint in that second, as it does for a node that no cache targets. The second replica was scheduled on gpu2 while gpu2 downloaded, and its start shows what a cold node costs:

| Replica | Node | Total | Wait | Image pull | Weight load | The rest |
|---|---|---|---|---|---|---|
| first, both runs | gpu1, warm | 105 s | none | present | 1.7 s | 103 s |
| second, `newnode` | gpu2, new, image present | 241 s | 141 s `Pending` while gpu2 fetched | present | 1.7 s | 98 s |
| second, `untainted` | gpu2, new, no image | 548 s | 126 s in `ContainerCreating` for the fetch | 251 s | 44.6 s | 127 s |

- **The mount waited for the fetch.** The agent's `NodePublishVolume` held the request for 120 s, the kubelet's deadline, and failed with `DeadlineExceeded`. The retry succeeded when the fetch completed at 127.6 s.
- **The image pull came after the mount.** The kubelet mounts volumes before it pulls images, so the fetch and the 9.3 GiB pull ran one after the other.
- **The warm came too late.** The reader pod was created at the mount, at 00:31:26, but its container started at 00:35:59, one second after the engine's image pull ended. vLLM then read the weights from disk while the reader did. The cause of the wait is not established. The reader's image was on the node, so it was not a pull. The kubelet or containerd serializing behind the large pull is the likely cause (inferred).

## The compile cache as built (arms j4, k0 and k, 22 Dec)

ModelWarm from `main` at `a17457d` with `compileCache.enabled`, on gpu1. `hack/baseline/compile-arms.sh run` alternated the three arms for 5 rounds, with the page cache dropped before every run. All three pods name the engine image by digest. Arm j4 is arm j. Arm k0 is the same pod in a cache with `compileCache: Capture` and no tree on the node. Arm k is k0's pod again, started from k0's tree.

| Arm | Created to `ContainersReady`, median (min–max) | Created to Ready | Compile | Result on the pod |
|---|---|---|---|---|
| j4 | 105 s (104–141) | 105 s (104–141) | 22.2 s | none |
| k0 | 106 s (105–106) | 106 s (105–107) | 22.3 s | `captured` in 5 of 5 |
| k | 90 s (89–91) | **90 s** (89–92) | 14.4 s | `hit` in 5 of 5 |

**Every pass mark of [0003](decisions/0003-compile-cache.md#measurement) is met.** Arm k is at 90 s against 91 s or less, and 15 s better than arm j4 against 13 s or more. The first start, which is captured, costs at most 1 s more.

- **The gate costs at most 1 s.** Ready came at most 1 s after `ContainersReady` in every k0 and k run. The marks are 2 s and 1 s, and the timestamps have a resolution of one second.
- **The mount is not measurable in the total.** Over 20 pods each, the p99 of the volume's mount is 0.071 s with arm k's tree copied into it and 0.010 s empty. The mark is 1 s.
- **Run j4-3 (141 s) is not a normal arm j start.** The session's connection dropped during the first attempt at this run. The repeat dropped the page cache while the first attempt's reader was still reading, so the agent did not start another one, and the weight load took 37.5 s. It is kept, and the median does not depend on it.

## Image warming probe (IW0, 22 Dec)

The ten checks of [0004](decisions/0004-image-warming.md#prs-in-landing-order), run with `hack/baseline/iw0.sh`. Raw output is in `results/iw0/<check>/`. gpu1 did checks 1 to 5, 9 and 10, and gpu2 the rest.

| Check | Result |
|---|---|
| 9. The engine image as an `image` volume | Works on k3s v1.37.3 with containerd 2.3.7. It is a read-only overlay, not `noexec`. A read through it is resident for a container of the image, and the reverse. `mincore` tells UID 65532 that every page is resident, and UID 0 the true count. 3 of 189,356 files are not root's. A walk takes 26 s from a cold cache |
| 1. Where the image is | On the root EBS volume (gp3), not on the instance NVMe. `fio` reads it at 132 MB/s. 39 layers, 25.8 GB on disk |
| 2. The start set | 1.90 GiB in 13,909 files, 7.9% of the image. The largest parts are `nvidia` 611 MB, `triton` 521 MB and `torch` 256 MB. Another 69 MiB is resident in the host's NVIDIA libraries |
| 3. The floor | 76 s for a second start with no drop between, against 105 s. `runtime-import` is 9.7 s against 25.4 s. The weights stay wholly resident, and 26 GiB is available at Ready |
| 4. Arm m by hand, weights in RAM first | **89 s** (88, 89, 89). **Misses the mark**: 85 s or less, and at least 20 s better than arm j4's 105 s |
| 5. Arm m0 by hand, everything cold | **89 s** (89, 90, 89). Meets its mark, at least 10 s better than arm j4 |
| 10. The profile's size | 1.39 MB, or 127 KB with gzip |
| 6. After a fresh pull on gpu2 | 95.3% of the start set is resident, at once and after 10 minutes |
| 7. The fetch and the pull together | The fetch took 136 s alone and 131 s with the pull, and the pull 264 s alone and 260 s with the fetch. Neither slows the other |
| 8. Why the weights reader started late in `untainted` | The kubelet mounts volumes before it pulls the image. The mount waits for the fetch, so the pull starts only after it. The kubelet's pulls are not serialized |

- **Arm m is limited by the image's disk.** The image reader needed 16.2 s for the start set, about 126 MB/s, which is the volume's rate. The engine imports during that time, so `runtime-import` fell only to 20.4 s and not to the floor's 9.7 s.
- **Reading the weights first adds nothing here.** Arms m and m0 are equal. In arm m0 the engine read its first shard 47.4 to 47.9 s after the pod was created, and the weights reader finished at 47.0 to 47.8 s, so there is no margin left.
- **A pull that follows the fetch can push the weights out of RAM.** In check 8 the pod reached Ready after 522 s. The weights reader had read all 15.24 GB, but when it was recorded as finished, during the 246 s pull, 0.42 GB was resident, and the weight load took 44.1 s. A pull that ends before the mount avoids this.

## The image pull on a new node (arm p, 23 Dec)

Arm p of [0004](decisions/0004-image-warming.md#measurement), run twice with `hack/baseline/twonode.sh p`, and its control `p0` once: the same node, model and image, with the image not listed on the cache. gpu2 is a g5.2xlarge without the model and without any image of the engine's repository. ModelWarm ran from `main` at `b1aac6b`, with image warming on. Raw output is in `results/twonode-p-*` and `results/twonode-p0-1`, and the report in `results/twonode-armp-report.txt`.

Times are seconds after the start of the run, when gpu2 gets its label and its taint:

| Event | p-1 | p-2 | control |
|---|---|---|---|
| The fetch ends | 133 | 134 | 133 |
| The pull ends (the kubelet's `Pulled` Event) | 263 | 263 | 393, after the mount |
| The taint goes | 318 | 318 | 133 |
| The replica is Ready | **454** | **425** | **526** |

| Mark | p-1 | p-2 | Result |
|---|---|---|---|
| The replica's `image-pull` phase is 0 s | 0 s | 0 s | met |
| The taint goes within 5 s of the later of the fetch's end and the pull's end | 55.1 s | 54.9 s | **missed** |
| The replica is Ready within 110 s of that | 191 s | 162 s | **missed** |

A new node was Ready 72 and 101 s sooner than in the control, which is one run. Two of the three marks are missed, for two separate reasons.

- **The taint waited for a container that had already ended.** The pull reader ran for 0.4 s and ended at 263 s. containerd then needed 51.9 s in p-1 and 52.4 s in p-2 to clean up the ended container: its calls to delete the task timed out and were retried. The kubelet reported the end only after that, and the agent and the controller acted on the report within 2 s. gpu2's containerd log and journal show this (`results/twonode-journal-gpu2/extract.txt`). They do not show what blocked the cleanup. There is no kernel, I/O or hung-task message in either gap. The write-back of the unpacked image to the root volume is the likely cause ([2 Jan](#the-root-disk-sets-the-pace-2-jan)).
- **The API knew earlier that the image was there.** The kubelet had reported the reader as running at 263 s, and a container starts only once its image volume is mounted. An agent that takes a started reader as the end of the pull would not wait for the cleanup.
- **The weights were not in RAM when the pod mounted them.** 0.37 and 0.39 GB of 15.24 GB were resident at the mount. The pull is not the reason: in the control, which mounted 0.4 s after the fetch and before any pull, it was 0.42 GB. A fetch does not leave the weights in RAM, so the read at mount starts from the disk.
- **The weights reader has no margin.** In p-1 the engine asked for its first shard 41 s after the pod was scheduled, about 8 s before the reader ended, and the weight load took 50.3 s. In p-2 it asked after 47 s, about 1 s after the reader ended, and the load took 15.4 s. With the weights in RAM it takes 1.7 s. When the reader ended, 12.2 and 13.9 GB were resident, not all 15.24 GB.
- **A fresh pull leaves the image's files warm.** `runtime-import` took 9.9 s in both runs, against 25.4 s from a cold disk. IW0 expected this and had not timed it.

Without the 52 s of cleanup, p-2 would have been Ready 107 s after the pull and p-1 136 s after it, so the last mark would still be met in one run of two (inferred). The rerun below did not meet it in either run.

### The rerun with the taint fix (1 Jan)

The same runs on the same two nodes, from `main` at `98a19d6`. There an image is `Present` once the pull reader's container has started, so the taint no longer waits for containerd's cleanup. Raw output is in `results/session7/twonode-p*`.

| Event, seconds after the start | p-1 | p-2 | control |
|---|---|---|---|
| The fetch ends | 142 | 263 | 137 |
| The pull ends (the kubelet's `Pulled` Event) | 258 | 263 | 414, after the mount |
| The taint goes | 259 | 265 | 137 |
| The replica is Ready | **396** | **400** | **572** |

| Mark | p-1 | p-2 | Result |
|---|---|---|---|
| The replica's `image-pull` phase is 0 s | 0 s | 0 s | met |
| The taint goes within 5 s of the later of the fetch's end and the pull's end | 1.4 s | 1.2 s | met |
| The replica is Ready within 110 s of that | 138 s | 137 s | **missed** |

- **The fix works.** The taint went 1.4 and 1.2 s after the later of the two, against 55 s before. A new node was Ready 176 and 172 s sooner than in the control, which is one run.
- **The pod's own start got no faster.** From scheduled to Ready it took 137 and 136 s, against 136 and 107 s on 23 Dec. The same start takes 105 s on gpu1, where the image is not fresh and the weights are read in time.
- **The engine starts slowly right after a pull.** The time to the first log line was 15.3 and 22.5 s, against 9.9 s in both runs of 23 Dec, and the inspection of the model's class took 24.9 and 30.9 s, against 10.2 and 12.0 s. The control started 4 s after its pull and needed 53.6 s to its first log line, and its inspection, after that, took the usual 11.5 s. On 23 Dec the taint held the pod back for the first 55 s. A root disk that is still writing the unpacked image would explain it ([below](#the-root-disk-sets-the-pace-2-jan)).
- **The weights were read in time and did not all stay in RAM.** The reader ended 17 and 28 s before the engine asked for its first shard, but 10.8 and 12.3 GB of 15.24 GB were resident when it ended. The weight load took 27.7 and 14.3 s, against 1.7 s from RAM. What pushed them out was not measured.
- **p-2's fetch was slow:** 58 MB/s from Hugging Face, against 108 to 116 MB/s in the other runs. The fetch and the pull then ended together, so p-2 waited for the fetch as much as for the pull.

### The root disk sets the pace (2 Jan)

No new GPU run. This reads the runs above again, with one test on a VM.

- **The pull is as long as its writes.** containerd writes the packed image, 10.0 GB, and the unpacked one, 25.8 GB, to the root volume. On 23 Dec the pull and the blocked cleanup after it took 314 s together. 35.8 GB in that time is 114 MB/s, and `fio` reads that volume at 132 MB/s. The write rate itself was not recorded.
- **Unmounting a container's filesystem waits for those writes.** The kernel syncs the whole disk under an overlay when the overlay is unmounted, and containerd unmounts it to clean up a container. `hack/baseline/overlaysync.sh` shows this with 800 MB written beside an overlay, 5 rounds each, on Linux 7.0:

| State of the 800 MB at the unmount | Unmount, median (min–max) |
|---|---|
| in RAM, still to be written to the overlay's disk | 4.87 s (4.43–4.96) |
| the same, written out before | 0.02 s (0.01–0.04) |
| in RAM, still to be written to another disk | 0.02 s (0.02–0.05) |

- **That accounts for the 52 s of 23 Dec.** At 132 MB/s it is 6.9 GB still in RAM when the pull ended. Linux lets writers keep about 20% of available memory unwritten by default, 6 GB or so on this 32 GB node (inferred, not read on the node).
- **The taint fix moved the wait, in part.** The pod now starts while the disk is still writing, and its imports read the image from that disk. This fits the slow first log line and the slow inspection. Disk activity was not recorded during those starts.
- **The weights that left RAM are not explained by this.** The image's 35.8 GB and the model's 15.24 GB do not fit in 32 GB together, so the kernel had to drop some of them (inferred).

So the 110 s mark is a limit of this node's root volume more than of ModelWarm (inferred). Images on a faster disk should shorten the pull and the start after it. That is not measured. A gp3 volume has 125 MiB/s unless more is provisioned.

## A faster GPU node, 7B and 14B (30 Dec)

`SIZE_MODELS="7b 14b" hack/baseline/size-arms.sh run 3`, then `pre 3`, on a spot g6e.12xlarge: 4 L40S with 48 GB each (the pod uses one), 48 vCPU, 384 GiB of RAM and 3.8 TB of instance NVMe. ModelWarm ran from `main` at `3d4677f`. The arms alternate, the page cache is dropped before every run, and every run has the same flags. No run was void. Raw output and the full report are in `results/size-arms/`.

- **Arm c:** the ModelWarm volume with `warm: None`, so the engine reads the weights from the disk.
- **Arm j:** `warm: OnMount`.
- **Arms k0 and k:** arm j with the compile cache, first without a tree and then started from it.
- **Arm pre:** arm j's pod with the weights read wholly into RAM before the pod exists, on the larger model only.

Pod creation to Ready, median of 3 (min–max):

| Model | c | j | k0 | k | pre |
|---|---|---|---|---|---|
| Qwen2.5-7B-Instruct, 15.2 GB | 96 s (95–96) | 92 s (90–92) | 94 s (93–94) | **80 s** (80–80) | not run |
| Qwen2.5-14B-Instruct, 29.6 GB | 112 s (112–112) | 105 s (105–105) | 106 s (105–106) | **93 s** (92–93) | 105 s (104–105) |

| Phase, median | 7B c | 7B j | 7B k | 14B c | 14B j | 14B k |
|---|---|---|---|---|---|---|
| runtime-import | 23.7 s | 23.6 s | 23.9 s | 23.3 s | 24.1 s | 23.8 s |
| engine-init | 17.2 s | 17.2 s | 11.4 s | 21.5 s | 21.6 s | 15.7 s |
| weight-load | 4.8 s | 1.5 s | 1.5 s | 11.0 s | 2.7 s | 2.7 s |
| compile | 20.8 s | 20.8 s | 13.6 s | 27.4 s | 27.7 s | 20.2 s |
| engine-other | 25.7 s | 25.7 s | 25.7 s | 25.8 s | 25.8 s | 25.8 s |

- **Warming the weights saves far less on a fast disk.** Arm j is 4 s ahead of arm c for 7B and 7 s for 14B. On the g5.2xlarge it was 43 s for the same 7B model. `fio` reads this NVMe at 2.6 GB/s, and the g5's at 345 MB/s. How much `warm: OnMount` is worth depends on the disk and the size of the model.
- **The compile cache saves about the same on both machines.** Arm k is 12 s ahead of arm j for both models, against 15 s on the g5. About 7 s of it is in compile and 6 s in engine-init. On this node it is the larger of the two savings.
- **The reader wins the race by 40 s or more.** It had read the 7B model about 9 s after the pod was created and the 14B model after about 14 s. The engine asked for its first shard after about 54 s, whatever the model's size. So reading the weights before the pod exists (arm pre) gains nothing here.
- **What is left is not the weights.** In arm k, runtime-import and engine-other are about 50 s of the 80 s and of the 93 s. The image is on the root volume, which `fio` reads at 130 MB/s, the same as on the g5.
- **An idle agent did not write its status.** With both models Ready and no pod starting, the node's `NodeCache` had 0 status writes in 10 minutes.

Limits of this run:

- Three runs an arm, on one node, in one session.
- The resident bytes just after the first shard were not recorded. A change made to the script during the session stopped its sampler on macOS's bash 3.2. It is fixed. At Ready the weights were wholly resident in every run, arm c too, since the engine had read them by then.
- The very first engine start on the new node took about 4 minutes to its first log line, against about 20 s later. Its run ended when the connection to the cluster dropped, so it is not in the results. First reads of a fresh root volume are the likely reason, not measured.

## Where engine-other goes (31 Dec)

`engine-other` is 25 to 30 s of every start, and `mwctl coldstart` does not split it, since vLLM reports no duration for its parts. The log lines around the silent gaps do. `hack/baseline/loggaps.py <log>...` prints them for any saved log. Arm k, 7B, 30 Dec, the same within 0.1 s in all 3 runs:

| Gap | Seconds | What runs |
|---|---|---|
| Banner to `Resolved architecture` | 11.2 | vLLM starts a second Python process that imports the model's class, to learn what the class supports |
| To `Final IR op priority` | 1.5 | Configuration |
| To the NUMA line | 3.8 | The rest of the API server's setup, not looked into |
| To the engine core's first line | 6.6 | The engine core process starts and imports vLLM again (inferred from the source) |
| `init engine` to `Application startup complete` | 1.4 | The HTTP server |

**The first gap is there to fill a cache that no pod kept.** vLLM stores the answer in `$VLLM_CACHE_ROOT/modelinfos/<module>-<class>.json`, 1 KB, and skips the process when it finds the file. ModelWarm left that directory out of its trees. In 27 runs on the g6e.12xlarge the gap was 11.1 to 11.3 s, with a tree and without one.

**With the file, the gap is gone.** `hack/baseline/modelinfos.sh` starts `vllm serve` v0.35.0, the CPU build, on a 4-vCPU VM without a GPU, with Qwen2.5-0.5B's config and no weights. It alternates an empty cache root and a kept one:

| Cache root | Runs | Banner to `Resolved architecture`, median (min–max) |
|---|---|---|
| empty | 5 | 12.7 s (12.5–19.4) |
| kept | 5 | 0.03 s (0.03–0.03) |

vLLM did not write the file again in any of the 5 kept starts. Other work ran on the VM, so its seconds do not carry over to a GPU node. That the step is skipped does. The other gaps did not grow by more than their own spread. `results/modelinfos/gaps.txt` has every run.

The agent now captures `vllm/modelinfos` with the rest of the tree.

**On a GPU it takes 12 s off a start (1 Jan).** `compile-arms.sh run 3` on gpu1, a g5.2xlarge, Qwen2.5-7B, from `main` at `98a19d6`, against the same arms on the same node on 22 Dec. Seconds from the pod's creation to Ready, median (min–max):

| Arm | 22 Dec, 5 runs, without the file | 1 Jan, 3 runs, with it |
|---|---|---|
| j, no compile cache | 105 (104–141) | 105 (104–106) |
| k0, captured | 106 (105–107) | 106 (105–106) |
| k, started from the tree | 90 (89–92) | **78 (78–79)** |

In arm k the inspection fell from 12.2–12.3 s to 0.04 s, and the other gaps did not change. Arms j and k0 still pay for it, since they start empty. The compile cache is now worth 27 s of a 105 s start on this node. Every arm k run was a hit. Raw output is in `results/session7/`, and the gaps in `results/session7/compile-arms/loggaps.txt`. The gain on the g6e.12xlarge is not measured.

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
- **Larger models (30B+).** At larger sizes download time grows, while compile and init stay roughly fixed. 14B is the largest model measured. `hack/baseline/size-arms.sh` can measure 32B on one GPU with more than 65 GB, such as a g7e.4xlarge, which AWS did not have free on 23 and 29 Dec. On several smaller GPUs the script would have to split the model.
- **Image pull.** The vLLM image (9.3 GiB) pulled from Docker Hub in **301 s** on a fresh node. That is more than any phase above. It happens once per node, but it matters for autoscaling.
- **Hugging Face with a token.** All runs here were unauthenticated.
