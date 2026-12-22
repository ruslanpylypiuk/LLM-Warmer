#!/usr/bin/env python3
"""IW0 helper: which pages of an image's files are in the page cache, walked as decision 0004's image reader walks.

  scan ROOT [PROFILE]     walk ROOT, write the resident pages of each file to PROFILE, and print what the walk met
                          and what is resident, by top directory
  pages ROOT PATH...      resident and total pages of each file, PATH relative to ROOT
  read ROOT PROFILE       read the pages a profile lists, 16 files at a time, and say how much and when
  share ROOT PROFILE      how much of what a profile lists is resident now

Every name below ROOT is opened relative to its directory, without following a symbolic link and without blocking,
and its type is checked on the open descriptor. Only directories and regular files are opened; the rest is counted.
A file that root does not own is counted and skipped: without CAP_FOWNER, mincore calls every page of it resident.
A profile line is the file's resident page ranges, end-exclusive, a tab and its path: "0-12,40-41\tusr/lib/libz.so.1".
"""
import ctypes
import ctypes.util
import mmap
import os
import re
import stat
import sys
import time
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone

PAGE = os.sysconf("SC_PAGE_SIZE")
MAX_FILES = 1_000_000
THREADS = 16
DIR = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC
FILE = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC
LOW_BIT = bytes(b & 1 for b in range(256))

libc = ctypes.CDLL(ctypes.util.find_library("c") or "libc.so.6", use_errno=True)
libc.mmap.restype = ctypes.c_void_p
libc.mmap.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int, ctypes.c_int, ctypes.c_int, ctypes.c_long]
libc.munmap.argtypes = [ctypes.c_void_p, ctypes.c_size_t]
libc.mincore.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_char_p]
MAP_FAILED = ctypes.c_void_p(-1).value


def now():
    return datetime.now(timezone.utc).isoformat(timespec="milliseconds")


def gib(n):
    return "%.2f GiB" % (n / 2**30) if n >= 2**30 else "%.1f MiB" % (n / 2**20)


def resident(fd, size):
    """One byte per page of the open file, 1 where the page is in the page cache. Maps the file and reads nothing."""
    pages = (size + PAGE - 1) // PAGE
    if not pages:
        return b""
    addr = libc.mmap(None, size, mmap.PROT_READ, mmap.MAP_SHARED, fd, 0)
    if addr in (None, MAP_FAILED):
        raise OSError(ctypes.get_errno(), "mmap")
    try:
        vec = ctypes.create_string_buffer(pages)
        if libc.mincore(addr, size, vec) != 0:
            raise OSError(ctypes.get_errno(), "mincore")
        return vec.raw[:pages].translate(LOW_BIT)
    finally:
        libc.munmap(addr, size)


def runs(vec):
    return [(m.start(), m.end()) for m in re.finditer(b"\x01+", vec)]


def open_root(root):
    return os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_CLOEXEC)


def open_beneath(root_fd, path):
    """Opens the regular file at path below root_fd one name at a time, or raises OSError."""
    names = path.split("/")
    if any(n in ("", ".", "..") for n in names):
        raise OSError("refused path %r" % path)
    fd = os.dup(root_fd)
    try:
        for n in names[:-1]:
            nxt = os.open(n, DIR, dir_fd=fd)
            os.close(fd)
            fd = nxt
        f = os.open(names[-1], FILE, dir_fd=fd)
    finally:
        os.close(fd)
    if not stat.S_ISREG(os.fstat(f).st_mode):
        os.close(f)
        raise OSError("not a regular file: %s" % path)
    return f


def walk(root, on_file):
    """Calls on_file(path, fd, st) for every regular file root owns below root, and returns what the walk met."""
    seen = Counter()

    def visit(dfd, rel):
        try:
            names = sorted(os.listdir(dfd))
        except OSError:
            seen["unreadable dirs"] += 1
            return
        for name in names:
            path = rel + name
            try:
                st = os.stat(name, dir_fd=dfd, follow_symlinks=False)
            except OSError:
                seen["unreadable"] += 1
                continue
            if stat.S_ISDIR(st.st_mode):
                seen["dirs"] += 1
                try:
                    fd = os.open(name, DIR, dir_fd=dfd)
                except OSError:
                    seen["unreadable dirs"] += 1
                    continue
                try:
                    visit(fd, path + "/")
                finally:
                    os.close(fd)
            elif stat.S_ISREG(st.st_mode):
                if st.st_uid != 0:
                    seen["files not owned by root"] += 1
                    seen["bytes not owned by root"] += st.st_size
                    continue
                if seen["files"] >= MAX_FILES:
                    seen["files past the limit"] += 1
                    continue
                try:
                    fd = os.open(name, FILE, dir_fd=dfd)
                except OSError:
                    seen["unreadable files"] += 1
                    continue
                try:
                    fst = os.fstat(fd)
                    if not stat.S_ISREG(fst.st_mode) or fst.st_uid != 0:
                        seen["changed during the walk"] += 1
                        continue
                    seen["files"] += 1
                    seen["bytes"] += fst.st_size
                    on_file(path, fd, fst)
                finally:
                    os.close(fd)
            elif stat.S_ISLNK(st.st_mode):
                seen["symlinks"] += 1
            else:
                seen["other"] += 1

    fd = open_root(root)
    try:
        visit(fd, "")
    finally:
        os.close(fd)
    return seen


def group(path, depth):
    return "/".join(path.split("/")[:-1][:depth]) or "."


def scan(root, profile=None):
    by1, by6 = defaultdict(Counter), defaultdict(Counter)
    lines = []

    def on_file(path, fd, st):
        vec = resident(fd, st.st_size)
        pages = vec.count(1)
        for g in (by1[group(path, 1)], by6[group(path, 6)]):
            g["files"] += 1
            g["bytes"] += st.st_size
            if pages:
                g["resident files"] += 1
                g["resident bytes"] += min(pages * PAGE, st.st_size)
        if pages:
            if "\t" in path or "\n" in path:
                by1["."]["names with a tab or newline, left out"] += 1
                return
            ranges = ",".join("%d-%d" % r for r in runs(vec))
            lines.append(ranges.encode() + b"\t" + os.fsencode(path) + b"\n")

    t0 = time.monotonic()
    seen = walk(root, on_file)
    secs = time.monotonic() - t0
    if profile:
        with open(profile, "wb") as f:
            f.writelines(lines)
    res = sum(g["resident bytes"] for g in by1.values())
    res_files = sum(g["resident files"] for g in by1.values())
    print("walked %s in %.1f s: %d files, %s, in %d directories" % (root, secs, seen["files"], gib(seen["bytes"]), seen["dirs"]))
    print("skipped: %d files not owned by root (%s), %d symlinks, %d other, %d unreadable, %d unreadable files, "
          "%d unreadable dirs, %d changed, %d past the limit of %d files" % (
              seen["files not owned by root"], gib(seen["bytes not owned by root"]), seen["symlinks"], seen["other"],
              seen["unreadable"], seen["unreadable files"], seen["unreadable dirs"], seen["changed during the walk"],
              seen["files past the limit"], MAX_FILES))
    print("resident: %d files, %s (%.1f%% of the bytes)%s" % (
        res_files, gib(res), 100.0 * res / max(seen["bytes"], 1),
        ", profile %s: %d lines, %d bytes" % (profile, len(lines), sum(map(len, lines))) if profile else ""))
    for title, by, top in (("top directory", by1, None), ("directory, 6 levels, by resident bytes", by6, 30)):
        rows = sorted(by.items(), key=lambda kv: -kv[1]["resident bytes"])[:top] if top else sorted(by.items())
        print("\n| %s | files | bytes | resident files | resident bytes |" % title)
        print("|---|---|---|---|---|")
        for g, c in rows:
            if c["files"]:
                print("| `%s` | %d | %d | %d | %d |" % (g, c["files"], c["bytes"], c["resident files"], c["resident bytes"]))


def pages(root, paths):
    rfd = open_root(root)
    for p in paths:
        try:
            fd = open_beneath(rfd, p)
        except OSError as e:
            print("%s: %s" % (p, e))
            continue
        try:
            st = os.fstat(fd)
            vec = resident(fd, st.st_size)
            print("%d of %d pages resident, uid %d, %s" % (vec.count(1), len(vec), st.st_uid, p))
        finally:
            os.close(fd)


def load(profile):
    out = []
    with open(profile, "rb") as f:
        for line in f:
            ranges, path = line.rstrip(b"\n").split(b"\t", 1)
            out.append((os.fsdecode(path), [tuple(map(int, r.split(b"-"))) for r in ranges.split(b",")]))
    return out


def meminfo(key):
    with open("/proc/meminfo") as f:
        for line in f:
            if line.startswith(key + ":"):
                return int(line.split()[1]) * 1024
    return -1


def read(root, profile):
    entries = load(profile)
    rfd = open_root(root)
    refused = Counter()

    def one(entry):
        path, ranges = entry
        try:
            fd = open_beneath(rfd, path)
        except OSError:
            refused["files"] += 1
            return 0
        n = 0
        try:
            for a, b in ranges:
                off, end = a * PAGE, b * PAGE
                while off < end:
                    chunk = os.pread(fd, min(1 << 20, end - off), off)
                    if not chunk:
                        break
                    off += len(chunk)
                    n += len(chunk)
        finally:
            os.close(fd)
        return n

    avail, start, t0 = meminfo("MemAvailable"), now(), time.monotonic()
    with ThreadPoolExecutor(THREADS) as ex:
        total = sum(ex.map(one, entries))
    print("read %d files of %s, %s, in %.2f s, %d threads, from %s to %s; MemAvailable before %s; %d files refused" % (
        len(entries) - refused["files"], profile, gib(total), time.monotonic() - t0, THREADS, start, now(),
        gib(avail), refused["files"]))


def share(root, profile):
    rfd = open_root(root)
    listed = hit = full = some = missing = 0
    for path, ranges in load(profile):
        try:
            fd = open_beneath(rfd, path)
        except OSError:
            missing += 1
            continue
        try:
            vec = resident(fd, os.fstat(fd).st_size)
        finally:
            os.close(fd)
        want = sum(b - a for a, b in ranges)
        got = sum(vec[a:b].count(1) for a, b in ranges)
        listed += want
        hit += got
        full += got == want
        some += 0 < got < want
    print("%s at %s: %d of %d listed pages resident (%s of %s, %.1f%%); files: %d whole, %d in part, %d missing; "
          "MemAvailable %s" % (profile, now(), hit, listed, gib(hit * PAGE), gib(listed * PAGE),
                               100.0 * hit / max(listed, 1), full, some, missing, gib(meminfo("MemAvailable"))))


def main():
    if len(sys.argv) < 3:
        raise SystemExit(__doc__)
    cmd, root, args = sys.argv[1], sys.argv[2], sys.argv[3:]
    if cmd == "scan":
        scan(root, args[0] if args else None)
    elif cmd == "pages":
        pages(root, args)
    elif cmd == "read":
        read(root, args[0])
    elif cmd == "share":
        share(root, args[0])
    else:
        raise SystemExit(__doc__)


if __name__ == "__main__":
    main()
