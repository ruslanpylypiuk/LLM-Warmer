# 0001: Warm the whole start path on the node, filled from a regional mirror

Status: accepted, 14 Dec 2026; partly superseded by [0002](0002-origin-direct-by-default.md). Evidence is in [baseline.md](../baseline.md). Designs were proposed independently by Fable 5.2 and Gemini 4 Neon, and settled by experiment.

## The question

Phase 0 found that in-region S3 streaming (120 s) started vLLM faster than a local NVMe copy (147 s) on a g5.2xlarge. Should ModelWarm still put model files on nodes?

## What we measured

| Arm | Setup | Total |
|---|---|---|
| a | Hugging Face download | 202 s |
| c | Local NVMe copy | 147 s |
| b | S3 with runai_streamer | 120 s |
| h | Local NVMe copy, with a warmer pod reading the shards into RAM from pod creation | **104 s** |
| f | S3 streamer, with the torch.compile cache kept between starts | **104 s** |
| g | Arm f with the container image's files already in RAM | **76 s** |

- **The disk really is slow.** `fio` with direct I/O and a 32-deep queue reads 345 MB/s (1 job) and 328 MB/s (4 jobs). This is a cap on the instance, not a measurement artifact.
- **Warming at pod creation works, even from this slow disk.** vLLM first asks for weights about 55 s after its container starts, and the disk reads 15 GB in about 45 s. So the warmer finishes first, and the weights then load in 1.9 s (arm h, same as arm e).
- **A kept compile cache saves 16 s.** Graph compile fell from 7.98 s to 0.34 s, and engine init fell by about 7 s (arm f). Corrected on 19 Dec 2026: this line said 14 s, and `b-1.log` and `f-2.log` show 7.98 s and 0.34 s.
- **Warm image files save another 28 s.** Python imports fell from 25 s to 9 s, and the remaining fixed phases shrank too (arm g). This was the largest single win measured.

## Options considered

1. **Mirror and stream, no node agent** (Gemini's recommendation). Copy origin to a regional bucket once, then inject `--load-format runai_streamer` and an S3 URI. It is the smallest build and reaches 120 s, or 104 s with a compile cache.
2. **Node store with warm-on-mount** (Fable's recommendation). Keep the CSI node store, fill it from the mirror, and read the weights into RAM when a pod mounts them. Reaches 104 s, and works with any engine.
3. **Per-node measured tier ladder.** Choose RAM, disk, stream, or origin per node. It is the most general option, but engine arguments are fixed when the pod is admitted, before the node is known.

## Decision

**Option 2, extended to the whole start path.** The node agent's job is to have everything a start reads already in the node's RAM by the time the engine asks for it:

- **Weights.** Fetched into the node store from the **regional mirror**, never from the origin, and warmed into page cache when a pod mounts them.
- **Compile cache.** Captured after the first successful start for a given key (revision, engine version, GPU, driver, parallelism, dtype, max length), stored in the mirror, and placed on the node with the weights.
- **Image files.** Warmed on the node before the pod starts. This is new, and it is the largest measured win.

The **regional mirror** comes from option 1. The controller copies each revision from origin to an in-region bucket once and verifies it. Only that Job talks to the origin.

### Why not option 1

Its weight path is as fast as the warmed node path here (104 s with a compile cache in both). But the two largest wins left after that can only be had on the node:

- warming image files (28 s);
- warming weights without depending on S3 at start time.

Option 1 also ties ModelWarm to vLLM with safetensors and a streamer flag. Option 2 gives the pod a plain read-only path that any engine can use.

### Why not option 3 now

It needs per-node engine arguments, which means an entrypoint wrapper or a FUSE layer. The streamer stays as an **opt-in fallback** for one case: when a warm cannot finish within the engine's lead time. That happens with large models on slow disks: 140 GB at 345 MB/s takes about 7 minutes. The rule is measurable: warm from disk if `size / diskReadBps ≤ leadTime` and the node has more free RAM than the model; otherwise stream from the mirror. It is chosen per node pool, at admission.

## Consequences

- **The pitch changes.** It is "time-to-ready", not "a weight cache". The baseline to beat is arm b (in-region S3 plus one flag), not a Hugging Face download.
- **New and changed state:**
  - `ModelRevision.status.mirror {uri, verifiedAt}`, written by the controller.
  - `NodeCache.status.io {diskReadBps, mirrorReadBps}`, measured by the agent at startup.
  - `NodeCache.status.revisions[].residentBytes`, written by the agent.
  - `ModelCache.spec.warm: None | OnMount`, written by the user. `Keep` (pinned in RAM) waits for real demand.
  - A `CompileCache` object, keyed as above.
- **Page-cache charging.** Linux charges page cache to the cgroup that first reads the file. A memory-limited agent therefore cannot warm in its own process. It warms through a short-lived reader pod with no memory limit, which is the mechanism measured in arm h. When that pod exits, the pages move to the parent cgroup and stay cached.
- **Two risks to track:**
  - Kubelet eviction pressure from `active_file` pages on nodes with little RAM.
  - Warm reads and image reads competing when they share one device.
- **Not yet proven:**
  - Whether warming image files through the agent (for example, running the image once with a no-op import) gets arm g's 28 s without a full start.
  - Whether compile cache, weight warming, and image warming add up (expected about 60–65 s; not measured).
  - g6 (L4) and larger models.
