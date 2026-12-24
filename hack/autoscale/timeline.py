"""Records and checks what happens to Karpenter's nodes and the test's pods, for hack/autoscale/run.sh.

watch LOG NAMESPACE: appends one JSON line per watch event of the nodes of NodePool gpu, of their NodeClaims, and of
the pods in NAMESPACE, each stamped with the time it arrived, until killed.
check LOG: fails unless every gpu node had Karpenter's unregistered taint or the warming taint from its first event
until the warming taint went, never got it back, was marked initialized only once it was gone, and every pod bound to
such a node was bound after the node lost the taint.
show LOG: prints the events of each node and pod, in seconds from the first event.
"""

import json
import os
import signal
import subprocess
import sys
import threading
import time

UNREGISTERED = "karpenter.sh/unregistered"
WARMING = "modelwarm.io/warming"
INITIALIZED = "karpenter.sh/initialized"

lock = threading.Lock()


def follow(path, out, shape):
    while True:
        proc = subprocess.Popen(["kubectl", "get", "--raw", path + "watch=true"], stdout=subprocess.PIPE, text=True)
        for line in proc.stdout:
            ev = json.loads(line)
            row = {"t": round(time.time(), 3), "type": ev["type"], **shape(ev["object"])}
            with lock:
                out.write(json.dumps(row) + "\n")
                out.flush()
        proc.wait()
        time.sleep(1)


def node(o):
    labels = o["metadata"].get("labels", {})
    return {
        "kind": "Node",
        "name": o["metadata"]["name"],
        "taints": sorted(t["key"] for t in o.get("spec", {}).get("taints", [])),
        "initialized": labels.get(INITIALIZED) == "true",
    }


def nodeclaim(o):
    conds = {c["type"]: c["status"] + "/" + c.get("reason", "") for c in o.get("status", {}).get("conditions", [])}
    return {
        "kind": "NodeClaim",
        "name": o["metadata"]["name"],
        "node": o.get("status", {}).get("nodeName", ""),
        "initialized": conds.get("Initialized", ""),
        "deleting": "deletionTimestamp" in o["metadata"],
    }


def pod(o):
    return {
        "kind": "Pod",
        "name": o["metadata"]["name"],
        "node": o["spec"].get("nodeName", ""),
        "phase": o.get("status", {}).get("phase", ""),
    }


def watch(log, ns):
    signal.signal(signal.SIGTERM, lambda *_: os.killpg(0, signal.SIGKILL))
    os.setpgrp()
    with open(log, "a") as out:
        for args in (
            ("/api/v1/nodes?labelSelector=karpenter.sh%2Fnodepool%3Dgpu&", node),
            ("/apis/karpenter.sh/v1/nodeclaims?labelSelector=karpenter.sh%2Fnodepool%3Dgpu&", nodeclaim),
            (f"/api/v1/namespaces/{ns}/pods?", pod),
        ):
            threading.Thread(target=follow, args=(args[0], out, args[1]), daemon=True).start()
        while True:
            time.sleep(3600)


def rows(log):
    with open(log) as f:
        return [json.loads(line) for line in f]


def check(log):
    events = rows(log)
    warming, untainted = set(), {}  # untainted: when each node's warming taint went
    bad = []
    for e in (e for e in events if e["kind"] == "Node" and e["type"] != "DELETED"):
        n, taints = e["name"], e["taints"]
        if n in untainted:
            if WARMING in taints:
                bad.append(f"{n} got the warming taint back at {e['t']}")
        elif WARMING in taints:
            warming.add(n)
            if e["initialized"]:
                bad.append(f"{n} was initialized while it had the warming taint, at {e['t']}")
        elif n in warming:
            untainted[n] = e["t"]
        elif UNREGISTERED not in taints:
            bad.append(f"{n} had neither {UNREGISTERED} nor {WARMING} at {e['t']}: {taints}")
    bound = {}
    for e in (e for e in events if e["kind"] == "Pod" and e["node"]):
        bound.setdefault(e["name"], e)
    for p, e in bound.items():
        n = e["node"]
        if not any(x["kind"] == "Node" and x["name"] == n for x in events):
            continue
        if n not in untainted:
            bad.append(f"pod {p} was bound to {n}, which never lost the warming taint")
        elif e["t"] < untainted[n]:
            bad.append(f"pod {p} was bound to {n} at {e['t']}, before the warming taint went at {untainted[n]}")
    for b in bad:
        print("FAIL:", b)
    nodes = {e["name"] for e in events if e["kind"] == "Node"}
    print(f"{len(nodes)} gpu nodes and {len(bound)} bound pods checked: no gap" if not bad else f"{len(bad)} gaps")
    sys.exit(1 if bad else 0)


def show(log):
    events = rows(log)
    t0 = events[0]["t"] if events else 0
    last = {}
    for e in events:
        key = (e["kind"], e["name"])
        state = {k: v for k, v in e.items() if k not in ("t", "type")}
        if last.get(key) == state and e["type"] == "MODIFIED":
            continue
        last[key] = state
        detail = " ".join(f"{k}={v}" for k, v in state.items() if k not in ("kind", "name"))
        print(f"{e['t'] - t0:8.1f}s {e['type']:8} {e['kind']:9} {e['name']} {detail}")


if __name__ == "__main__":
    {"watch": lambda: watch(sys.argv[2], sys.argv[3]), "check": lambda: check(sys.argv[2]), "show": lambda: show(sys.argv[2])}[sys.argv[1]]()
