import json
import sys
import threading
import wave

import pytest

from liseur_transcribe import audio, engines, load, transcript
from liseur_transcribe.cli import main, run


@pytest.mark.parametrize(
    "files",
    [["book.m4b"], ["book.epub"], ["book.wav", "book.epub"], ["book.m4b", "book.txt"]],
)
def test_cli_requires_m4b_and_epub(files, monkeypatch):
    monkeypatch.setattr(sys, "argv", ["liseur-transcribe", *files])
    with pytest.raises(SystemExit) as exc:
        main()
    assert exc.value.code == 2


def test_token_grouping_and_absolute_time():
    tokens = [
        (" L", 0, 10, 0.9),
        ("'été", 10, 90, 0.7),
        (" fini", 88, 110, 0.8),
        (".", 110, 112, 0.9),
    ]
    words = list(engines.timed_words(engines.group_tokens(tokens), 1000, 1100))
    assert words == [
        {"text": "L'été", "start_ms": 1000, "end_ms": 1090, "confidence": 0.8},
        {"text": "fini.", "start_ms": 1090, "end_ms": 1100, "confidence": 0.85},
    ]


def test_split_utf8_token():
    parts = [
        (b.decode("utf8", "surrogateescape"), 0, 20, 1) for b in (b" caf\xc3", b"\xa9")
    ]
    assert next(engines.group_tokens(parts))[0] == "café"


def test_resume_repairs_incomplete_last_line(tmp_path):
    p = tmp_path / "out.part"
    header = {"audio_sha256": "a"}
    with p.open("a+b") as f:
        assert transcript.resume(f, header) == 0
        transcript.write_line(f, {"start_ms": 0, "end_ms": 42})
        f.write(b'{"st')
    with p.open("a+b") as f:
        with pytest.raises(ValueError, match="different"):
            transcript.resume(f, {"audio_sha256": "b"})
        assert p.read_bytes().endswith(b'{"st')
        assert transcript.resume(f, header) == 42
        transcript.write_line(f, {"start_ms": 42, "end_ms": 100})
    assert [json.loads(line).get("end_ms") for line in p.read_bytes().splitlines()] == [
        None,
        42,
        100,
    ]


def test_ffmpeg_cuts_and_resume(tmp_path):
    p = tmp_path / "test.wav"
    pcm = b"\x01\x00" * 16000 * 21
    with wave.open(str(p), "wb") as w:
        w.setparams((1, 2, 16000, 0, "NONE", "NONE"))
        w.writeframes(pcm)
    assert audio.describe(p)["duration_ms"] == 21000
    chapters = [{"end_ms": 11000}]
    blocks = list(audio.chunks(p, 0, 10, chapters))
    assert b"".join(b[2] for b in blocks) == pcm
    assert blocks[1:] == list(audio.chunks(p, blocks[0][1], 10, chapters))
    assert [(a, b) for a, b, _ in audio.chunks(p, 0, 20, chapters)] == [
        (0, 11000),
        (11000, 21000),
    ]


def test_slow_first_worker_cannot_reorder_words(tmp_path):
    done = threading.Event()

    class Worker:
        def __init__(self, name):
            self.name = name

        def __call__(self, pcm):
            if self.name == "first":
                assert done.wait(timeout=2)
            else:
                done.set()
            return [(pcm.decode(), 0, 20, 0.8)]

    chunks = iter((i, i + 100, str(i).encode()) for i in range(0, 800, 100))
    workers = [Worker("first"), Worker("second")]
    with (tmp_path / "out").open("w+b") as f:
        assert run(chunks, workers, load.Gate(0, 0), f, 0, 800) == 800
        f.seek(0)
        rows = [json.loads(line) for line in f]
    assert [r["words"][0]["start_ms"] for r in rows] == list(range(0, 800, 100))
    assert {r["engine"] for r in rows} == {"first", "second"}


def test_high_load_pauses_until_idle(monkeypatch):
    readings = iter([(0, 0), (100, 5), (200, 75), (300, 150)])
    monkeypatch.setattr(load, "cpu_sample", lambda: next(readings))
    gpu = iter([90, 15])
    monkeypatch.setattr(load, "gpu_busy", lambda: next(gpu))
    clock = [0]
    monkeypatch.setattr(load.time, "monotonic", lambda: clock[0])
    monkeypatch.setattr(
        load.time, "sleep", lambda s: clock.__setitem__(0, clock[0] + s)
    )
    gate = load.Gate(90, 85)
    clock[0] = 1
    gate.wait()
    assert clock[0] == 3
    gate.paused = True
    assert gate.pressure(False) == "manual pause"


def test_coincident_timestamps_stop_at_next_word():
    words = list(
        engines.timed_words([("Un", 100, 100, 0.9), ("mot", 160, 300, 0.9)], 0, 500)
    )
    assert words[0]["estimated_end"]
    assert words[0]["end_ms"] == words[1]["start_ms"] == 160


def test_stop_saves_inflight_chunk_only(tmp_path):
    gate = load.Gate(0, 0)

    class Stopper:
        name = "test"

        def __call__(self, pcm):
            gate.stopping = True
            return [("word", 0, 10, 1)]

    with (tmp_path / "stop.part").open("a+b") as f:
        header = {"audio_sha256": "a"}
        transcript.resume(f, header)
        source = iter([(0, 50, b"1"), (50, 100, b"2")])
        assert run(source, [Stopper()], gate, f, 0, 100) == 50
        assert transcript.resume(f, header) == 50


def test_high_load_persists_until_next_sample(monkeypatch):
    readings = iter([(0, 0), (100, 4), (200, 80)])
    monkeypatch.setattr(load, "cpu_sample", lambda: next(readings))
    clock = [0]
    monkeypatch.setattr(load.time, "monotonic", lambda: clock[0])
    gate = load.Gate(90, 0)
    clock[0] = 1
    assert gate.pressure(False)
    clock[0] += 0.1
    assert gate.pressure(True)
    clock[0] += 1
    assert not gate.pressure(True)


@pytest.mark.parametrize("flag", ["-q", "--no-progress", "-v"])
def test_output_modes(tmp_path, monkeypatch, capsys, flag, epub):
    from liseur_transcribe import cli

    path = tmp_path / "test.m4b"
    path.write_bytes(b"audio")
    book = tmp_path / "test.epub"
    book.write_bytes(epub)
    monkeypatch.setattr(
        audio, "describe", lambda path: {"duration_ms": 1000, "chapters": []}
    )

    def chunks(*args):
        yield 0, 1000, b"audio"

    class Fake:
        name = "test-engine"

        def __call__(self, pcm):
            return [
                (w, i * 100, i * 100 + 80, 0.95)
                for i, w in enumerate(
                    [
                        "The",
                        "rain",
                        "had",
                        "stopped",
                        "and",
                        "the",
                        "sky",
                        "was",
                        "clear.",
                    ]
                )
            ]

    monkeypatch.setattr(audio, "chunks", chunks)
    monkeypatch.setattr(cli.engines, "select", lambda args: [Fake()])
    monkeypatch.setattr(load.signal, "signal", lambda *args: None)
    monkeypatch.setattr(sys, "argv", ["liseur-transcribe", flag, str(path), str(book)])
    assert cli.main() == 0
    stdout, stderr = capsys.readouterr()
    assert not stdout
    assert (not stderr) == (flag == "-q")
    assert ("real time" in stderr) == (flag != "-q")
    assert ("test-engine" in stderr) == (flag == "-v")
    assert path.with_suffix(".transcribe").is_file()
    assert cli.main() == 1
    assert "already exists" in capsys.readouterr().err


def test_terminal_progress_resumes_from_checkpoint(monkeypatch, capsys):
    from liseur_transcribe import progress

    monkeypatch.setattr(progress.sys.stderr, "isatty", lambda: True)
    monkeypatch.setattr(progress.time, "monotonic", lambda: 0)
    bar = progress.Progress("auto")
    bar.start(30000, 60000)
    monkeypatch.setattr(progress.time, "monotonic", lambda: 5)
    bar.update(45000)
    bar.message("Paused")
    text = capsys.readouterr().err
    assert "\r[" in text and "50.0%" in text and "75.0%" in text
    assert "3.0×" in text and "ETA 00:00:05" in text
    assert text.endswith("\nPaused\n")


def test_tracks_decode_and_resume_on_one_timeline(tmp_path):
    import subprocess

    paths = [tmp_path / "2.mp3", tmp_path / "1.ogg", tmp_path / "3.opus"]
    for i, path in enumerate(paths):
        subprocess.run(
            [
                "ffmpeg",
                "-v",
                "error",
                "-f",
                "lavfi",
                "-i",
                f"sine=frequency={250 + i * 50}:duration=2.2",
                str(path),
            ],
            check=True,
        )
    recording = audio.Tracks(paths)
    header = audio.describe(recording)
    assert (
        header["audio_sha256"]
        != audio.describe(audio.Tracks(paths[::-1]))["audio_sha256"]
    )
    blocks = list(audio.chunks(recording, 0, 10, header["chapters"]))
    assert len(blocks) == 3
    assert [a for a, _, _ in blocks] == [0, blocks[0][1], blocks[1][1]]
    assert blocks[-1][1] == header["duration_ms"]
    assert blocks[1:] == list(audio.chunks(recording, blocks[0][1], 10, []))
    for a, end, pcm in blocks:
        start = a + 750
        clip = next(audio.chunks(recording, start, 10, []))
        assert clip[:2] == (start, end)
        assert clip[2] == pcm[750 * audio.BYTES_PER_MS :]


def test_track_timing_rounds_cumulative_duration(monkeypatch):
    monkeypatch.setattr(audio, "probe", lambda path: {"format": {"duration": "1.00049"}})
    monkeypatch.setattr(audio, "file_digest", lambda path: bytes(32))
    info = audio.describe(audio.Tracks(range(1000)))
    assert info["duration_ms"] == 1000490
    assert info["chapters"][-1]["end_ms"] == info["duration_ms"]
