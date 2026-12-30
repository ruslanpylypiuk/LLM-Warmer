7b: Qwen/Qwen2.5-7B-Instruct at a09a35458c702b33eeacc393d103063234e8bc28, revision hf-c30245698e321974, 15242788168 bytes, fetched in 214 s
14b: Qwen/Qwen2.5-14B-Instruct at cf98f3b3bbb457ad9e2bb7baf9a0125b6b88caa8, revision hf-eb54bbba4d6f9fd0, 29551669999 bytes, fetched in 298 s

fio nvme (/mnt/nvme), 1 jobs: 2644 MB/s, 2521 IOPS
fio nvme (/mnt/nvme), 4 jobs: 2643 MB/s, 2521 IOPS
fio images (/var/lib/rancher/k3s/agent), 1 jobs: 132 MB/s, 126 IOPS
fio images (/var/lib/rancher/k3s/agent), 4 jobs: 128 MB/s, 122 IOPS

Seconds after the pod's creation (1 s resolution), median (min-max). Log lines carry the runtime's ns.

## 7b

| arm | runs | Ready | trace total | reader created | reader started | reader end | reader read | first shard | loaded | reader end - first shard | resident at shard, GiB | resident at shard, % | sampled at | resident at Ready, % |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| c | 3 | 96.0 (95.0-96.0) | 96.0 (95.0-96.0) | - | - | - | - | 53.9 (52.9-54.3) | 58.5 (57.5-59.3) | - | - | - | - | 100.0 (100.0-100.0) |
| j | 3 | 92.0 (90.0-92.0) | 92.0 (90.0-92.0) | 1.1 (0.5-1.1) | 1.0 (1.0-1.0) | 8.8 (8.1-8.9) | 4.9 (4.5-5.1) | 53.8 (52.1-53.9) | 55.1 (53.4-55.2) | -45.0 (-45.7--43.4) | - | - | - | 100.0 (100.0-100.0) |
| k0 | 3 | 94.0 (93.0-94.0) | 94.0 (93.0-94.0) | 1.2 (1.0-1.6) | 1.0 (1.0-2.0) | 9.0 (8.9-9.2) | 5.1 (5.1-5.1) | 54.2 (54.0-54.9) | 55.5 (55.3-56.2) | -45.3 (-45.7--45.0) | - | - | - | 100.0 (100.0-100.0) |
| k | 3 | 80.0 (80.0-80.0) | 80.0 (80.0-80.0) | 0.9 (0.8-1.0) | 1.0 (1.0-1.0) | 8.2 (8.0-8.4) | 5.0 (4.5-5.1) | 54.2 (54.1-54.4) | 55.5 (55.4-55.7) | -46.0 (-46.1--46.0) | - | - | - | 100.0 (100.0-100.0) |

| arm | scheduling | image-pull | init | pod-setup | runtime-import | engine-init | weight-load | compile | engine-other | ready-wait |
|---|---|---|---|---|---|---|---|---|---|---|
| c | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 2.0 (2.0-2.0) | 23.7 (22.7-24.0) | 17.2 (17.2-17.2) | 4.8 (4.8-5.2) | 20.8 (20.8-20.9) | 25.7 (25.7-25.7) | 1.6 (1.0-1.8) |
| j | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 2.0 (2.0-2.0) | 23.6 (21.9-23.8) | 17.2 (17.1-17.4) | 1.5 (1.5-1.5) | 20.8 (20.6-20.9) | 25.7 (25.6-25.7) | 1.0 (0.9-1.3) |
| k0 | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 3.0 (2.0-3.0) | 23.5 (22.9-23.8) | 17.2 (17.1-17.2) | 1.5 (1.5-1.5) | 20.6 (20.5-20.8) | 25.8 (25.7-25.8) | 2.5 (2.2-2.7) |
| k | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 2.0 (2.0-2.0) | 23.9 (23.7-24.2) | 11.4 (11.3-11.4) | 1.5 (1.5-1.5) | 13.6 (13.5-13.6) | 25.7 (25.7-25.8) | 1.9 (1.7-1.9) |

gain of j over c: 4.0 s (median Ready)
gain of k over j: 12.0 s (median Ready)

| run | void | Ready | first shard | reader end | reader end - first shard | resident at shard | at Ready | warm |
|---|---|---|---|---|---|---|---|---|
| c-1 |  | 95.0 | 52.942 | None | None | None % at None s | 100.0 % | warm skipped revision=hf-c30245698e321974 pod=mw-size/baseline-7b-c-1 logger=war |
| c-2 |  | 96.0 | 53.93 | None | None | None % at None s | 100.0 % | warm skipped revision=hf-c30245698e321974 pod=mw-size/baseline-7b-c-2 logger=war |
| c-3 |  | 96.0 | 54.318 | None | None | None % at None s | 100.0 % | warm skipped revision=hf-c30245698e321974 pod=mw-size/baseline-7b-c-3 logger=war |
| j-1 |  | 90.0 | 52.113 | 8.754 | -43.359 | None % at None s | 100.0 % | warm started revision=hf-c30245698e321974 pod=mw-size/baseline-7b-j-1 logger=war |
| j-2 |  | 92.0 | 53.915 | 8.87 | -45.045 | None % at None s | 100.0 % | warm started revision=hf-c30245698e321974 pod=mw-size/baseline-7b-j-2 logger=war |
| j-3 |  | 92.0 | 53.795 | 8.073 | -45.722 | None % at None s | 100.0 % | warm started revision=hf-c30245698e321974 pod=mw-size/baseline-7b-j-3 logger=war |
| k-1 |  | 80.0 | 54.077 | 8.032 | -46.045 | None % at None s | 100.0 % | warm started revision=hf-c30245698e321974 pod=mw-size/baseline-7b-k-1 logger=war |
| k-2 |  | 80.0 | 54.179 | 8.223 | -45.956 | None % at None s | 100.0 % | warm started revision=hf-c30245698e321974 pod=mw-size/baseline-7b-k-2 logger=war |
| k-3 |  | 80.0 | 54.443 | 8.389 | -46.054 | None % at None s | 100.0 % | warm started revision=hf-c30245698e321974 pod=mw-size/baseline-7b-k-3 logger=war |
| k0-1 |  | 94.0 | 54.226 | 8.887 | -45.339 | None % at None s | 100.0 % | warm started revision=hf-c30245698e321974 pod=mw-size/baseline-7b-k0-1 logger=wa |
| k0-2 |  | 93.0 | 53.99 | 9.008 | -44.982 | None % at None s | 100.0 % | warm started revision=hf-c30245698e321974 pod=mw-size/baseline-7b-k0-2 logger=wa |
| k0-3 |  | 94.0 | 54.874 | 9.198 | -45.676 | None % at None s | 100.0 % | warm started revision=hf-c30245698e321974 pod=mw-size/baseline-7b-k0-3 logger=wa |
flags: equal in every run: [["$(MODELWARM_MODEL_PATH)", "--served-model-name=qwen", "--max-model-len=8192", "--gpu-memory-utilization=0.90"], {"limits": {"nvidia.com/gpu": "1"}, "requests": {"cpu": "6", "memory": "24Gi", "nvidia.com/gpu": "1"}}]

## 14b

| arm | runs | Ready | trace total | reader created | reader started | reader end | reader read | first shard | loaded | reader end - first shard | resident at shard, GiB | resident at shard, % | sampled at | resident at Ready, % |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| c | 3 | 112.0 (112.0-112.0) | 112.0 (112.0-112.0) | - | - | - | - | 53.7 (53.6-54.1) | 64.4 (64.3-64.4) | - | - | - | - | 100.0 (100.0-100.0) |
| j | 3 | 105.0 (105.0-105.0) | 105.0 (105.0-105.0) | 1.2 (0.9-1.2) | 1.0 (1.0-1.0) | 14.6 (14.5-14.7) | 10.5 (10.2-10.5) | 54.5 (54.0-54.6) | 57.0 (56.5-57.1) | -39.8 (-40.0--39.5) | - | - | - | 100.0 (100.0-100.0) |
| k0 | 3 | 106.0 (105.0-106.0) | 106.0 (105.0-106.0) | 1.1 (0.7-1.6) | 1.0 (1.0-2.0) | 13.9 (13.6-14.8) | 10.6 (10.2-10.6) | 54.4 (53.8-54.8) | 56.8 (56.3-57.3) | -40.2 (-40.5--40.0) | - | - | - | 100.0 (100.0-100.0) |
| k | 3 | 93.0 (92.0-93.0) | 93.0 (92.0-93.0) | 0.9 (0.8-1.0) | 1.0 (1.0-1.0) | 13.9 (13.8-14.0) | 10.6 (10.2-10.6) | 54.3 (54.0-54.6) | 56.8 (56.5-57.0) | -40.5 (-40.5--40.1) | - | - | - | 100.0 (100.0-100.0) |
| pre | 3 | 105.0 (104.0-105.0) | 105.0 (104.0-105.0) | - | - | - | - | 54.1 (54.0-54.2) | 56.5 (56.5-56.7) | - | - | - | - | 100.0 (100.0-100.0) |

| arm | scheduling | image-pull | init | pod-setup | runtime-import | engine-init | weight-load | compile | engine-other | ready-wait |
|---|---|---|---|---|---|---|---|---|---|---|
| c | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 2.0 (2.0-2.0) | 23.3 (23.2-23.6) | 21.5 (21.5-21.6) | 11.0 (10.5-11.0) | 27.4 (27.4-27.4) | 25.8 (25.7-25.8) | 1.1 (1.0-1.2) |
| j | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 2.0 (2.0-2.0) | 24.1 (23.7-24.2) | 21.6 (21.4-21.6) | 2.7 (2.7-2.8) | 27.7 (27.5-27.7) | 25.8 (25.6-25.8) | 1.4 (1.1-1.8) |
| k0 | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 2.0 (2.0-3.0) | 23.3 (23.3-23.9) | 21.6 (21.6-21.7) | 2.7 (2.7-2.7) | 27.6 (27.6-27.7) | 25.8 (25.8-25.8) | 1.9 (1.9-2.4) |
| k | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 2.0 (2.0-2.0) | 23.8 (23.7-23.9) | 15.7 (15.7-15.8) | 2.7 (2.7-2.7) | 20.2 (20.1-20.3) | 25.8 (25.6-26.0) | 2.4 (2.1-2.7) |
| pre | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 0.0 (0.0-0.0) | 2.0 (2.0-2.0) | 23.5 (23.5-23.7) | 21.6 (21.6-21.6) | 2.7 (2.7-2.7) | 27.5 (27.4-27.6) | 25.8 (25.8-25.8) | 1.6 (0.9-1.6) |

gain of j over c: 7.0 s (median Ready)
gain of k over j: 12.0 s (median Ready)
gain of pre over j: 0.0 s (median Ready)

| run | void | Ready | first shard | reader end | reader end - first shard | resident at shard | at Ready | warm |
|---|---|---|---|---|---|---|---|---|
| c-1 |  | 112.0 | 54.083 | None | None | None % at None s | 100.0 % | warm skipped revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-c-1 logger=wa |
| c-2 |  | 112.0 | 53.609 | None | None | None % at None s | 100.0 % | warm skipped revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-c-2 logger=wa |
| c-3 |  | 112.0 | 53.705 | None | None | None % at None s | 100.0 % | warm skipped revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-c-3 logger=wa |
| j-1 |  | 105.0 | 54.455 | 14.452 | -40.003 | None % at None s | 100.0 % | warm started revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-j-1 logger=wa |
| j-2 |  | 105.0 | 54.02 | 14.56 | -39.46 | None % at None s | 100.0 % | warm started revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-j-2 logger=wa |
| j-3 |  | 105.0 | 54.564 | 14.743 | -39.821 | None % at None s | 100.0 % | warm started revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-j-3 logger=wa |
| k-1 |  | 93.0 | 54.33 | 13.839 | -40.491 | None % at None s | 100.0 % | warm started revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-k-1 logger=wa |
| k-2 |  | 92.0 | 53.987 | 13.934 | -40.053 | None % at None s | 100.0 % | warm started revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-k-2 logger=wa |
| k-3 |  | 93.0 | 54.576 | 14.04 | -40.536 | None % at None s | 100.0 % | warm started revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-k-3 logger=wa |
| k0-1 |  | 105.0 | 53.798 | 13.588 | -40.21 | None % at None s | 100.0 % | warm started revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-k0-1 logger=w |
| k0-2 |  | 106.0 | 54.809 | 14.783 | -40.026 | None % at None s | 100.0 % | warm started revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-k0-2 logger=w |
| k0-3 |  | 106.0 | 54.382 | 13.894 | -40.488 | None % at None s | 100.0 % | warm started revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-k0-3 logger=w |
| pre-1 |  | 105.0 | 54.211 | None | None | None % at None s | 100.0 % | warm skipped revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-pre-1 logger= |
| pre-2 |  | 105.0 | 54.061 | None | None | None % at None s | 100.0 % | warm skipped revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-pre-2 logger= |
| pre-3 |  | 104.0 | 54.025 | None | None | None % at None s | 100.0 % | warm skipped revision=hf-eb54bbba4d6f9fd0 pod=mw-size/baseline-14b-pre-3 logger= |
flags: equal in every run: [["$(MODELWARM_MODEL_PATH)", "--served-model-name=qwen", "--max-model-len=8192", "--gpu-memory-utilization=0.90"], {"limits": {"nvidia.com/gpu": "1"}, "requests": {"cpu": "6", "memory": "24Gi", "nvidia.com/gpu": "1"}}]
