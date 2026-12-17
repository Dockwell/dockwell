# SPDX-License-Identifier: AGPL-3.0-only
"""Generate Docker json-file records and compressed rotations for the load stand."""
from datetime import datetime, timezone
import gzip
import json
from pathlib import Path
import shutil
import sys
import time

root = Path(sys.argv[1])
paths = []
for container in sys.argv[2:]:
    path = root / "containers" / container / (container + "-json.log")
    path.parent.mkdir(parents=True, exist_ok=True)
    path.touch()
    paths.append(path)
print(len(paths), flush=True)
n = 0
while True:
    if (root / "pause").exists():
        time.sleep(0.1)
        continue
    now = datetime.now(timezone.utc).isoformat()
    records = b"".join((json.dumps({"log": f"INFO {n + i} " + "x" * 480 + "\n",
                                    "time": now, "stream": "stdout"}) + "\n").encode()
                       for i in range(4))
    n += 4
    for path in paths:
        if path.stat().st_size > 512 * 1024:
            for index in range(3, 0, -1):
                old = Path(f"{path}.{index}.gz")
                if old.exists():
                    old.replace(f"{path}.{index + 1}.gz")
            rotated = path.rename(f"{path}.1")
            path.touch()
            with rotated.open("rb") as src, gzip.open(f"{path}.tmp", "wb", compresslevel=1) as dest:
                shutil.copyfileobj(src, dest)
            Path(f"{path}.tmp").replace(f"{path}.1.gz")
            rotated.unlink()
        with path.open("ab") as dest:
            dest.write(records)
    time.sleep(0.1)
