"""Append one durable JSON line per completed chunk, in recording order."""

import fcntl
import json
import os


def write_line(f, value):
    f.write(
        json.dumps(
            value, ensure_ascii=False, allow_nan=False, separators=(",", ":")
        ).encode()
        + b"\n"
    )
    f.flush()
    os.fsync(f.fileno())


def resume(f, header):
    fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
    f.seek(0)
    end = 0
    first = True
    while line := f.readline():
        if not line.endswith(b"\n"):
            if first:
                raise ValueError("Unrecognized partial file. Choose another output.")
            f.truncate(f.tell() - len(line))
            break
        item = json.loads(line)
        if first:
            if item != header:
                raise ValueError(
                    "Partial transcript belongs to different audio or settings. Choose another output."
                )
            first = False
        else:
            if item["start_ms"] != end or item["end_ms"] <= end:
                raise ValueError("Invalid checkpoint sequence")
            end = item["end_ms"]
    if first:
        write_line(f, header)
    return end
