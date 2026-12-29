"""Writes the report of one hack/scale run, in Markdown, from what the run recorded.

    python3 -I hack/scale/report.py <run dir> <controller's user name>

Each phase's numbers come from the window between its start and end in phases.jsonl:
- the controller's writes, from the API server's audit log of its user: create, update, patch and delete, with the
  leader election's Lease writes counted apart; and as a cross-check the controller's own rest_client_requests_total
- Node patches per node, from the same log
- Node events per second as one Node watcher gets them, the harness's, by what changed (host.csv)
- the controller's reconcile time (its histogram), CPU and memory (the kind node's CRI), and the host's CPU
- API server request latency and etcd fsync latency, from snapshots at the phase's start and end
"""

import collections
import datetime
import json
import math
import os
import re
import sys

WRITES = {"create", "update", "patch", "delete", "deletecollection"}
SAMPLE = re.compile(r'^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})?\s+(\S+)')
LABEL = re.compile(r'(\w+)="((?:[^"\\]|\\.)*)"')
MANAGER = re.compile(r"[?&]fieldManager=([^&]+)")


def ts(s):
    return datetime.datetime.fromisoformat(s.replace("Z", "+00:00")).timestamp()


def parse_metrics(lines):
    out = []
    for line in lines:
        m = SAMPLE.match(line)
        if not m:
            continue
        try:
            v = float(m.group(3))
        except ValueError:
            continue
        out.append((m.group(1), dict(LABEL.findall(m.group(2) or "")), v))
    return out


def read_snap(path):
    if not os.path.exists(path):
        return []
    with open(path) as f:
        return parse_metrics(f.read().splitlines()[1:])


def total(samples, name, **want):
    return sum(v for n, l, v in samples if n == name and all(l.get(k) in (w if isinstance(w, (list, tuple, set)) else [w]) for k, w in want.items()))


def buckets(samples, name, **want):
    b = collections.defaultdict(float)
    for n, l, v in samples:
        if n == name + "_bucket" and all(l.get(k) in (w if isinstance(w, (list, tuple, set)) else [w]) for k, w in want.items()):
            b[float(l["le"])] += v
    return b


def quantile(q, start, end):
    """Prometheus's histogram_quantile over the bucket counts end minus start."""
    b = sorted((le, end.get(le, 0) - start.get(le, 0)) for le in end)
    if not b or b[-1][1] <= 0:
        return None
    rank = q * b[-1][1]
    prev_le, prev_c = 0.0, 0.0
    for le, c in b:
        if c >= rank:
            if math.isinf(le):
                return prev_le
            return prev_le + (le - prev_le) * (rank - prev_c) / max(c - prev_c, 1e-12)
        prev_le, prev_c = le, c
    return prev_le


def increase(values):
    """A counter's rise over a series of samples, a fall counting as a reset to zero."""
    return sum(b - a if b >= a else b for a, b in zip(values, values[1:]))


def fmt(v, digits=1, unit=""):
    if v is None:
        return "n/a"
    if isinstance(v, float):
        return f"{v:.{digits}f}{unit}"
    return f"{v}{unit}"


class Run:
    def __init__(self, path, user):
        self.path = path
        self.meta = json.load(open(os.path.join(path, "meta.json")))
        self.phases = [json.loads(l) for l in open(os.path.join(path, "phases.jsonl"))]
        for p in self.phases:
            p["t0"], p["t1"] = ts(p["start"]), ts(p["end"])
        self.audit = self.read_audit(user)
        self.host = self.read_csv("host.csv")
        self.probe = self.read_csv("probe.csv")
        self.containers = self.read_containers()
        self.ctrl = self.read_controller()

    def read_audit(self, user):
        out = []
        path = os.path.join(self.path, "audit.log")
        if not os.path.exists(path):
            return out
        with open(path) as f:
            for line in f:
                try:
                    e = json.loads(line)
                except json.JSONDecodeError:
                    continue
                if e.get("stage") != "ResponseComplete" or e.get("user", {}).get("username") != user:
                    continue
                o = e.get("objectRef", {})
                m = MANAGER.search(e.get("requestURI", ""))
                writer = m.group(1) if m else ""
                if not writer and o.get("resource") == "nodes" and e["verb"] == "patch":
                    writer = "modelwarm-placement"  # the warming taint's JSON patch
                out.append((ts(e["stageTimestamp"]), e["verb"], o.get("resource", ""), o.get("subresource", ""), o.get("name", ""),
                            e.get("responseStatus", {}).get("code", 0), ts(e["requestReceivedTimestamp"]), writer))
        return out

    def read_csv(self, name):
        path = os.path.join(self.path, name)
        if not os.path.exists(path):
            return []
        with open(path) as f:
            head = f.readline().strip().split(",")
            return [dict(zip(head, map(float, l.strip().split(",")))) for l in f if l.strip()]

    def read_containers(self):
        rows = []
        path = os.path.join(self.path, "containers.jsonl")
        if os.path.exists(path):
            for line in open(path):
                d = json.loads(line)
                rows.append((d["t"], {(c[0], c[1]): (float(c[2] or 0), float(c[3] or 0)) for c in d["c"]}))
        return rows

    def read_controller(self):
        """Samples of each controller pod's metrics: (t, pod, samples)."""
        out, cur, lines = [], None, []
        path = os.path.join(self.path, "controller-metrics.txt")
        if not os.path.exists(path):
            return out
        for line in open(path):
            if line.startswith("# t="):
                if cur:
                    out.append((cur[0], cur[1], parse_metrics(lines)))
                t, pod = line[4:].split(" pod=")
                cur, lines = (float(t), pod.strip()), []
            else:
                lines.append(line)
        if cur:
            out.append((cur[0], cur[1], parse_metrics(lines)))
        return out

    def window(self, rows, p, key=lambda r: r[0]):
        return [r for r in rows if p["t0"] <= key(r) <= p["t1"]]

    def writes(self, p):
        ev = self.window(self.audit, p)
        w = [e for e in ev if e[1] in WRITES]
        lease = [e for e in w if e[2] == "leases"]
        node_patch = collections.Counter(e[4] for e in w if e[2] == "nodes" and e[1] == "patch" and not e[3])
        by = collections.Counter(f"{e[1]} {e[2]}{'/' + e[3] if e[3] else ''}" for e in w if e[2] != "leases")
        return {"all": len(w), "lease": len(lease), "by": by, "node_patch": node_patch, "throttled": sum(1 for e in ev if e[5] == 429),
                "errors": sum(1 for e in w if e[5] >= 400 and e[5] != 404 and e[5] != 409),
                **self.write_timing([e for e in w if e[2] != "leases"], p["t1"] - p["t0"]),
                "placement": self.serial([e for e in w if e[7] == "modelwarm-placement"])}

    @staticmethod
    def serial(w):
        """Placement's writes, which one reconcile sends one after another: their count, the API server's time over
        them, and the time placement spent writing, the writes and the gaps of under 2 s between them."""
        if not w:
            return {}
        spans = sorted((e[6], e[0]) for e in w)
        writing, start, end = 0.0, *spans[0]
        for s0, e0 in spans[1:]:
            if s0 - end > 2:
                writing += end - start
                start = s0
            end = max(end, e0)
        writing += end - start
        return {"n": len(w), "server_s": sum(e[0] - e[6] for e in w), "writing_s": writing}

    @staticmethod
    def write_timing(w, secs):
        """How long the API server took over each controller write, from its receipt to its response, and how the
        writes overlapped: busy is the share of the phase with at least one write in flight, and in_flight the mean
        number in flight over that time. A controller that waits for each write before the next has in_flight 1."""
        if not w:
            return {}
        lat = sorted(e[0] - e[6] for e in w)
        spans = sorted((e[6], e[0]) for e in w)
        union, cur_s, cur_e = 0.0, *spans[0]
        for s0, e0 in spans[1:]:
            if s0 > cur_e:
                union += cur_e - cur_s
                cur_s, cur_e = s0, e0
            else:
                cur_e = max(cur_e, e0)
        union += cur_e - cur_s
        q = lambda f: lat[min(len(lat) - 1, int(f * len(lat)))]
        return {"lat_p50": q(0.5), "lat_p99": q(0.99), "lat_sum": sum(lat), "busy": union / secs if secs else None,
                "in_flight": sum(lat) / union if union else None}

    def host_stats(self, p):
        rows = [r for r in self.host if p["t0"] <= r["t"] <= p["t1"]]
        if len(rows) < 2:
            return {}
        busy = [r["cpu_busy_pct"] for r in rows[1:]]
        rate = collections.defaultdict(list)
        for a, b in zip(rows, rows[1:]):
            dt = b["t"] - a["t"]
            for k in ("node_label_updates", "node_taint_updates", "node_other_updates", "node_adds", "node_deletes", "agent_writes"):
                rate[k].append((b[k] - a[k]) / dt)
            rate["mw"].append((b["node_label_updates"] - a["node_label_updates"] + b["node_taint_updates"] - a["node_taint_updates"]) / dt)
            rate["all"].append(sum(b[k] - a[k] for k in ("node_label_updates", "node_taint_updates", "node_other_updates", "node_adds", "node_deletes")) / dt)
        span = rows[-1]["t"] - rows[0]["t"]
        return {
            "busy_mean": sum(busy) / len(busy), "busy_max": max(busy), "load_max": max(r["load1"] for r in rows),
            "mem_min": min(r["mem_avail_mb"] for r in rows),
            "harness_cores": (rows[-1]["harness_cpu_s"] - rows[0]["harness_cpu_s"]) / span,
            **self.cpu_split(rows[1:], (rows[-1]["harness_cpu_s"] - rows[0]["harness_cpu_s"]) / span),
            "node_ev_mean": sum(rate["all"]) / len(rate["all"]), "node_ev_max": max(rate["all"]),
            "node_mw_mean": sum(rate["mw"]) / len(rate["mw"]), "node_mw_max": max(rate["mw"]),
            "node_mw_total": rows[-1]["node_label_updates"] - rows[0]["node_label_updates"] + rows[-1]["node_taint_updates"] - rows[0]["node_taint_updates"],
            "agent_writes_mean": sum(rate["agent_writes"]) / len(rate["agent_writes"]), "agent_writes_max": max(rate["agent_writes"]),
        }

    def probe_stats(self, p):
        """The probe's write latency over the phase: a fixed small write a second, so its rise is the cluster's load."""
        ms = sorted(r["ms"] for r in self.probe if p["t0"] <= r["t"] <= p["t1"] and r["ok"])
        if not ms:
            return {}
        q = lambda f: ms[min(len(ms) - 1, int(f * len(ms)))]
        return {"p50": q(0.5), "p99": q(0.99), "n": len(ms)}

    def cpu_split(self, rows, harness):
        """The host's busy CPU in cores, split into the kind node (API server, etcd, KWOK, controller), the harness, and
        the rest, which is the host's other tenants; and the share of time tasks waited for a CPU."""
        if "kind_cpu_cores" not in rows[0]:
            return {}
        cpus = self.meta.get("cpus") or os.cpu_count()
        busy = sum(r["cpu_busy_pct"] for r in rows) / len(rows) * cpus / 100
        kind = sum(r["kind_cpu_cores"] for r in rows) / len(rows)
        return {"cpus": cpus, "busy_cores": busy, "kind_cores": kind, "other_cores": max(busy - kind - harness, 0),
                "host_wait": sum(r["host_cpu_wait_pct"] for r in rows) / len(rows),
                "kind_wait": sum(r["kind_cpu_wait_pct"] for r in rows) / len(rows),
                "kind_wait_all": sum(r["kind_cpu_wait_all_pct"] for r in rows) / len(rows)}

    def container_stats(self, p, match):
        """CPU in cores, the mean over the phase and the most in one 5 s sample, and the most working-set memory, of the
        containers whose (pod, container) match."""
        rows = [r for r in self.containers if p["t0"] <= r[0] <= p["t1"]]
        per = collections.defaultdict(list)
        for t, cs in rows:
            for k, v in cs.items():
                if match(*k):
                    per[k].append((t, *v))
        out = {}
        for k, s in per.items():
            rates = [(b[1] - a[1]) / 1e9 / (b[0] - a[0]) for a, b in zip(s, s[1:]) if b[0] > a[0] and b[1] >= a[1]]
            mean = increase([x[1] for x in s]) / 1e9 / (s[-1][0] - s[0][0]) if len(s) > 1 and s[-1][0] > s[0][0] else None
            out[k] = {"mean": mean, "max": max(rates) if rates else None, "mem_max": max(x[2] for x in s)}
        return out

    def controller_stats(self, p):
        """Counters of each controller pod over the phase. A container restart resets them, so each is the sum of its
        rises between samples, a fall counting as a reset to zero."""
        rows = [r for r in self.ctrl if p["t0"] <= r[0] <= p["t1"]]
        by_pod = collections.defaultdict(list)
        for t, pod, s in rows:
            by_pod[pod].append((t, s))
        out = {"reconciles": 0, "rest_writes": 0, "heap_max": 0, "rss_max": 0}
        end_b = collections.Counter()
        for pod, s in by_pod.items():
            out["heap_max"] = max([out["heap_max"]] + [total(x, "go_memstats_heap_inuse_bytes") for _, x in s])
            out["rss_max"] = max([out["rss_max"]] + [total(x, "process_resident_memory_bytes") for _, x in s])
            out["reconciles"] += increase([total(x, "controller_runtime_reconcile_total", controller="placement") for _, x in s])
            out["rest_writes"] += increase([total(x, "rest_client_requests_total", method=["POST", "PUT", "PATCH", "DELETE"]) for _, x in s])
            series = [buckets(x, "controller_runtime_reconcile_time_seconds", controller="placement") for _, x in s]
            for le in set().union(*series):
                end_b[le] += increase([b.get(le, 0) for b in series])
        out["reconcile_p50"], out["reconcile_p99"] = quantile(0.5, {}, end_b), quantile(0.99, {}, end_b)
        out["reconcile_max_le"] = max((le for le in end_b if end_b[le] > 0 and not math.isinf(le)), default=None)
        return out

    def snaps(self, p):
        a0, a1 = (read_snap(os.path.join(self.path, "snaps", f"{p['name']}-{x}-apiserver.txt")) for x in ("start", "end"))
        e0, e1 = (read_snap(os.path.join(self.path, "snaps", f"{p['name']}-{x}-etcd.txt")) for x in ("start", "end"))
        if not a1:
            a0 = []  # a run stopped mid-phase takes no end snapshot
        if not e1:
            e0 = []
        mut = ["POST", "PUT", "PATCH", "DELETE", "APPLY"]
        dur = "apiserver_request_duration_seconds"
        secs = p["t1"] - p["t0"]
        return {
            "mut_p99": quantile(0.99, buckets(a0, dur, verb=mut), buckets(a1, dur, verb=mut)),
            "nc_status_p99": quantile(0.99, buckets(a0, dur, verb="PATCH", resource="nodecaches", subresource="status"),
                                      buckets(a1, dur, verb="PATCH", resource="nodecaches", subresource="status")),
            "node_patch_p99": quantile(0.99, buckets(a0, dur, verb=["PATCH", "APPLY"], resource="nodes", subresource=""),
                                       buckets(a1, dur, verb=["PATCH", "APPLY"], resource="nodes", subresource="")),
            "read_p99": quantile(0.99, buckets(a0, dur, verb=["GET", "LIST"]), buckets(a1, dur, verb=["GET", "LIST"])),
            "fsync_p99": quantile(0.99, buckets(e0, "etcd_disk_wal_fsync_duration_seconds"), buckets(e1, "etcd_disk_wal_fsync_duration_seconds")),
            "commit_p99": quantile(0.99, buckets(e0, "etcd_disk_backend_commit_duration_seconds"), buckets(e1, "etcd_disk_backend_commit_duration_seconds")),
            "apf_rejected": total(a1, "apiserver_flowcontrol_rejected_requests_total") - total(a0, "apiserver_flowcontrol_rejected_requests_total"),
            "node_watch_events_per_s": (total(a1, "apiserver_watch_events_total", resource="nodes") - total(a0, "apiserver_watch_events_total", resource="nodes")) / secs if secs and a1 else None,
        }


def main():
    run = Run(sys.argv[1], sys.argv[2])
    m = run.meta
    per_pool = m["caches_per_pool"]
    print(f"# Scale run: {m['nodes']} nodes, {m['pools']} pools, {m['pools'] * per_pool} caches\n")
    print(f"Simulated fetch {m['fetch_s']} s, agents read revisions by name: {m['agent_gets']}, nodes padded to a GPU node's size: {m['pad_nodes']}.\n")
    machine = os.path.join(run.path, "machine.txt")
    if os.path.exists(machine):
        print("```\n" + open(machine).read().strip() + "\n```\n")

    print("## Phases\n")
    print("| phase | outcome | s | converged s | wave | MW writes (/s), w/o leases | lease writes | Node patches per node: max, mean | Node events/s: all mean, max; MW mean, max | placement reconciles, p50, p99 s | leader CPU cores mean, max | controller RSS max MiB | apiserver mutating p99 s | etcd fsync p99 ms | host CPU % mean, max | 429s, APF rejected | placement writes, ms each | probe write p50 ms | kind node CPU cores, waiting for CPU % |")
    print("|" + "---|" * 19)
    details = []
    for p in run.phases:
        w = run.writes(p)
        hs = run.host_stats(p)
        cs = run.controller_stats(p)
        sn = run.snaps(p)
        ct = run.container_stats(p, lambda pod, c: c == "controller" and pod.startswith("modelwarm-controller"))
        secs = p["t1"] - p["t0"]
        nonlease = w["all"] - w["lease"]
        np_ = w["node_patch"]
        npmax = max(np_.values()) if np_ else 0
        npmean = sum(np_.values()) / m["nodes"] if np_ else 0
        lead = max(ct.values(), key=lambda x: x["mean"] or 0) if ct else {}
        notes = p.get("notes", {})
        pl = w["placement"]
        print(f"| {p['name']} | {p['outcome']} | {secs:.0f} | {fmt(notes.get('converged_s'))} | {notes.get('wave', '')} "
              f"| {nonlease} ({nonlease / secs:.2f}) | {w['lease']} | {npmax}, {npmean:.2f} "
              f"| {fmt(hs.get('node_ev_mean'))}, {fmt(hs.get('node_ev_max'))}; {fmt(hs.get('node_mw_mean'))}, {fmt(hs.get('node_mw_max'))} "
              f"| {cs['reconciles']:.0f}, {fmt(cs['reconcile_p50'], 2)}, {fmt(cs['reconcile_p99'], 2)} "
              f"| {fmt(lead.get('mean'), 2)}, {fmt(lead.get('max'), 2)} | {max((x['mem_max'] for x in ct.values()), default=0) / 2**20:.0f} "
              f"| {fmt(sn['mut_p99'], 3)} | {fmt(sn['fsync_p99'] * 1000 if sn['fsync_p99'] is not None else None)} "
              f"| {fmt(hs.get('busy_mean'), 0)}, {fmt(hs.get('busy_max'), 0)} | {w['throttled']}, {sn['apf_rejected']:.0f} "
              f"| {pl['n'] if pl else 0}, {fmt(1000 * pl['writing_s'] / pl['n'] if pl else None, 0)} | {fmt(run.probe_stats(p).get('p50'), 0)} "
              f"| {fmt(hs.get('kind_cores'), 2)}, {fmt(hs.get('kind_wait'), 0)} |")
        details.append((p, w, hs, cs, sn))

    print("\n## Marks\n")
    steady = next((p for p in run.phases if p["name"] == "steady"), None)
    if steady:
        w = run.writes(steady)
        secs = steady["t1"] - steady["t0"]
        q = w["all"] / secs
        print(f"- Steady state, {secs:.0f} s with no change: {w['all']} writes, {q:.2f} QPS, of which {w['lease']} Lease renewals; mark at most 5 QPS: {'pass' if q <= 5 else 'MISS'}")
    for name in ("initial-wide", "wave-replace-wide", "initial", "wave-replace", "wave-0005-wide", "wave-0005-batched-wide", "wave-0005"):
        p = next((x for x in run.phases if x["name"] == name), None)
        if p:
            c = p.get("notes", {}).get("converged_s")
            verdict = "n/a" if c is None else ("pass" if c <= 60 else "MISS")
            print(f"- Full convergence, {name} (wave {p.get('notes', {}).get('wave')}): {fmt(c)} s, outcome {p['outcome']}; mark at most 60 s: {verdict}")
    for name in ("wave-replace", "wave-replace-wide", "wave-0005-wide", "wave-0005-batched-wide", "wave-0005"):
        p = next((x for x in run.phases if x["name"] == name), None)
        if p:
            np_ = run.writes(p)["node_patch"]
            mx = max(np_.values()) if np_ else 0
            print(f"- Node patches in {name}: {sum(np_.values())} on {len(np_)} nodes, at most {mx} on one node, so {mx / per_pool:.2f} per node per revision change "
                  f"({per_pool} changes per node); mark at most 2: {'pass' if mx / per_pool <= 2 else 'MISS'}")

    print("\n## Detail\n")
    for p, w, hs, cs, sn in details:
        secs = p["t1"] - p["t0"]
        print(f"### {p['name']}\n")
        print(f"- writes by kind: {dict(w['by'].most_common())}")
        print(f"- controller's own count of its writes (rest_client_requests_total POST, PUT, PATCH, DELETE, leases included): {cs['rest_writes']:.0f}; audit log: {w['all']}")
        print(f"- write errors other than 404 and 409: {w['errors']}; 429s: {w['throttled']}")
        pl = w["placement"]
        if pl:
            print(f"- placement's writes: {pl['n']}, the API server's time over them {pl['server_s']:.0f} s, placement writing for {pl['writing_s']:.0f} s of the phase's {secs:.0f} s, "
                  f"{1000 * pl['writing_s'] / pl['n']:.0f} ms a write")
        if w.get("lat_p50") is not None:
            print(f"- each write as the API server timed it (audit, receipt to response): p50 {w['lat_p50'] * 1000:.0f} ms, p99 {w['lat_p99'] * 1000:.0f} ms, {w['lat_sum']:.0f} s in all; "
                  f"a write in flight {100 * w['busy']:.0f}% of the phase, {w['in_flight']:.2f} in flight on average while any was")
        print(f"- placement reconcile p50 {fmt(cs['reconcile_p50'], 3)} s, p99 {fmt(cs['reconcile_p99'], 3)} s, longest bucket {cs['reconcile_max_le']} s; heap in use max {cs['heap_max'] / 2**20:.0f} MiB, RSS max {cs['rss_max'] / 2**20:.0f} MiB")
        if hs:
            print(f"- Node events/s, as one watcher gets them: mean {hs['node_ev_mean']:.1f}, max {hs['node_ev_max']:.0f}; from ModelWarm (labels, taints): mean {hs['node_mw_mean']:.1f}, max {hs['node_mw_max']:.0f}, total {hs['node_mw_total']:.0f}; "
                  f"API server's watch events sent for nodes, all watchers: {fmt(sn['node_watch_events_per_s'])}/s")
            if "kind_cores" in hs:
                print(f"- host CPU, {hs['cpus']} cores: busy {hs['busy_cores']:.2f}, of which kind node {hs['kind_cores']:.2f}, harness {hs['harness_cores']:.2f}, other tenants {hs['other_cores']:.2f}; "
                      f"tasks waiting for a CPU (PSI some): host {hs['host_wait']:.0f}% of the time, kind node {hs['kind_wait']:.0f}%, every kind task at once {hs['kind_wait_all']:.0f}%")
            print(f"- agents' status writes/s: mean {hs['agent_writes_mean']:.1f}, max {hs['agent_writes_max']:.0f}; harness CPU {hs['harness_cores']:.2f} cores; host CPU busy mean {hs['busy_mean']:.0f}%, max {hs['busy_max']:.0f}%, load1 max {hs['load_max']:.1f}, memory available min {hs['mem_min']:.0f} MiB")
        pr = run.probe_stats(p)
        if pr:
            print(f"- probe, one small ConfigMap patch a second: p50 {pr['p50']:.0f} ms, p99 {pr['p99']:.0f} ms, {pr['n']} samples")
        cont = run.container_stats(p, lambda pod, c: c in ("kube-apiserver", "etcd", "kwok-controller", "controller", "kube-controller-manager", "hub"))
        parts = [f"{c}@{pod.split('-')[-1] if c == 'controller' else ''} {fmt(v['mean'], 2)}/{fmt(v['max'], 2)} cores, {v['mem_max'] / 2**20:.0f} MiB" for (pod, c), v in sorted(cont.items(), key=lambda kv: kv[0][1])]
        print(f"- containers, CPU mean/max and memory max: {'; '.join(parts)}")
        print(f"- API server p99: mutating {fmt(sn['mut_p99'], 3)} s, NodeCache status patches {fmt(sn['nc_status_p99'], 3)} s, Node patches {fmt(sn['node_patch_p99'], 3)} s, reads {fmt(sn['read_p99'], 3)} s; etcd fsync p99 {fmt(sn['fsync_p99'], 4)} s, commit p99 {fmt(sn['commit_p99'], 4)} s")
        if p.get("notes"):
            print(f"- notes: `{json.dumps(p['notes'], sort_keys=True)}`")
        print()


if __name__ == "__main__":
    main()
