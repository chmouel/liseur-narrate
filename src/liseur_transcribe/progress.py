"""Report only audio already saved in the checkpoint."""

import shutil
import sys
import time


def clock(seconds):
    minutes, seconds = divmod(int(seconds), 60)
    hours, minutes = divmod(minutes, 60)
    return f"{hours:02}:{minutes:02}:{seconds:02}"


class Progress:
    def __init__(self, mode):
        self.mode = mode
        self.interactive = mode == "auto" and sys.stderr.isatty()
        self.width = 0

    def close(self):
        if self.width:
            print(file=sys.stderr)
            self.width = 0

    def message(self, text):
        if self.mode != "quiet":
            self.close()
            print(text, file=sys.stderr)

    def stage(self, name, duration):
        self.message(
            {
                "checking": "Checking EPUB against audio samples…",
                "aligning": "Matching timed words to EPUB passages…",
            }[name]
        )

    def start(self, start, duration):
        self.start_ms = start
        self.duration = duration
        self.began = time.monotonic()
        if self.interactive:
            self.update(start)

    def speed(self, end):
        elapsed = time.monotonic() - self.began
        return (end - self.start_ms) / 1000 / elapsed if elapsed else 0

    def update(self, end, result=None):
        if self.mode in ("quiet", "summary"):
            return
        speed = self.speed(end)
        ratio = min(1, end / self.duration) if self.duration else 0
        eta = clock(max(0, self.duration - end) / 1000 / speed) if speed else "--:--:--"
        status = f"{ratio:5.1%}  {clock(end / 1000)}/{clock(self.duration / 1000)}  {speed:.1f}×  ETA {eta}"
        if self.interactive:
            columns = shutil.get_terminal_size().columns - 1
            size = max(0, min(40, columns - len(status) - 3))
            if size:
                filled = int(size * ratio)
                status = f"[{'=' * filled}{'-' * (size - filled)}] {status}"
            print(
                "\r" + status.ljust(self.width)[:columns],
                end="",
                file=sys.stderr,
                flush=True,
            )
            self.width = len(status)
        elif result:
            self.message(
                f"{status} · {result['engine']} · {len(result['words'])} words"
            )
