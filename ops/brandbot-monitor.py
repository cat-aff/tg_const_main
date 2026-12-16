"""Publish aggregate host metrics without exposing the Docker socket to the API."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import time

STATUS = Path("/home/brandbot-infra/status/host.json")


def cpu_ticks():
    with open("/proc/stat") as source:
        ticks = list(map(int, source.readline().split()[1:9]))
    return sum(ticks), ticks[3] + ticks[4]


def backup():
    lines = subprocess.check_output([
        "systemctl", "show", "brandbot-backup.service", "-p", "Result",
        "-p", "ExecMainExitTimestampMonotonic", "-p", "ActiveState"
    ], text=True, timeout=5)
    values = dict(row.split("=", 1) for row in lines.splitlines())
    if values["ActiveState"] in ("activating", "active") and STATUS.exists():
        last = json.loads(STATUS.read_text())
        return last["backup"], last["backupOK"]
    stamp = int(values["ExecMainExitTimestampMonotonic"]) / 1_000_000
    at = int(time.time() - time.monotonic() + stamp) if stamp else 0
    return at, bool(at and values["Result"] == "success")


def main():
    total, idle = cpu_ticks()
    time.sleep(1)
    end, rest = cpu_ticks()
    mem = {line.split(":")[0]: int(line.split()[1])
           for line in Path("/proc/meminfo").read_text().splitlines()}
    disk = shutil.disk_usage("/")
    at, ok = backup()
    metrics = dict(date=int(time.time()), backup=at, backupOK=ok,
                   cpu=round(100 * (1 - (rest - idle) / max(1, end - total)), 1),
                   ram=round(100 * (1 - mem["MemAvailable"] / mem["MemTotal"]), 1),
                   disk=round(100 * disk.used / disk.total, 1),
                   free=round(disk.free / 2**30, 1))
    tmp = STATUS.with_suffix(".tmp")
    tmp.write_text(json.dumps(metrics))
    os.replace(tmp, STATUS)


if __name__ == "__main__":
    main()
