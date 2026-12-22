#!/usr/bin/env python3
"""Median and spread per arm and phase from hack/baseline/results/*.json (mwctl coldstart -o json).

probe lag is the time from vLLM's "Application startup complete." to the first /health that returned 200, from the
pod's log. The 1 s readiness probe adds 0 to 1 s of it to every start, depending on where its ticks fall.
"""
import datetime
import glob
import json
import os
import statistics
from collections import defaultdict


def probe_lag(log):
    up = None
    for line in open(log, errors="replace"):
        stamp = line.split(" ", 1)[0]
        if up is None and "Application startup complete." in line:
            up = stamp
        elif up and '"GET /health HTTP/1.1" 200' in line:
            t = [datetime.datetime.fromisoformat(s[:26] + "+00:00") for s in (up, stamp)]
            return (t[1] - t[0]).total_seconds()
    return None

here = os.path.join(os.path.dirname(os.path.abspath(__file__)), "results")
by_arm, lags = defaultdict(list), defaultdict(list)
for path in sorted(glob.glob(os.path.join(here, "*.json"))):
    arm = os.path.basename(path).split("-")[0]
    by_arm[arm].append(json.load(open(path)))
    log = path[:-len(".json")] + ".log"
    if os.path.exists(log) and probe_lag(log) is not None:
        lags[arm].append(probe_lag(log))

names = {"a": "HF download", "b": "S3 runai_streamer", "c": "local NVMe", "d": "local NVMe runai_streamer", "e": "local NVMe, page cache warm", "f": "S3 streamer + kept compile cache",
         "g": "f with image files warm", "h": "local NVMe + warm-on-create pod", "i": "ModelWarm CSI, warm OnMount",
         "i0": "ModelWarm CSI, warm None", "j": "ModelWarm annotation only", "b2": "arm b again, on arm j's day",
         "j3": "arm j again, 20 Dec", "b3": "arm b again, after j3", "j4": "arm j by digest, beside k0 and k",
         "k0": "compile cache, captured", "k": "compile cache, from k0's tree", "kvoid": "arm k runs that did not hit"}
phases = ["pod-setup", "runtime-import", "model-download", "weight-load", "compile", "engine-init", "engine-other", "ready-wait"]

print("| arm | runs | total median (min-max) s | " + " | ".join(phases) + " | probe lag (min-max) |")
print("|---|---|---|" + "---|" * len(phases) + "---|")
for arm, runs in sorted(by_arm.items()):
    totals = [r["total"] / 1e9 for r in runs]
    cells = []
    for ph in phases:
        vals = [sum(p["duration"] for p in r["phases"] if p["phase"] == ph) / 1e9 for r in runs]
        cells.append("%.1f" % statistics.median(vals))
    lag = lags.get(arm)
    cells.append("%.2f (%.2f-%.2f)" % (statistics.median(lag), min(lag), max(lag)) if lag else "")
    print("| %s %s | %d | %.1f (%.1f-%.1f) | %s |" % (
        arm, names.get(arm, ""), len(runs), statistics.median(totals), min(totals), max(totals), " | ".join(cells)))
