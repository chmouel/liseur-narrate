import argparse
import asyncio
import hashlib
import json
import time

import pytest
from aiohttp import FormData
from aiohttp.test_utils import TestClient, TestServer

from liseur_transcribe import audio, engines, server


def form(book):
    data = FormData()
    data.add_field("m4b", b"audio", filename="../../audio.m4b")
    if book:
        data.add_field("epub", book, filename="original.epub")
    return data


def jobs(path):
    return server.Jobs(
        argparse.Namespace(
            data_dir=path,
            language=None,
            mode="auto",
            cpu_limit=0,
            gpu_limit=0,
            chunk_seconds=30,
        )
    )


async def until(client, path, state):
    async with asyncio.timeout(5):
        while True:
            result = await (await client.get(path)).json()
            if result["state"] == state:
                return result
            assert result["state"] != "failed"
            await asyncio.sleep(0.01)


def test_bind():
    assert server.private_ip("192.168.10.2") == "192.168.10.2"
    assert server.private_ip("::1") == "::1"
    for ip in ("0.0.0.0", "::", "8.8.8.8"):
        with pytest.raises(argparse.ArgumentTypeError):
            server.private_ip(ip)


def test_upload_resume_and_expiry(tmp_path, monkeypatch, epub):
    book = epub
    starts = []
    monkeypatch.setattr(
        audio,
        "describe",
        lambda path: {
            "duration_ms": 2000,
            "audio_sha256": hashlib.sha256(path.read_bytes()).hexdigest(),
            "chapters": [],
        },
    )

    def chunks(path, start, seconds, chapters):
        starts.append(start)
        for t in range(start, 2000, 1000):
            yield (
                t,
                t + 1000,
                b"The rain had stopped" if t == 0 else b"and the sky was clear.",
            )

    class Engine:
        name = "synthetic"

        def __call__(self, pcm):
            time.sleep(0.12)
            return [
                (word, i * 180, i * 180 + 160, 0.98)
                for i, word in enumerate(pcm.decode().split())
            ]

    monkeypatch.setattr(audio, "chunks", chunks)
    monkeypatch.setattr(engines, "select", lambda args: [Engine()])

    async def scenario():
        service = jobs(tmp_path)
        async with TestClient(TestServer(service.app())) as client:
            for bad in [None, b"bad"]:
                bad_response = await client.post("/jobs", data=form(bad))
                assert bad_response.status == 400
                assert (await bad_response.json())["error_code"] == "invalid_request"
            assert not list(tmp_path.glob("upload-*"))
            response = await client.post("/jobs?language=fr", data=form(book))
            assert response.status == 202
            path = response.headers["Location"]
            submitted = await response.json()
            assert submitted["links"]["status"] == path
            assert submitted["queue_position"] == 1
            assert response.headers["Retry-After"] == "2"
            assert (await client.get(path + "/result")).status == 409
            await until(client, path, "running")
            assert (await client.post(path + "/pause")).status == 202
            paused = await until(client, path, "paused")
            stream = await client.get(path + "/events")
            assert stream.content_type == "text/event-stream"
            assert json.loads((await stream.read()).removeprefix(b"data: ")) == paused
            assert paused["links"]["resume"] == path + "/resume"
            assert "pause" not in paused["links"]
            assert paused["speed_x"] is None
            assert paused["expires_at"] > time.time() + 86390
            assert not (tmp_path / "audio.m4b").exists()

        restored = jobs(tmp_path)
        async with TestClient(TestServer(restored.app())) as client:
            assert (await (await client.get(path)).json())["state"] == "paused"
            assert (await client.post(path + "/resume")).status == 202
            result = await client.get(path + "/result?wait=1")
            assert result.status == 200
            header, *lines = map(json.loads, (await result.read()).splitlines())
            assert header["epub_sha256"] == hashlib.sha256(book).hexdigest()
            assert header["language"] == "fr"
            assert header["alignment"]["passages"] == 1
            cue = lines[0]["passages"][0]
            assert cue["text"] == "The rain had stopped and the sky was clear."
            assert cue["end_ms"] == 1880
            assert cue["href"] == "ch.xhtml"
            assert lines[1]["passages"] == []
            assert [r["start_ms"] for r in lines] == [0, 1000]
            assert starts == [0, paused["saved_ms"]]
            status = await until(client, path, "done")
            assert status["progress_percent"] == 100
            assert status["alignment"] == header["alignment"]
            assert status["created_at"] <= status["started_at"] <= status["updated_at"]
            assert "resume" not in status["links"]
            assert "Retry-After" not in (await client.get(path)).headers
            job = restored.jobs[status["id"]]
            assert job.saved_ms == 2000
            job.expires_at = time.time() - 1
            restored.cleanup()
            assert not restored.directory(job).exists()
            assert (await client.get(path)).status == 404

            direct = await client.post("/jobs?language=fr&wait=1", data=form(book))
            assert direct.status == 200
            assert await direct.read() == await result.read()

    asyncio.run(scenario())


def test_rejects_mismatched_upload(tmp_path, monkeypatch, epub):
    monkeypatch.setattr(
        audio, "describe", lambda path: {"duration_ms": 1000, "chapters": []}
    )

    def chunks(*args):
        yield 0, 1000, b"audio"

    class Unrelated:
        name = "other"

        def __call__(self, pcm):
            return [
                (w, i * 100, i * 100 + 80, 0.99)
                for i, w in enumerate(
                    [
                        "A",
                        "different",
                        "title",
                        "from",
                        "a",
                        "completely",
                        "unrelated",
                        "audiobook",
                    ]
                )
            ]

    monkeypatch.setattr(audio, "chunks", chunks)
    monkeypatch.setattr(engines, "select", lambda args: [Unrelated()])

    async def scenario():
        service = jobs(tmp_path)
        async with TestClient(TestServer(service.app())) as client:
            response = await client.post("/jobs", data=form(epub))
            path = response.headers["Location"]
            result = await client.get(path + "/result?wait=1")
            assert result.status == 422
            error = await result.json()
            assert error["state"] == "mismatch"
            assert error["error_code"] == "book_mismatch"
            assert "mismatch" in error["error"]
            assert not list(tmp_path.glob("job-*/*.transcribe*"))
            assert (await client.post(path + "/resume")).status == 409
            direct = await client.post("/jobs?wait=1", data=form(epub))
            assert direct.status == 422
            assert (await direct.json())["state"] == "mismatch"

    asyncio.run(scenario())


def test_local_socket_and_cleanup(tmp_path, monkeypatch, epub):
    import tempfile

    from aiohttp import ClientSession, UnixConnector

    book = tmp_path / "source.epub"
    book.write_bytes(epub)
    audio_path = tmp_path / "source.m4b"
    audio_path.write_bytes(b"audio")
    data = {"epub": str(book), "m4b": str(audio_path)}

    def transcribe(args, **kw):
        assert args.audio == audio_path and args.epub == book
        assert args.output.parent.parent == tmp_path
        args.output.write_text('{"alignment":{},"duration_ms":100}')
        return 0

    monkeypatch.setattr(server, "transcribe", transcribe)

    async def run(path):
        service = jobs(tmp_path)
        async with TestClient(TestServer(service.app())) as tcp:
            health = await (await tcp.get("/healthz")).json()
            assert (await tcp.post("/jobs/local", json=data)).status == 404
            site = server.web.UnixSite(tcp.server.runner, path)
            await site.start()
            async with ClientSession(
                "http://localhost", connector=UnixConnector(path=path)
            ) as local:
                info = await (await local.get("/healthz")).json()
                assert info["instance_id"] == health["instance_id"]
                assert "local" in info["transfers"]
                missing = dict(data, m4b=str(tmp_path / "missing.m4b"))
                assert (await local.post("/jobs/local", json=missing)).status == 422
                response = await local.post("/jobs/local", json=data)
                assert response.status == 202
                job = await response.json()
                assert str(tmp_path) not in str(job)
                url = job["links"]["status"]
                await until(tcp, url, "done")
                assert (await tcp.delete(url)).status == 204
                assert (await tcp.get(url)).status == 404
                assert not list(tmp_path.glob("job-*"))
                assert audio_path.read_bytes() == b"audio" and book.read_bytes() == epub

    with tempfile.TemporaryDirectory() as directory:
        asyncio.run(run(directory + "/test.sock"))


def test_container_model_setup(tmp_path, monkeypatch):
    import sys

    from liseur_transcribe import cli

    calls = []
    monkeypatch.setattr(sys, "argv", ["liseur-transcribe", "serve"])
    monkeypatch.setattr(server, "serve", lambda args: 0)
    monkeypatch.setattr(engines, "PARAKEET", tmp_path)
    monkeypatch.setattr(cli.subprocess, "run", lambda cmd, check: calls.append(cmd))
    monkeypatch.delenv("LISEUR_PARAKEET_MODEL_DIR", raising=False)
    monkeypatch.setenv("LISEUR_SETUP_PARAKEET", "1")
    assert cli.main() == 0
    assert calls == [["liseur-transcribe-setup", "parakeet"]]
    calls.clear()
    monkeypatch.setenv("LISEUR_SETUP_PARAKEET", "0")
    assert cli.main() == 0
    monkeypatch.setenv("LISEUR_SETUP_PARAKEET", "1")
    monkeypatch.setenv("LISEUR_PARAKEET_MODEL_DIR", "/model")
    assert cli.main() == 0
    monkeypatch.delenv("LISEUR_PARAKEET_MODEL_DIR")
    (tmp_path / "encoder.int8.onnx").touch()
    assert cli.main() == 0
    assert not calls


def test_replaced_local_recording_fails_before_decoding(tmp_path, epub, monkeypatch):
    book = tmp_path / "source.epub"
    book.write_bytes(epub)
    recording = tmp_path / "source.m4b"
    recording.write_bytes(b"first")
    paths, digest = server.local_inputs({"epub": str(book), "m4b": str(recording)})
    replacement = tmp_path / "replacement.m4b"
    replacement.write_bytes(b"other")
    replacement.replace(recording)
    args = argparse.Namespace(audio=recording, epub=book, output=None, mode="quiet")
    monkeypatch.setattr(audio, "describe", lambda _: pytest.fail("decoded replacement"))
    with pytest.raises(ValueError, match="Recording changed"):
        server.transcribe(args, epub_sha256=digest, recording_version=paths["version"])


def test_track_uploads_and_local_paths(tmp_path, monkeypatch, epub):
    import subprocess

    book = tmp_path / "source.epub"
    book.write_bytes(epub)
    paths = [tmp_path / "z.mp3", tmp_path / "a.ogg"]
    for path in paths:
        subprocess.run(
            [
                "ffmpeg",
                "-v",
                "error",
                "-f",
                "lavfi",
                "-i",
                "sine=duration=2",
                str(path),
            ],
            check=True,
        )
    local = {"epub": str(book), "tracks": list(map(str, paths))}
    inputs, _ = server.local_inputs(local)
    assert inputs["tracks"] == local["tracks"]
    assert inputs["version"] == [server.file_version(p.stat()) for p in paths]
    with pytest.raises(server.web.HTTPBadRequest):
        server.local_inputs(dict(local, m4b=str(paths[0])))

    class Engine:
        name = "synthetic"

        def __init__(self):
            self.lines = iter(["The rain had stopped", "and the sky was clear."])

        def __call__(self, pcm):
            return [
                (word, i * 180, i * 180 + 160, 0.98)
                for i, word in enumerate(next(self.lines).split())
            ]

    monkeypatch.setattr(engines, "select", lambda args: [Engine()])

    async def scenario():
        service = jobs(tmp_path)
        async with TestClient(TestServer(service.app())) as client:
            info = await (await client.get("/healthz")).json()
            assert "tracks" in info["transfers"]
            for invalid, name in [(form(epub), "bad.mp3"), (FormData(), "bad.m3u")]:
                invalid.add_field("tracks", b"bad", filename=name)
                assert (await client.post("/jobs", data=invalid)).status == 400
            data = FormData()
            data.add_field("epub", epub, filename="source.epub")
            for path in paths:
                data.add_field("tracks", path.read_bytes(), filename=path.name)
            response = await client.post("/jobs?wait=1", data=data)
            assert response.status == 200
            header, first, second = map(
                json.loads, (await response.read()).splitlines()
            )
            assert (
                header["audio_sha256"]
                == audio.describe(audio.Tracks(paths))["audio_sha256"]
            )
            assert first["end_ms"] == second["start_ms"]
            assert second["end_ms"] == header["duration_ms"]
            assert second["words"][0]["start_ms"] >= first["end_ms"]

    asyncio.run(scenario())
