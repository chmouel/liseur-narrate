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
