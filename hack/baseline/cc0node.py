#!/usr/bin/env python3
"""CC0 helpers that run on the GPU node, inside the cc0-tools pod (cc0.sh pipes this file to it).

  manifest DIR OUT            write {path: [type, size, mode, mtime_ns, sha256]} of everything under DIR to OUT
  summary MANIFEST            sizes, file counts and file types per subdirectory, three levels deep
  diff BEFORE AFTER           what AFTER adds or changes, split into what the stale rule ignores and what it does not
  copy SRC DST SYNC           copy SRC to DST with open modes and a sha256 of every file; SYNC is none, file or syncfs
  capture SRC DST SYNC        copy only the subtrees the agent captures: vllm/torch_compile_cache, vllm/modelinfos and triton
  seed SRC DST                copy SRC into an existing DST (a pod's emptyDir) with open modes, then write DST/.seeded
"""
import ctypes
import hashlib
import json
import os
import re
import shutil
import stat
import sys
import time
from collections import Counter, defaultdict

# vLLM's 10 hex, the 64 hex of the ahead-of-time directory, Triton's and Inductor's base32 keys, Inductor's 2 character shards.
HASHY = re.compile(r"^[0-9a-f]{10}$|^[0-9a-f]{64}$|^[A-Za-z2-7]{40,}$|^[a-z0-9]{2}$")
CAPTURED = ("vllm/torch_compile_cache", "vllm/modelinfos", "triton")


def kind(mode):
    for test, name in ((stat.S_ISDIR, "dir"), (stat.S_ISREG, "file"), (stat.S_ISLNK, "symlink"),
                       (stat.S_ISSOCK, "socket"), (stat.S_ISFIFO, "fifo"), (stat.S_ISCHR, "chardev"),
                       (stat.S_ISBLK, "blockdev")):
        if test(mode):
            return name
    return "other"


def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def manifest(root):
    out = {}
    for dirpath, dirnames, filenames in os.walk(root):
        for name in dirnames + filenames:
            p = os.path.join(dirpath, name)
            st = os.lstat(p)
            k = kind(st.st_mode)
            out[os.path.relpath(p, root)] = [k, st.st_size if k == "file" else 0, stat.S_IMODE(st.st_mode),
                                             st.st_mtime_ns, sha256(p) if k == "file" else None]
    return out


def ext(path):
    base = os.path.basename(path)
    if base.endswith(".lock"):
        return ".lock"
    if "." not in base:
        return "(none)"
    return "." + base.rsplit(".", 1)[1][:12]


def group(path, depth=6):
    # Collapse hash-named directories so runs with different hashes line up.
    parts = ["*" if HASHY.match(p) else p for p in path.split("/")[:-1]]
    return "/".join(parts[:depth]) or "."


def summary(m):
    files = {p: v for p, v in m.items() if v[0] == "file"}
    print("total: %d entries, %d files, %d non-empty, %d bytes (%.1f MiB), kinds %s" % (
        len(m), len(files), sum(1 for v in files.values() if v[1]), sum(v[1] for v in files.values()),
        sum(v[1] for v in files.values()) / 2**20, dict(Counter(v[0] for v in m.values()))))
    by = defaultdict(lambda: [0, 0, Counter()])
    for p, v in files.items():
        g = by[group(p)]
        g[0] += 1
        g[1] += v[1]
        g[2][ext(p)] += 1
    print("| subdirectory | files | bytes | types |")
    print("|---|---|---|---|")
    for g, (n, b, exts) in sorted(by.items()):
        print("| `%s` | %d | %d | %s |" % (g, n, b, ", ".join("%s %d" % e for e in exts.most_common())))


def diff(before, after):
    added = sorted(p for p in after if p not in before)
    changed = sorted(p for p in after if p in before and after[p][0] == "file" and after[p][4] != before[p][4])
    touched = sorted(p for p in after if p in before and after[p][0] == "file" and after[p][4] == before[p][4]
                     and after[p][3] != before[p][3])
    removed = sorted(p for p in before if p not in after)
    ignored, counts = [], []
    for p in added:
        k, size = after[p][0], after[p][1]
        (ignored if k == "dir" or (k == "file" and (size == 0 or p.endswith(".lock"))) else counts).append(p)
    print("added %d (stale rule ignores %d: dirs, empty files, *.lock; counts %d), content changed %d, "
          "mtime only %d, removed %d" % (len(added), len(ignored), len(counts), len(changed), len(touched), len(removed)))
    for title, paths, src in (("counts as new", counts, after), ("changed", changed, after),
                              ("ignored", ignored, after), ("removed", removed, before)):
        for p in paths[:40]:
            print("  %s: %s %s %d" % (title, p, src[p][0], src[p][1]))
        if len(paths) > 40:
            print("  %s: ... %d more" % (title, len(paths) - 40))


def open_copy(src, dst, sync):
    """The capture as decision 0003 designs it: hash each file while copying, open modes, then sync."""
    libc = ctypes.CDLL("libc.so.6", use_errno=True)
    t0 = time.monotonic()
    files = nbytes = 0
    dirs = []
    for dirpath, dirnames, filenames in os.walk(src):
        rel = os.path.relpath(dirpath, src)
        d = os.path.normpath(os.path.join(dst, rel))
        os.makedirs(d, exist_ok=True)
        os.chmod(d, 0o777)
        dirs.append(d)
        for name in filenames:
            s, t = os.path.join(dirpath, name), os.path.join(d, name)
            st = os.lstat(s)
            if not stat.S_ISREG(st.st_mode):
                raise SystemExit("refused: %s is a %s" % (s, kind(st.st_mode)))
            h = hashlib.sha256()
            with open(s, "rb") as fi, open(t, "wb") as fo:
                for chunk in iter(lambda: fi.read(1 << 20), b""):
                    h.update(chunk)
                    fo.write(chunk)
                if sync == "file":
                    fo.flush()
                    os.fsync(fo.fileno())
            os.chmod(t, 0o666 | (st.st_mode & 0o111))
            files += 1
            nbytes += st.st_size
    if sync == "file":
        for d in dirs:
            fd = os.open(d, os.O_RDONLY | os.O_DIRECTORY)
            os.fsync(fd)
            os.close(fd)
    elif sync == "syncfs":
        fd = os.open(dst, os.O_RDONLY | os.O_DIRECTORY)
        if libc.syncfs(fd) != 0:
            raise OSError(ctypes.get_errno(), "syncfs")
        os.close(fd)
    return files, nbytes, time.monotonic() - t0


def main():
    cmd, args = sys.argv[1], sys.argv[2:]
    if cmd == "manifest":
        m = manifest(args[0])
        os.makedirs(os.path.dirname(args[1]), exist_ok=True)
        with open(args[1], "w") as f:
            json.dump(m, f, indent=0, sort_keys=True)
        summary(m)
    elif cmd == "summary":
        summary(json.load(open(args[0])))
    elif cmd == "diff":
        diff(json.load(open(args[0])), json.load(open(args[1])))
    elif cmd == "copy":
        shutil.rmtree(args[1], ignore_errors=True)
        files, nbytes, secs = open_copy(args[0], args[1], args[2])
        print("copy sync=%s files=%d bytes=%d seconds=%.3f" % (args[2], files, nbytes, secs))
    elif cmd == "capture":
        # The agent takes these subtrees of the cache root and nothing else.
        shutil.rmtree(args[1], ignore_errors=True)
        total = [0, 0, 0.0]
        for sub in CAPTURED:
            if os.path.isdir(os.path.join(args[0], sub)):
                r = open_copy(os.path.join(args[0], sub), os.path.join(args[1], sub), args[2])
                total = [a + b for a, b in zip(total, r)]
        print("capture sync=%s files=%d bytes=%d seconds=%.3f" % (args[2], *total))
    elif cmd == "seed":
        files, nbytes, secs = open_copy(args[0], args[1], "syncfs")
        open(os.path.join(args[1], ".seeded"), "w").close()
        print("seeded files=%d bytes=%d seconds=%.3f" % (files, nbytes, secs))
    else:
        raise SystemExit(__doc__)


if __name__ == "__main__":
    main()
