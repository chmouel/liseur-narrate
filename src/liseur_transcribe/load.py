"""Stop scheduling new chunks under pressure. Let in-flight inference finish."""

import os
import signal
import time
from pathlib import Path


def cpu_sample():
    try:
        with open("/proc/stat") as f:
            values = list(map(int, f.readline().split()[1:9]))
        return sum(values), values[3] + values[4]
    except OSError:
        return None


def gpu_busy():
    peak = 0
    for p in Path("/sys/class/drm").glob("card*/device/gpu_busy_percent"):
        try:
            peak = max(peak, int(p.read_text()))
        except (ValueError, OSError):
            pass
    return peak


class Gate:
    paused = False
    stopping = False

    def __init__(self, cpu, gpu, notify=lambda text: None):
        self.notify = notify
        self.wait_reason = None
        self.cpu, self.gpu = cpu, gpu
        self.cpu_pressure = None
        self.last = cpu_sample()
        self.sample_time = time.monotonic()

    def install(self):
        def handle(sig, frame):
            if sig in (signal.SIGINT, signal.SIGTERM):
                self.stopping = True
            else:
                self.paused = sig == signal.SIGUSR1

        for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGUSR1, signal.SIGUSR2):
            signal.signal(sig, handle)
        self.notify(
            f"PID {os.getpid()} · USR1 pause · USR2 resume · Ctrl+C save and stop",
        )

    def pressure(self, gpu_idle):
        if self.paused:
            return "manual pause"
        if self.cpu and time.monotonic() - self.sample_time >= 0.25:
            self.sample_time = time.monotonic()
            last, self.last = self.last, cpu_sample()
            self.cpu_pressure = None
            if last and self.last and self.last[0] > last[0]:
                busy = 100 * (1 - (self.last[1] - last[1]) / (self.last[0] - last[0]))
                if busy >= self.cpu:
                    self.cpu_pressure = f"CPU busy ({busy:.0f}%)"
        if self.cpu_pressure:
            return self.cpu_pressure
        # Sample only between GPU jobs so our own inference cannot block the CPU lane.
        if self.gpu and gpu_idle and gpu_busy() >= self.gpu:
            return "GPU busy"
        return None

    def wait(self):
        reason = self.pressure(True)
        if reason:
            self.wait_reason = reason
            self.notify(f"Paused · {reason}")
            while not self.stopping and reason:
                time.sleep(1)
                reason = self.pressure(True)
                self.wait_reason = reason
            if not self.stopping:
                self.notify("Resuming")
