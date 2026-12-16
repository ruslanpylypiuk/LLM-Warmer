#!/usr/bin/env python3
"""Median and spread per arm and phase from hack/baseline/results/*.json (mwctl coldstart -o json)."""
import glob
import json
import os
import statistics
from collections import defaultdict

here = os.path.join(os.path.dirname(os.path.abspath(__file__)), "results")
by_arm = defaultdict(list)
for path in sorted(glob.glob(os.path.join(here, "*.json"))):
    by_arm[os.path.basename(path).split("-")[0]].append(json.load(open(path)))

names = {"a": "HF download", "b": "S3 runai_streamer", "c": "local NVMe", "d": "local NVMe runai_streamer", "e": "local NVMe, page cache warm", "f": "S3 streamer + kept compile cache",
         "g": "f with image files warm", "h": "local NVMe + warm-on-create pod", "i": "ModelWarm CSI, warm OnMount",
         "i0": "ModelWarm CSI, warm None", "j": "ModelWarm annotation only", "b2": "arm b again, on arm j's day"}
phases = ["pod-setup", "runtime-import", "model-download", "weight-load", "compile", "engine-init", "engine-other", "ready-wait"]

print("| arm | runs | total median (min-max) s | " + " | ".join(phases) + " |")
print("|---|---|---|" + "---|" * len(phases))
for arm, runs in sorted(by_arm.items()):
    totals = [r["total"] / 1e9 for r in runs]
    cells = []
    for ph in phases:
        vals = [sum(p["duration"] for p in r["phases"] if p["phase"] == ph) / 1e9 for r in runs]
        cells.append("%.1f" % statistics.median(vals))
    print("| %s %s | %d | %.1f (%.1f-%.1f) | %s |" % (
        arm, names.get(arm, ""), len(runs), statistics.median(totals), min(totals), max(totals), " | ".join(cells)))
