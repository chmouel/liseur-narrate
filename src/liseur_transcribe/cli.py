import argparse
import json
import os
import subprocess
import sys
import time
from concurrent.futures import FIRST_COMPLETED, ThreadPoolExecutor, wait
from contextlib import closing
from copy import copy
from pathlib import Path

from . import alignment, audio, engines
from .load import Gate
from .progress import Progress
from .transcript import resume, write_line


def recognize(engine, start, end, pcm):
    words = []
    if pcm.count(0) != len(pcm):
        words = list(engines.timed_words(engine(pcm), start, end))
    return {"start_ms": start, "end_ms": end, "engine": engine.name, "words": words}


def run(source, workers, gate, output, start, duration, progress=None):
    idle = list(workers)
    pending, ready = {}, {}
    cursor = start
    progress = progress or Progress("auto")
    progress.start(start, duration)
    exhausted = False
    # Keep one decoded chunk ready while inference runs, even on a single engine.
    with ThreadPoolExecutor(max_workers=len(workers) + 1) as pool:
        decoded = pool.submit(next, source, None)
        while pending or not exhausted:
            if not pending and not gate.stopping:
                if decoded.result() is None:
                    break
                gate.wait()
            while idle and not exhausted and not gate.stopping and len(ready) < 3:
                if pending and gate.pressure(
                    any(isinstance(w, engines.Vulkan) for w in idle)
                ):
                    break
                chunk = decoded.result()
                if chunk is None:
                    exhausted = True
                    break
                decoded = pool.submit(next, source, None)
                worker = idle.pop(0)
                pending[pool.submit(recognize, worker, *chunk)] = worker
            if not pending:
                break
            done, _ = wait(pending, return_when=FIRST_COMPLETED)
            for future in done:
                idle.append(pending.pop(future))
                result = future.result()
                ready[result["start_ms"]] = result
            while cursor in ready:
                result = ready.pop(cursor)
                write_line(output, result)
                cursor = result["end_ms"]
                progress.update(cursor, result)
    return cursor


def check_pair(path, duration, book, worker, gate):
    # Avoid spending a full audiobook run on unrelated files. Try three
    # interior samples so a foreword or a silent chapter doesn't decide it.
    for percent in (50, 20, 80):
        gate.wait()
        if gate.stopping:
            return
        with closing(audio.chunks(path, duration * percent // 100, 30, [])) as source:
            chunk = next(source, None)
        if chunk:
            words = recognize(worker, *chunk)["words"]
            sample = alignment.tokens(" ".join(w["text"] for w in words))
            if (
                sum(
                    book.index.get(key) is not None for key in alignment.phrases(sample)
                )
                >= 3
            ):
                return
    raise alignment.Mismatch(
        "EPUB/audio mismatch: no reliable shared phrases in three audio samples"
    )


def retry_gaps(path, book, chunks, cues, workers, gate, progress):
    replacements = {}
    attempts = 0
    for i, ranges in book.retry_ranges(chunks, cues).items():
        chunk = chunks[i]
        worker = next((w for w in workers if w.name != chunk["engine"]), workers[0])
        if book.language and getattr(worker, "language", "") in (None, "auto"):
            worker = copy(worker)
            worker.language = book.language
        elif worker.name == chunk["engine"]:
            continue
        gate.wait()
        if gate.stopping:
            return {}
        if not attempts:
            progress.message("Retrying gaps in the EPUB alignment…")
        attempts += 1
        start, end = chunk["start_ms"], chunk["end_ms"]
        try:
            seconds = (end - start + 999) // 1000
            with closing(
                audio.chunks(path, start, seconds, [{"end_ms": end}])
            ) as source:
                clip = next(source, None)
            if not clip or clip[1] != end:
                continue
            candidate = recognize(worker, *clip)
        except (
            OSError,
            RuntimeError,
            ValueError,
            subprocess.CalledProcessError,
        ) as exc:
            progress.message(f"Retry failed at {start} ms: {exc}")
            continue
        if book.gap_matches(candidate, ranges) > book.gap_matches(chunk, ranges):
            replacements[i] = candidate
    if attempts:
        progress.message(f"Retried {attempts} chunks")
    return replacements


def align_chunks(path, book, chunks, workers, gate, progress):
    cues, summary = book.align(w for c in chunks for w in c["words"])
    replacements = retry_gaps(path, book, chunks, cues, workers, gate, progress)
    if replacements:
        revised = [replacements.get(i, c) for i, c in enumerate(chunks)]
        try:
            new_cues, new_summary = book.align(w for c in revised for w in c["words"])
        except alignment.Mismatch:
            return chunks, cues, summary
        old = {(p["href"], p["start_offset"]) for p in cues}
        new = {(p["href"], p["start_offset"]) for p in new_cues}
        if old < new and new_summary["matched_text"] >= summary["matched_text"]:
            progress.message(f"Recovered {len(new) - len(old)} passages")
            return revised, new_cues, new_summary
    return chunks, cues, summary


def file_version(stat):
    return [stat.st_dev, stat.st_ino, stat.st_size, stat.st_mtime_ns]


def transcribe(args, *, gate=None, progress=None, epub_sha256=None, recording_version=None):
    output = args.output or args.audio.with_suffix(".transcribe")
    partial = output.with_name(output.name + ".part")
    if output.exists():
        raise ValueError(f"{output} already exists. Choose a new output with -o")
    tracks = isinstance(args.audio, audio.Tracks)
    paths = args.audio.paths if tracks else [args.audio]
    if partial.is_symlink() or any(
        partial.resolve() == p.resolve() for p in [*paths, args.epub]
    ):
        raise ValueError("Invalid partial file path")
    started = time.monotonic()

    def version():
        versions = [file_version(p.stat()) for p in paths]
        return versions if tracks else versions[0]

    original = version()
    if recording_version is not None and original != recording_version:
        raise ValueError("Recording changed since submission")
    progress = progress or Progress(args.mode)
    book = alignment.Book(args.epub)
    if epub_sha256 and book.digest != epub_sha256:
        raise ValueError("EPUB changed since upload")
    info = audio.describe(args.audio)
    workers = engines.select(args)
    header = dict(
        format="liseur-transcribe",
        version=1,
        **info,
        epub_sha256=book.digest,
        language=args.language,
        engines=[w.name for w in workers],
        chunk_seconds=args.chunk_seconds,
    )
    if gate is None:
        gate = Gate(args.cpu_limit, args.gpu_limit, progress.message)
        gate.install()
    if info["duration_ms"] >= 600000 and not partial.exists():
        progress.stage("checking", info["duration_ms"])
        check_pair(args.audio, info["duration_ms"], book, workers[0], gate)
        if gate.stopping:
            return 130
    with partial.open("a+b") as f:
        start = resume(f, header)
        with (
            closing(progress),
            closing(
                audio.chunks(args.audio, start, args.chunk_seconds, info["chapters"])
            ) as source,
        ):
            end = run(source, workers, gate, f, start, info["duration_ms"], progress)
        if gate.stopping:
            progress.message(
                f"Stopped at {end / 1000:.1f}s. Repeat the command to resume.",
            )
            return 130
        if not end:
            raise ValueError("Recording contains no audio")
        progress.stage("aligning", info["duration_ms"])
        f.seek(0)
        next(f)
        chunks = [json.loads(line) for line in f]
        try:
            chunks, cues, summary = align_chunks(
                args.audio, book, chunks, workers, gate, progress
            )
        except alignment.Mismatch:
            partial.unlink()
            raise
        if gate.stopping:
            return 130
        if version() != original:
            raise ValueError("Recording changed during transcription")
        alignment.publish(dict(header, alignment=summary), chunks, cues, output)
        progress.message(
            f"{summary['passages']} matched passages · {summary['passage_coverage']:.1%} text coverage"
        )
        partial.unlink()
    elapsed = time.monotonic() - started
    progress.message(
        f"{output} · {elapsed:.1f}s · {(end - start) / 1000 / elapsed:.1f}× real time",
    )
    return 0


def main():
    serving = sys.argv[1:2] == ["serve"]
    parser = argparse.ArgumentParser(
        prog="liseur-transcribe serve" if serving else "liseur-transcribe",
        description="Serve transcription jobs on a trusted network without authentication."
        if serving
        else "Align an M4B with its EPUB or run 'liseur-transcribe serve --help' for the private HTTP API.",
    )
    if serving:
        from .server import private_ip, serve

        parser.add_argument("--bind", type=private_ip, default="127.0.0.1")
        parser.add_argument("--socket", type=Path, help="Local job Unix socket")
        parser.add_argument("--port", type=int, default=8765)
        parser.add_argument(
            "--data-dir",
            type=Path,
            default=Path.home() / ".local/share/liseur-transcribe/jobs",
        )
    else:
        parser.add_argument("audio", metavar="M4B", type=Path)
        parser.add_argument("epub", metavar="EPUB", type=Path)
        parser.add_argument("-o", "--output", type=Path)
    parser.add_argument(
        "--engine",
        choices=["auto", "hybrid", "vulkan", "parakeet", "whisper"],
        default="auto",
    )
    parser.add_argument(
        "-l",
        "--language",
        help="Whisper language code, e.g. fr. Parakeet detects language automatically.",
    )
    parser.add_argument(
        "--ggml", type=Path, help="Local multilingual whisper.cpp model for Vulkan"
    )
    parser.add_argument(
        "--model",
        default="small",
        help="faster-whisper model name (--engine whisper only)",
    )
    parser.add_argument(
        "--threads", type=int, default=max(1, (os.cpu_count() or 2) // 2)
    )
    parser.add_argument(
        "--chunk-seconds",
        type=int,
        default=30,
        help="Maximum chunk duration (10–300 seconds)",
    )
    parser.add_argument(
        "--cpu-limit",
        type=int,
        default=90,
        help="Pause at CPU usage percent (0 disables)",
    )
    parser.add_argument(
        "--gpu-limit",
        type=int,
        default=85,
        help="Pause at AMD GPU usage percent (0 disables)",
    )
    display = parser.add_mutually_exclusive_group()
    display.add_argument(
        "-q",
        "--quiet",
        dest="mode",
        action="store_const",
        const="quiet",
        help="Only print errors",
    )
    display.add_argument(
        "-v",
        "--verbose",
        dest="mode",
        action="store_const",
        const="verbose",
        help="Log each saved chunk, engine and word count",
    )
    display.add_argument(
        "--no-progress",
        dest="mode",
        action="store_const",
        const="summary",
        help="Only show status messages and the final summary",
    )
    parser.set_defaults(mode="auto")
    args = parser.parse_args(sys.argv[2:] if serving else None)
    if not serving and (
        args.audio.suffix.lower() != ".m4b" or args.epub.suffix.lower() != ".epub"
    ):
        parser.error("Supply a matching .m4b and .epub, in that order")
    if args.ggml and args.engine not in ("auto", "vulkan", "hybrid"):
        parser.error("--ggml requires Vulkan")
    if args.model != "small" and args.engine != "whisper":
        parser.error("--model requires --engine whisper")
    if not 10 <= args.chunk_seconds <= 300 or args.threads < 1:
        parser.error("Use --chunk-seconds 10..300 and at least one thread")
    if not all(0 <= n <= 100 for n in (args.cpu_limit, args.gpu_limit)):
        parser.error("Load limits must be 0..100")
    try:
        if serving:
            if (
                os.getenv("LISEUR_SETUP_PARAKEET") == "1"
                and args.engine in ("auto", "parakeet", "hybrid")
                and not args.ggml
                and not os.getenv("LISEUR_PARAKEET_MODEL_DIR")
                and not (engines.PARAKEET / "encoder.int8.onnx").is_file()
            ):
                subprocess.run(["liseur-transcribe-setup", "parakeet"], check=True)
            return serve(args)
        return transcribe(args)
    except KeyboardInterrupt:
        return 130
    except (
        OSError,
        ValueError,
        RuntimeError,
        ImportError,
        KeyError,
        subprocess.CalledProcessError,
    ) as e:
        print(f"liseur-transcribe: {e}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
