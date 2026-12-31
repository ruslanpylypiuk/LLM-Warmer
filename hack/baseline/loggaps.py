"""Splits the part of a vLLM start that `mwctl coldstart` calls engine-other, from the engine's log.

usage: loggaps.py <log>...    prints the seconds from each log line below to the next, one row per log
"""
import datetime
import re
import sys

LINES = [
    ("inspect", "Resolved architecture"),  # from the banner: the model class inspection
    ("config", "Final IR op priority"),
    ("frontend", "numa_utils.py"),
    ("spawn", "Initializing a V1 LLM engine"),  # the engine core process starts and imports vLLM again
    ("engine", "init engine ("),
    ("serve", "Application startup complete"),
]
STAMP = re.compile(r"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{6})")

print("%-36s" % "log", *("%9s" % name for name, _ in LINES))
for path in sys.argv[1:]:
    with open(path, errors="replace") as f:
        lines = [(datetime.datetime.fromisoformat(m[1]), l) for l in f if (m := STAMP.match(l))]
    if not lines:
        print("%-36s no timestamps" % path)
        continue
    prev, row = lines[0][0], []
    for _, text in LINES:
        at = next((t for t, l in lines if t >= prev and text in l), None)
        row.append("%9s" % "-" if at is None else "%9.2f" % (at - prev).total_seconds())
        prev = at or prev
    print("%-36s" % path, *row)
