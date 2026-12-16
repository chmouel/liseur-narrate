"""Private-network uploads, one inference job at a time."""

import argparse
import asyncio
import fcntl
import hashlib
import ipaddress
import json
import logging
import os
import re
import shutil
import socket
import time
import uuid
import zipfile
from collections import deque
from contextlib import suppress
from dataclasses import asdict, dataclass
from pathlib import Path

from aiohttp import BodyPartReader, web

from .alignment import EpubArchive, Mismatch
from .audio import TRACK_FORMATS, Tracks
from .cli import file_version, transcribe
from .load import Gate
from .progress import Progress

log = logging.getLogger(__name__)
RETENTION = 24 * 3600
MAX_TRACKS = 1000
MAX_UPLOAD = 8 * 1024**3
ACTIVE = {"queued", "running", "pausing"}


@web.middleware
async def api_responses(request, handler):
    try:
        response = await handler(request)
    except web.HTTPException as exc:
        codes = {
            400: "invalid_request",
            404: "not_found",
            405: "method_not_allowed",
            409: "invalid_state",
            413: "upload_too_large",
        }
        response = web.json_response(
            {"error_code": codes.get(exc.status, "http_error"), "error": exc.text},
            status=exc.status,
        )
        if "Allow" in exc.headers:
            response.headers["Allow"] = exc.headers["Allow"]
    except Exception:
        log.exception("API request failed")
        response = web.json_response(
            {"error_code": "internal_error", "error": "Internal server error"},
            status=500,
        )
    if not response.prepared:
        response.headers["Cache-Control"] = "no-store"
    return response


def private_ip(value):
    ip = ipaddress.ip_address(value)
    if ip.is_loopback or any(
        ip in ipaddress.ip_network(net)
        for net in (
            "10.0.0.0/8",
            "172.16.0.0/12",
            "192.168.0.0/16",
            "fc00::/7",
            "100.64.0.0/10",
        )
    ):
        return str(ip)
    raise argparse.ArgumentTypeError("Use a loopback, LAN or Tailscale address")


@dataclass
class Job:
    id: str
    language: str | None
    epub_sha256: str
    created_at: float
    state: str = "queued"
    saved_ms: int = 0
    duration_ms: int = 0
    expires_at: float | None = None
    error: str | None = None
    updated_at: float | None = None
    queued_at: float | None = None
    started_at: float | None = None
    alignment: dict | None = None
    local: dict | None = None


def unix_request(request):
    sock = request.transport.get_extra_info("socket")
    return sock is not None and sock.family == socket.AF_UNIX


def local_inputs(data):
    if not isinstance(data, dict) or not isinstance(data.get("epub"), str):
        raise web.HTTPBadRequest(text="Expected an EPUB path")
    tracks = data.get("tracks")
    if "tracks" in data:
        if (
            "m4b" in data
            or not isinstance(tracks, list)
            or not 1 <= len(tracks) <= MAX_TRACKS
            or not all(isinstance(p, str) for p in tracks)
        ):
            raise web.HTTPBadRequest(text="Expected an ordered list of track paths")
        recordings = tracks
    elif isinstance(data.get("m4b"), str):
        recordings = [data["m4b"]]
    else:
        raise web.HTTPBadRequest(text="Expected an M4B or tracks")
    epub = Path(data["epub"])
    versions = []
    for i, name in enumerate([str(epub), *recordings]):
        path = Path(name)
        allowed = {".epub"} if i == 0 else TRACK_FORMATS if tracks else {".m4b"}
        if not path.is_absolute() or path.suffix.lower() not in allowed:
            raise web.HTTPBadRequest(text="Invalid local input path or format")
        try:
            if not path.is_file() or path.is_symlink():
                raise FileNotFoundError
            with path.open("rb") as f:
                if i == 0:
                    digest = hashlib.file_digest(f, "sha256").hexdigest()
                else:
                    versions.append(file_version(os.fstat(f.fileno())))
        except OSError as exc:
            raise web.HTTPUnprocessableEntity(text="Local input unavailable") from exc
    validate_epub(epub)
    paths = {"epub": str(epub)}
    if tracks:
        paths.update(tracks=tracks, version=versions)
    else:
        paths.update(m4b=recordings[0], version=versions[0])
    return paths, digest


class JobProgress(Progress):
    def __init__(self, job, mode, changed):
        super().__init__("quiet" if mode == "auto" else mode)
        self.job = job
        self.changed = changed
        self.loop = asyncio.get_running_loop()
        self.current_stage = "preparing"
        self.speed_x = None

    def report(self, stage, duration, saved=None, speed=None):
        self.current_stage = stage
        self.speed_x = speed
        self.job.duration_ms = duration
        if saved is not None:
            self.job.saved_ms = saved
        self.job.updated_at = time.time()
        self.changed()

    def stage(self, name, duration):
        super().stage(name, duration)
        self.loop.call_soon_threadsafe(self.report, name, duration)

    def start(self, start, duration):
        super().start(start, duration)
        self.loop.call_soon_threadsafe(self.report, "transcribing", duration, start)

    def update(self, end, result=None):
        super().update(end, result)
        self.loop.call_soon_threadsafe(
            self.report, "transcribing", self.duration, end, self.speed(end)
        )


def validate_epub(path):
    try:
        with zipfile.ZipFile(path) as book:
            archive = EpubArchive(book)
            if (
                book.getinfo("mimetype").file_size == 20
                and archive.read("mimetype") == b"application/epub+zip"
            ):
                archive.package()
                return
    except (zipfile.BadZipFile, KeyError, RuntimeError, ValueError):
        pass
    raise web.HTTPBadRequest(text="Invalid EPUB")


async def upload(request, directory):
    if request.content_type != "multipart/form-data":
        raise web.HTTPBadRequest(text="Expected a multipart upload")
    reader = await request.multipart()
    total = 0
    seen = set()
    count = 0
    digest = hashlib.sha256()
    async for part in reader:
        if not isinstance(part, BodyPartReader):
            raise web.HTTPBadRequest(text="Expected file parts")
        if part.name == "tracks" and "m4b" not in seen:
            ext = Path(part.filename or "").suffix.lower()
            if ext not in TRACK_FORMATS or count >= MAX_TRACKS:
                raise web.HTTPBadRequest(text="Invalid track format or count")
            name = f"track-{count:04d}{ext}"
            count += 1
        elif part.name == "epub" and "epub" not in seen:
            name = "book.epub"
        elif part.name == "m4b" and "m4b" not in seen and not count:
            name = "book.m4b"
        else:
            raise web.HTTPBadRequest(text="Expected one EPUB and either M4B or tracks")
        seen.add(part.name)
        with (directory / name).open("xb") as f:
            while chunk := await part.read_chunk(256 * 1024):
                total += len(chunk)
                if total > MAX_UPLOAD:
                    raise web.HTTPRequestEntityTooLarge(
                        max_size=MAX_UPLOAD, actual_size=total
                    )
                f.write(chunk)
                if part.name == "epub":
                    digest.update(chunk)
            if not f.tell():
                raise web.HTTPBadRequest(text="Empty upload")
    if len(seen) != 2:
        raise web.HTTPBadRequest(text="Missing recording or EPUB")
    await asyncio.to_thread(validate_epub, directory / "book.epub")
    return digest.hexdigest()


class Jobs:
    def __init__(self, args):
        self.args = args
        self.instance = uuid.uuid4().hex
        self.root = args.data_dir
        self.jobs = {}
        self.queue = deque()
        self.changed = asyncio.Event()
        self.stopping = False
        self.gate = None
        self.progress = None

    def notify(self):
        # Wake current listeners without consuming a notification meant for another client.
        self.changed.set()
        self.changed = asyncio.Event()

    def directory(self, job):
        return self.root / ("job-" + job.id)

    def save(self, job, state):
        if job.state == "queued" and job.id in self.queue:
            self.queue.remove(job.id)
        job.updated_at = time.time()
        if state == "running" and job.started_at is None:
            job.started_at = job.updated_at
        if state == "done":
            with (self.directory(job) / "book.transcribe").open("rb") as result:
                header = json.loads(result.readline())
            job.alignment = header["alignment"]
            job.duration_ms = header["duration_ms"]
            if not job.saved_ms:
                job.saved_ms = job.duration_ms
        if state == "queued" and job.state not in ACTIVE:
            job.queued_at = job.updated_at
        job.state = state
        if state == "queued":
            job.error = None
        job.expires_at = None if state in ACTIVE else time.time() + RETENTION
        directory = self.directory(job)
        tmp = directory / "job.tmp"
        tmp.write_text(json.dumps(asdict(job)))
        tmp.replace(directory / "job.json")
        if state == "queued":
            self.queue.append(job.id)
        self.notify()

    def restore(self):
        for path in self.root.iterdir():
            if path.is_symlink() or not path.is_dir():
                continue
            if re.fullmatch(r"upload-[0-9a-f]{32}", path.name):
                shutil.rmtree(path)
                continue
            if not re.fullmatch(r"job-[0-9a-f]{32}", path.name):
                continue
            job = Job(**json.loads((path / "job.json").read_text()))
            if self.directory(job) != path:
                raise ValueError("Invalid job directory")
            self.jobs[job.id] = job
        for job in sorted(
            self.jobs.values(), key=lambda j: j.queued_at or j.created_at
        ):
            if job.state in ACTIVE:
                if (self.directory(job) / "book.transcribe").exists():
                    self.save(job, "done")
                else:
                    self.save(job, "paused" if job.state == "pausing" else "queued")

    def cleanup(self):
        for job in list(self.jobs.values()):
            if job.expires_at is not None and job.expires_at <= time.time():
                shutil.rmtree(self.directory(job))
                del self.jobs[job.id]

    async def reap(self):
        while True:
            await asyncio.sleep(60)
            try:
                self.cleanup()
            except OSError:
                log.exception("Could not remove expired transcription")

    async def worker(self):
        loop = asyncio.get_running_loop()
        while not self.stopping:
            if not self.queue:
                await self.changed.wait()
                continue
            job = self.jobs[self.queue.popleft()]
            self.save(job, "running")
            self.gate = Gate(
                self.args.cpu_limit,
                self.args.gpu_limit,
                lambda _: loop.call_soon_threadsafe(self.notify),
            )
            args = argparse.Namespace(**vars(self.args))
            args.audio = self.directory(job) / "book.m4b"
            args.epub = self.directory(job) / "book.epub"
            if job.local:
                args.epub = Path(job.local["epub"])
                if "tracks" in job.local:
                    args.audio = Tracks([Path(p) for p in job.local["tracks"]])
                else:
                    args.audio = Path(job.local["m4b"])
            elif not args.audio.exists():
                args.audio = Tracks(sorted(self.directory(job).glob("track-*")))
            args.output = self.directory(job) / "book.transcribe"
            args.language = job.language
            self.progress = JobProgress(job, args.mode, self.notify)
            try:
                code = await asyncio.to_thread(
                    transcribe,
                    args,
                    gate=self.gate,
                    progress=self.progress,
                    epub_sha256=job.epub_sha256,
                    recording_version=job.local["version"] if job.local else None,
                )
            except Mismatch as exc:
                job.error = str(exc)
                self.save(job, "mismatch")
            except Exception:
                job.error = "Unable to process book. Check the files and server logs."
                log.exception("Transcription failed for job %s", job.id)
                self.save(job, "failed")
            else:
                if code == 0:
                    self.save(job, "done")
                elif job.state == "pausing":
                    self.save(job, "paused")
                else:
                    # An interrupted running job is automatically queued on startup.
                    self.save(job, "running")
            finally:
                self.gate = None
                self.progress = None

    async def shutdown(self, app):
        self.stopping = True
        if self.gate:
            self.gate.stopping = True
        self.notify()

    async def lifespan(self, app):
        self.root.mkdir(parents=True, exist_ok=True, mode=0o700)
        with (self.root / ".lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            self.restore()
            self.cleanup()
            self.worker_task = asyncio.create_task(self.worker())
            reaper = asyncio.create_task(self.reap())
            try:
                yield
            finally:
                reaper.cancel()
                with suppress(asyncio.CancelledError):
                    await reaper
                await self.worker_task

    async def create(self, request):
        language = request.query.get("language", self.args.language)
        if language is not None and not re.fullmatch("[a-z]{2,3}", language):
            raise web.HTTPBadRequest(text="Invalid language code")
        key = uuid.uuid4().hex
        staging = self.root / ("upload-" + key)
        staging.mkdir(mode=0o700)
        try:
            try:
                local = None
                if request.path == "/jobs/local":
                    if not unix_request(request):
                        raise web.HTTPNotFound()
                    local, digest = await asyncio.to_thread(local_inputs, await request.json())
                else:
                    digest = await upload(request, staging)
            except ValueError as exc:
                raise web.HTTPBadRequest(text="Invalid job input") from exc
            now = time.time()
            job = Job(key, language, digest, now, updated_at=now, queued_at=now, local=local)
            (staging / "job.json").write_text(json.dumps(asdict(job)))
            staging.rename(self.directory(job))
        finally:
            if staging.exists():
                shutil.rmtree(staging)
        self.jobs[key] = job
        self.queue.append(job.id)
        self.notify()
        if request.query.get("wait") == "1":
            return await self.download(job, wait=True)
        return self.response(job, 202)

    def find(self, request):
        job = self.jobs.get(request.match_info["id"])
        if not job:
            raise web.HTTPNotFound(text="Unknown or expired job")
        return job

    def snapshot(self, job):
        path = f"/jobs/{job.id}"
        links = {"status": path, "events": path + "/events", "result": path + "/result"}
        if job.state in ("queued", "running"):
            links["pause"] = path + "/pause"
        elif job.state in ("paused", "failed"):
            links["resume"] = path + "/resume"
        percent = None
        if job.state == "done":
            percent = 100.0
        elif job.duration_ms:
            percent = min(100, round(job.saved_ms * 100 / job.duration_ms, 2))
        stage = speed = eta = reason = None
        if self.progress and self.progress.job is job:
            stage = self.progress.current_stage
            reason = self.gate.wait_reason
            if self.progress.speed_x and not reason and job.state == "running":
                speed = self.progress.speed_x
                eta = round(max(0, job.duration_ms - job.saved_ms) / 1000 / speed)
                speed = round(speed, 2)
        public = asdict(job)
        del public["local"]
        return {
            **public,
            "stage": stage,
            "wait_reason": reason,
            "progress_percent": percent,
            "speed_x": speed,
            "eta_seconds": eta,
            "queue_position": self.queue.index(job.id) + 1
            if job.state == "queued"
            else None,
            "error_code": {
                "mismatch": "book_mismatch",
                "failed": "processing_failed",
            }.get(job.state),
            "links": links,
        }

    def response(self, job, status=200):
        headers = {"Location": f"/jobs/{job.id}"}
        if job.state in ACTIVE:
            headers["Retry-After"] = "2"
        return web.json_response(self.snapshot(job), status=status, headers=headers)

    async def delete(self, request):
        job = self.find(request)
        if job.state in ACTIVE:
            raise web.HTTPConflict(text="Job is still active")
        shutil.rmtree(self.directory(job))
        del self.jobs[job.id]
        return web.Response(status=204)

    async def status(self, request):
        return self.response(self.find(request))

    async def events(self, request):
        job = self.find(request)
        stream = web.StreamResponse(
            headers={
                "Content-Type": "text/event-stream",
                "Cache-Control": "no-store",
                "X-Accel-Buffering": "no",
            }
        )
        await stream.prepare(request)
        previous = None
        while True:
            changed = self.changed
            snapshot = self.snapshot(job)
            if snapshot != previous:
                await stream.write(f"data: {json.dumps(snapshot)}\n\n".encode())
                previous = snapshot
            if snapshot["state"] not in ACTIVE or self.stopping:
                break
            try:
                await asyncio.wait_for(changed.wait(), timeout=15)
            except TimeoutError:
                await stream.write(b": keepalive\n\n")
        return stream

    async def health(self, request):
        ready = not self.stopping and not self.worker_task.done()
        return web.json_response(
            {
                "service": "liseur-transcribe",
                "api_version": 1,
                "instance_id": self.instance,
                "transfers": ["upload", "tracks"]
                + (["local"] if unix_request(request) else []),
                "status": "ok" if ready else "unavailable",
                "busy": self.progress is not None,
                "queued": len(self.queue),
                "max_upload_bytes": MAX_UPLOAD,
                "retention_seconds": RETENTION,
            },
            status=200 if ready else 503,
        )

    async def spec(self, request):
        return web.FileResponse(
            Path(__file__).with_name("openapi.yaml"),
            headers={"Content-Type": "application/yaml"},
        )

    async def control(self, request):
        job = self.find(request)
        action = request.match_info["action"]
        if action == "pause" and job.state == "running":
            self.save(job, "pausing")
            self.gate.stopping = True
        elif action == "pause" and job.state == "queued":
            self.save(job, "paused")
        elif action == "resume" and job.state in ("paused", "failed"):
            self.save(job, "queued")
        else:
            raise web.HTTPConflict(text=f"Cannot {action} a {job.state} job")
        return self.response(job, 202)

    async def result(self, request):
        return await self.download(
            self.find(request), wait=request.query.get("wait") == "1"
        )

    async def download(self, job, *, wait):
        if wait:
            while job.state in ACTIVE and not self.stopping:
                await self.changed.wait()
        if job.state == "mismatch":
            return self.response(job, 422)
        if job.state != "done":
            return self.response(job, 409)
        return web.FileResponse(
            self.directory(job) / "book.transcribe",
            headers={
                "Content-Disposition": 'attachment; filename="book.transcribe"',
                "Location": f"/jobs/{job.id}",
                "Cache-Control": "no-store",
            },
        )

    def app(self):
        app = web.Application(client_max_size=MAX_UPLOAD, middlewares=[api_responses])
        app.cleanup_ctx.append(self.lifespan)
        app.on_shutdown.append(self.shutdown)
        app.router.add_get("/healthz", self.health)
        app.router.add_get("/openapi.yaml", self.spec)
        app.router.add_post("/jobs", self.create)
        app.router.add_post("/jobs/local", self.create)
        app.router.add_get("/jobs/{id}", self.status)
        app.router.add_delete("/jobs/{id}", self.delete)
        app.router.add_get("/jobs/{id}/events", self.events)
        app.router.add_post("/jobs/{id}/{action:pause|resume}", self.control)
        app.router.add_get("/jobs/{id}/result", self.result)
        return app


def serve(args):
    path = args.socket
    if path is None:
        runtime = os.environ.get("XDG_RUNTIME_DIR")
        base = Path(runtime) if runtime else Path.home() / ".local/share"
        path = base / "liseur-transcribe.sock"
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    os.umask(0o007 if args.socket else 0o077)
    web.run_app(
        Jobs(args).app(), host=args.bind, port=args.port, path=str(path),
        handler_cancellation=True,
    )
    return 0
