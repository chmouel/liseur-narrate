import hashlib
import json
import subprocess

import numpy as np

from .engines import RATE

BYTES_PER_MS = RATE * 2 // 1000


TRACK_FORMATS = {".mp3": "mp3", ".ogg": "ogg", ".opus": "ogg"}


class Tracks:
    """One recording in playback order, with a seekable timeline for retries."""

    def __init__(self, paths):
        self.paths = paths
        self.chapters = []

    def describe(self):
        digest = hashlib.sha256()
        self.chapters = []
        elapsed = 0.0
        start = 0
        for path in self.paths:
            elapsed += float(probe(path)["format"]["duration"])
            digest.update(file_digest(path))
            end = round(1000 * elapsed)
            if end <= start:
                raise ValueError("Empty audio track")
            self.chapters.append({"title": "", "start_ms": start, "end_ms": end})
            start = end
        return {
            "audio_sha256": digest.hexdigest(),
            "chapters": self.chapters,
            "duration_ms": start,
        }

    def chunks(self, start, seconds, chapters):
        for path, track in zip(self.paths, self.chapters, strict=True):
            offset, end = track["start_ms"], track["end_ms"]
            if start >= end:
                continue
            boundaries = [
                {"end_ms": c["end_ms"] - offset}
                for c in chapters
                if start < c["end_ms"] <= end
            ]
            for a, b, pcm in chunks(
                path, start - offset, seconds, boundaries, end - start
            ):
                start = offset + b
                yield offset + a, start, pcm
            if start != end:
                raise RuntimeError("Decoded track does not match its duration")


def input_options(path):
    # Uploaded recordings must be self-contained. Never let a playlist select a
    # different demuxer or fetch another URL during probing or decoding.
    fmt = {".m4b": "mov", **TRACK_FORMATS}.get(path.suffix.lower())
    if fmt:
        return ["-f", fmt, "-protocol_whitelist", "file"]
    return []


def file_digest(path):
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").digest()


def probe(path):
    result = subprocess.run(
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
    return json.loads(result.stdout)


def describe(path):
    if isinstance(path, Tracks):
        return path.describe()
    data = probe(path)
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
    return {
        "audio_sha256": file_digest(path).hex(),
        "chapters": chapters,
        "duration_ms": duration,
    }


def cut(pcm):
    # Prefer the quietest 40 ms near the boundary, breaking ties towards the end.
    size = 40 * BYTES_PER_MS
    tail = np.frombuffer(pcm[-100 * size :], dtype="<i2").astype(np.float32)
    energy = np.square(tail.reshape(100, -1)).mean(axis=1)
    return len(pcm) - int(energy[::-1].argmin()) * size - size // 2


def chunks(path, start, seconds, chapters, remaining_ms=None):
    if isinstance(path, Tracks):
        yield from path.chunks(start, seconds, chapters)
        return
    # Encoder delay and padding must not accumulate across track boundaries.
    seek = ["-ss", f"{start / 1000:.3f}"]
    trim = []
    if remaining_ms is not None:
        # Decode from the track start. Input seeks can skip MP3 preroll.
        trim = [*seek, "-af", "apad=pad_dur=1", "-t", f"{remaining_ms / 1000:.3f}"]
        seek = []
    limit = seconds * 1000
    boundaries = [c["end_ms"] for c in chapters]
    cmd = [
        "ffmpeg",
        "-nostdin",
        "-v",
        "error",
        "-xerror",
        *seek,
        "-threads",
        "2",
        *input_options(path),
        "-i",
        str(path.resolve()),
        "-map",
        "0:a:0",
        *trim,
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
