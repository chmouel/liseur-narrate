# liseur-transcribe

Align an M4B audiobook with the matching EPUB. Both files are required.
The CLI or private server produces one UTF-8 `.transcribe` file with timed
words and EPUB passages. Neither original file is modified.

## Install on Linux

Use Python 3.12, uv, FFmpeg and ffprobe. The GPU build also needs a Vulkan
driver and loader, glslc, a C++ compiler, CMake and Ninja. Setup uses Bash,
curl, sha256sum, tar and bzip2.

```sh
uv sync --locked --python 3.12
scripts/setup hybrid
uv run --offline liseur-transcribe "Book.m4b" "Book.epub" --language fr
```

Setup downloads and verifies the selected models and builds whisper.cpp for
Vulkan. It reuses files already installed under
`$XDG_CACHE_HOME/liseur-transcribe` (default `~/.cache/liseur-transcribe`).
Use `scripts/setup parakeet` or `scripts/setup vulkan` for one engine.
No models are downloaded during transcription. For an existing installation
of faster-whisper, `--engine whisper --model small` uses its local model cache.
Use `--ggml /path/to/ggml-small.bin` with a local Vulkan-enabled whisper-cli
to supply your own multilingual Whisper model.

The result goes next to the source as `Book.transcribe`. Use `-o FILE` to
choose a different destination. Existing results are never overwritten.
The destination must support file locks and hard links.

## How matching works

Use the same language and edition. For recordings of at least ten minutes,
the tool checks up to three short samples from the interior of the book
before starting a full transcription. At least one sample must contain
three five-word sequences unique in the book. Resuming a checkpoint skips
this initial check.

The final pass follows distinctive phrases in reading order and matches
individual words in the gaps. It ignores case, accents and punctuation.
At least half the normalized tokens on **each** side must match in order.
Uncertain passages are left out. A mismatch stops the job without publishing
a transcript. Abridgements, translations, noisy recordings and books without
word separators can fail these checks even if the titles match.

The reader follows the EPUB spine, skipping missing and non-linear entries.
It resolves standard XHTML entities locally and falls back to HTML parsing
for malformed chapters. If the container is missing or broken, the reader
can recover the reading order from a single OPF file. It limits individual
documents to 8 MiB, total text input to 32 MiB and the book to 600,000 tokens.

## Private HTTP server

```sh
uv run --offline liseur-transcribe serve --bind 127.0.0.1 --port 8765
```

Replace loopback with the server's private LAN or Tailscale IP for access
from another machine. There is **no authentication or TLS**. Anyone who
can reach the port can submit jobs, and anyone with a job ID can control
or download that job. Only use this on a trusted network.

Upload both files and wait for the transcript in one request. The server
streams uploads to disk, with an 8 GiB combined limit.

```sh
curl -fS -F 'm4b=@Book.m4b' -F 'epub=@Book.epub' \
  'http://127.0.0.1:8765/jobs?language=fr&wait=1' -o Book.transcribe
```

For long jobs, omit `wait=1` on upload to get the job ID immediately.
Keep this ID to check progress or reconnect after a restart.

```sh
base=http://127.0.0.1:8765
id=$(curl -fsS -F 'm4b=@Book.m4b' -F 'epub=@Book.epub' \
  "$base/jobs?language=fr" | jq -er .id)
echo "$id"
curl -fS "$base/jobs/$id/result?wait=1" -o Book.transcribe
```

The download waits for completion. Disconnecting after submission leaves
the job running. Repeat the download with the same ID at any time.

```sh
curl -fsS "$base/jobs/$id" | jq
curl -fsS -X POST "$base/jobs/$id/pause"
curl -fsS -X POST "$base/jobs/$id/resume"
```

- Asynchronous submission returns HTTP 202 and a job status URL in `Location`.
  Status includes `state`, `saved_ms`, `duration_ms` and `expires_at`
  (Unix seconds or null). The language query overrides the server default.
- One job runs at a time. Pause waits for in-flight chunks to finish.
  Resume a `paused` or `failed` job to continue from its last checkpoint.
  Check server logs for decoding or model errors.
- Without `?wait=1`, the result endpoint returns 409 and job status until
  the file is ready. A rejected pair returns 422 with state `mismatch` and
  an `error` explaining why. Submit a new pair to try again.
  Unknown and expired IDs return 404.
- Restart with the same settings and `--data-dir` (default
  `~/.local/share/liseur-transcribe/jobs`). Running and queued jobs
  automatically restart. Manually paused jobs stay paused. Interrupted
  uploads must be sent again.
- The server removes inputs, checkpoints and results 24 hours after
  completion, failure or pause. Cleanup runs on startup and once a minute.
  Queued and running jobs are protected.

## Progress and logging

The terminal bar shows saved audio time, percentage, speed and estimated
time remaining. Resume starts at the last saved offset. Speed and ETA
include time spent paused in this run.

- `-q` or `--quiet` prints only errors.
- `--no-progress` keeps the controls, pause messages and final summary.
- `-v` or `--verbose` logs each saved chunk with its engine and word count.
  This is also the default when stderr is redirected.

All status output goes to stderr. These flags can change between runs.

## Throughput and load

`--engine auto` uses both installed engines when available. Choose
`--engine hybrid` to require both. The GPU runs whisper.cpp Small Q5_1 and
the CPU runs Parakeet TDT 0.6B v3 INT8 on different chunks concurrently.
Whichever finishes first takes the next chunk. FFmpeg decodes one chunk
ahead and results are written in recording order.

For consistent model behavior across the entire recording, choose
`--engine vulkan`, `--engine parakeet` or `--engine whisper` (batched
faster-whisper CPU INT8). Language hints apply to Whisper only.
Parakeet detects language automatically and can change languages between
chunks. Hybrid chunk assignment varies with timing.

- `--threads N` controls CPU inference threads, defaulting to half the logical
  CPUs. The Vulkan worker also uses up to four host threads.
- `--chunk-seconds 30` limits the length of each job. A cut prefers a chapter
  boundary or a quiet point near the end. Longer chunks give more context
  and can increase memory use and pause latency.
- `--cpu-limit 90 --gpu-limit 85` pauses scheduling at the specified busy
  percentages. CPU usage is system-wide, including the transcriber. GPU
  usage is sampled between GPU jobs on Linux drivers exposing
  `gpu_busy_percent`, including AMD. Missing counters are ignored. Set either
  limit to zero to disable it. Paused jobs check again every second.

For a local CLI run, use the PID printed at startup from another terminal.

```sh
kill -USR1 PID   # pause after current chunks
kill -USR2 PID   # resume when load permits
```

Ctrl+C or SIGTERM finishes outstanding chunks and stops. Repeat the command
to resume from the last complete chunk in `Book.transcribe.part`. The
two input hashes, chapter metadata, engines, language and chunk size must
match. A crash can lose in-flight work. Already flushed chunks survive.

## File format v1

Each line is an independent JSON object. The first is a header with
`format` set to `liseur-transcribe`, integer `version`, `audio_sha256` for
the original recording, `epub_sha256` for the exact EPUB bytes,
container `duration_ms`, `chapters` (title and start/end
milliseconds), requested `language` or null, `engines` and `chunk_seconds`.
The header also includes `alignment` with the number of `passages`, the
fractions of tokens matched on each side (`matched_text`, `matched_speech`)
and the fraction of book tokens within accepted passages (`passage_coverage`).
These measure coverage, not timing accuracy.

Each following line describes a decoded chunk, including silence.

```json
{"start_ms":0,"end_ms":30000,"engine":"parakeet-tdt-0.6b-v3-int8","words":[{"text":"Bonjour.","start_ms":320,"end_ms":800,"confidence":0.987}],"passages":[]}
```

A passage belongs to the chunk containing its start and can end in a later
chunk. It includes the EPUB archive path `href`, exact normalized quote
`text`, `start_offset` and `end_offset` in UTF-16 code units within that chapter,
`start_ms`, `end_ms`, and `match` (matched tokens divided by the longer span).
Chapter text uses NFC, collapses whitespace within blocks and separates
blocks with a newline. Hidden elements and explicit EPUB notes are skipped.
The output contains book text and should be kept private.

All time intervals are absolute milliseconds, start inclusive and end exclusive.
The final decoded time can differ slightly from the container duration.
Words are whitespace-delimited with attached punctuation. Timing is estimated.
An optional `estimated_end: true` flags a repaired zero-length or overlapping
interval. Confidence is a model-specific score from zero to one. Avoid
comparing scores across engines.

```sh
jq -r '.words[]?.text' Book.transcribe | paste -sd ' '
jq -c '.passages[]?' Book.transcribe | head
```

## Development

Run `uv run pytest`, `uv run ruff check .` and `shellcheck scripts/setup`.
The tests use synthetic data and do not require model downloads.

The optional [Parakeet model](https://huggingface.co/nvidia/parakeet-tdt-0.6b-v3)
was trained by NVIDIA and distributed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
Setup uses the sherpa-onnx project's quantized ONNX export.
