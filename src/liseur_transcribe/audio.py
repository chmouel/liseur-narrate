import hashlib
import json
import subprocess

import numpy as np

from .engines import RATE

BYTES_PER_MS = RATE * 2 // 1000


def input_options(path):
    # Uploaded M4Bs must be self-contained. Never let a playlist select a
    # different demuxer or fetch another URL during probing or decoding.
    if path.suffix.lower() == ".m4b":
        return ["-f", "mov", "-protocol_whitelist", "file"]
    return []


def describe(path):
    probe = subprocess.run(
        [
            "ffprobe",
            "-v",
            "error",
            *input_options(path),
            "-show_entries",
            "format=duration:chapter=start_time,end_time:chapter_tags=title",
            "-of",
            "json",
            str(path.resolve()),
        ],
        check=True,
        stdout=subprocess.PIPE,
    )
    data = json.loads(probe.stdout)
    duration = round(1000 * float(data["format"]["duration"]))
    chapters = [
        {
            "title": c.get("tags", {}).get("title", ""),
            "start_ms": max(0, round(1000 * float(c["start_time"]))),
            "end_ms": min(duration, round(1000 * float(c["end_time"]))),
        }
        for c in data.get("chapters", [])
    ]
    chapters = [c for c in chapters if c["end_ms"] > c["start_ms"]]
    with path.open("rb") as f:
        digest = hashlib.file_digest(f, "sha256").hexdigest()
    return {"audio_sha256": digest, "chapters": chapters, "duration_ms": duration}


def cut(pcm):
    # Prefer the quietest 40 ms near the boundary, breaking ties towards the end.
    size = 40 * BYTES_PER_MS
    tail = np.frombuffer(pcm[-100 * size :], dtype="<i2").astype(np.float32)
    energy = np.square(tail.reshape(100, -1)).mean(axis=1)
    return len(pcm) - int(energy[::-1].argmin()) * size - size // 2


def chunks(path, start, seconds, chapters):
    limit = seconds * 1000
    boundaries = [c["end_ms"] for c in chapters]
    cmd = [
        "ffmpeg",
        "-nostdin",
        "-v",
        "error",
        "-xerror",
        "-ss",
        f"{start / 1000:.3f}",
        "-threads",
        "2",
        *input_options(path),
        "-i",
        str(path.resolve()),
        "-map",
        "0:a:0",
        "-ac",
        "1",
        "-ar",
        str(RATE),
        "-f",
        "s16le",
        "-",
    ]
    with subprocess.Popen(cmd, stdout=subprocess.PIPE, start_new_session=True) as proc:
        try:
            buf = b""
            while True:
                target = next(
                    (b - start for b in boundaries if 5000 <= b - start <= limit), limit
                )
                size = target * BYTES_PER_MS
                buf += proc.stdout.read(size + BYTES_PER_MS - len(buf))
                if not buf:
                    break
                n = min(size, len(buf))
                if len(buf) > size and start + target not in boundaries:
                    n = cut(buf[:size])
                end = start + (n + BYTES_PER_MS - 1) // BYTES_PER_MS
                yield start, end, buf[:n]
                start, buf = end, buf[n:]
            if proc.wait():
                raise RuntimeError("FFmpeg could not decode the recording")
        finally:
            if proc.poll() is None:
                proc.terminate()
                proc.communicate()
