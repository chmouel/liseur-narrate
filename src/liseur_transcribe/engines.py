"""Local speech engines. All offsets returned here are relative milliseconds."""

import hashlib
import json
import math
import os
import shutil
import subprocess
import tempfile
import wave
from pathlib import Path

import numpy as np

CACHE = Path(os.getenv("XDG_CACHE_HOME", Path.home() / ".cache")) / "liseur-transcribe"
PARAKEET = Path(
    os.getenv("LISEUR_PARAKEET_MODEL_DIR")
    or CACHE / "models/sherpa-onnx-nemo-parakeet-tdt-0.6b-v3-int8"
)
GGML = CACHE / "models/ggml-small-q5_1.bin"
WHISPER_CLI = CACHE / "bin/whisper-cli"
RATE = 16000


def group_tokens(tokens):
    """Join subwords before decoding split UTF-8 bytes from whisper.cpp JSON."""
    current = []
    for token in tokens:
        if current and token[0][:1].isspace() and any(t[0].strip() for t in current):
            yield word(current)
            current = []
        current.append(token)
    if current and any(t[0].strip() for t in current):
        yield word(current)


def word(parts):
    text = "".join(p[0] for p in parts).strip()
    return (
        text.encode("utf8", "surrogateescape").decode("utf8", "replace"),
        parts[0][1],
        parts[-1][2],
        sum(p[3] for p in parts) / len(parts),
    )


def timed_words(tokens, start, end):
    """Resolve coincident and overlapping token boundaries within a chunk."""
    cursor = start
    words = list(tokens)
    for i, (text, a, b, confidence) in enumerate(words):
        if not text.strip() or not all(math.isfinite(x) for x in (a, b, confidence)):
            continue
        left = max(cursor, start + round(a))
        if left >= end:
            continue
        # Whisper can assign the first word of a phrase identical start and
        # end times. Use the next onset, without stretching across pauses.
        finish = start + round(b)
        estimated = finish <= left
        if estimated:
            following = words[i + 1][1] if i + 1 < len(words) else None
            finish = left + 200
            if following is not None and math.isfinite(following):
                finish = min(finish, start + round(following))
        cursor = min(end, max(left + 1, finish))
        yield {
            **({"estimated_end": True} if estimated else {}),
            "text": text.strip(),
            "start_ms": left,
            "end_ms": cursor,
            "confidence": round(min(1, max(0, confidence)), 4),
        }


def samples(pcm):
    return np.frombuffer(pcm, dtype="<i2").astype(np.float32) / 32768


class Parakeet:
    name = "parakeet-tdt-0.6b-v3-int8"

    def __init__(self, threads):
        import sherpa_onnx

        if not (PARAKEET / "encoder.int8.onnx").is_file():
            raise ValueError("Missing Parakeet model. Run scripts/setup parakeet")
        self.model = sherpa_onnx.OfflineRecognizer.from_transducer(
            **{
                part: str(PARAKEET / f"{part}.int8.onnx")
                for part in ("encoder", "decoder", "joiner")
            },
            tokens=str(PARAKEET / "tokens.txt"),
            model_type="nemo_transducer",
            num_threads=threads,
        )

    def __call__(self, pcm):
        stream = self.model.create_stream()
        stream.accept_waveform(RATE, samples(pcm))
        self.model.decode_stream(stream)
        r = stream.result
        return group_tokens(
            (token, t * 1000, (t + duration) * 1000, math.exp(logp))
            for token, t, duration, logp in zip(
                r.tokens, r.timestamps, r.durations, r.ys_log_probs, strict=True
            )
        )


class Whisper:
    def __init__(self, threads, language, model):
        os.environ["HF_HUB_OFFLINE"] = "1"
        from faster_whisper import BatchedInferencePipeline, WhisperModel

        self.name = f"faster-whisper-{model}-int8"
        self.language = language
        self.pipeline = BatchedInferencePipeline(
            model=WhisperModel(
                model,
                device="cpu",
                compute_type="int8",
                cpu_threads=threads,
                local_files_only=True,
            )
        )

    def __call__(self, pcm):
        segments, _ = self.pipeline.transcribe(
            samples(pcm),
            language=self.language,
            beam_size=1,
            batch_size=4,
            word_timestamps=True,
            vad_filter=True,
        )
        return (
            (w.word, 1000 * w.start, 1000 * w.end, w.probability)
            for segment in segments
            for w in segment.words
        )


class Vulkan:
    name = "whisper.cpp-small-q5_1-vulkan"

    def __init__(self, threads, language, ggml):
        self.model = ggml or GGML
        if ggml:
            with ggml.open("rb") as f:
                self.name = (
                    "whisper.cpp-vulkan-" + hashlib.file_digest(f, "sha256").hexdigest()
                )
        self.binary = (
            WHISPER_CLI if WHISPER_CLI.is_file() else shutil.which("whisper-cli")
        )
        if not self.binary or not self.model.is_file():
            raise ValueError(
                "Missing whisper-cli or GPU model. Run scripts/setup vulkan"
            )
        self.threads = threads
        self.language = language or "auto"

    def __call__(self, pcm):
        with tempfile.TemporaryDirectory() as tmp:
            src = Path(tmp) / "clip.wav"
            with wave.open(str(src), "wb") as w:
                w.setparams((1, 2, RATE, 0, "NONE", "NONE"))
                w.writeframes(pcm)
            out = Path(tmp) / "result"
            r = subprocess.run(
                [
                    self.binary,
                    "-m",
                    self.model,
                    "-l",
                    self.language,
                    "-t",
                    str(self.threads),
                    "-bs",
                    "1",
                    "-bo",
                    "1",
                    "-nf",
                    "-ojf",
                    "-f",
                    src,
                    "-of",
                    out,
                ],
                check=False,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.PIPE,
                start_new_session=True,
            )
            if r.returncode or b"using Vulkan" not in r.stderr:
                raise RuntimeError(
                    "Vulkan failed or unavailable: "
                    + r.stderr.decode(errors="replace")[-600:]
                )
            data = json.loads(
                out.with_suffix(".json").read_text(errors="surrogateescape")
            )
        for segment in data["transcription"]:
            yield from group_tokens(
                (t["text"], t["offsets"]["from"], t["offsets"]["to"], t["p"])
                for t in segment["tokens"]
                if t["id"] < 50257 and "offsets" in t
            )


def select(args):
    kind = args.engine
    if kind == "auto":
        if args.ggml and not (WHISPER_CLI.is_file() or shutil.which("whisper-cli")):
            raise ValueError("--ggml requires a Vulkan-enabled whisper-cli")
        gpu = (args.ggml or GGML.is_file()) and (
            WHISPER_CLI.is_file() or shutil.which("whisper-cli")
        )
        cpu = (PARAKEET / "encoder.int8.onnx").is_file()
        if gpu:
            kind = "hybrid" if cpu else "vulkan"
        else:
            kind = "parakeet" if cpu else "whisper"
    engines = []
    if kind in ("hybrid", "vulkan"):
        engines.append(Vulkan(min(4, args.threads), args.language, args.ggml))
    if kind in ("hybrid", "parakeet"):
        engines.append(Parakeet(args.threads))
    if kind == "whisper":
        engines.append(Whisper(args.threads, args.language, args.model))
    return engines
