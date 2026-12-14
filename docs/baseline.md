# Phase 0 baseline: where vLLM cold-start time goes

Measured on 14 Dec 2026, using `hack/baseline/run.sh` and `mwctl coldstart`. Rerun with `hack/baseline/run.sh <arm> 5`, then summarize with `hack/baseline/summarize.py`.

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
