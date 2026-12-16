# Usage reference

## Models

Setup caches models under `$XDG_CACHE_HOME/liseur-transcribe` (default
`~/.cache/liseur-transcribe`). To use a local faster-whisper model, choose
`--engine whisper --model small`. Use `--ggml /path/to/ggml-small.bin` with
a Vulkan-enabled whisper-cli to supply a multilingual Whisper model.
The output destination must support file locks and hard links.

## Private HTTP server

```sh
uv run --offline liseur-transcribe serve --bind 127.0.0.1 --port 8765
```

Replace loopback with the server's private LAN or Tailscale IP for access
from another machine. There is **no authentication or TLS**. Anyone who
can reach the port can submit jobs, and anyone with a job ID can control
or download that job. Only use this on a trusted network.

Upload the EPUB and audio and wait for the transcript in one request. The server
streams uploads to disk, with an 8 GiB combined limit.

```sh
curl -fS -F 'm4b=@Book.m4b' -F 'epub=@Book.epub' \
  'http://127.0.0.1:8765/jobs?language=fr&wait=1' -o Book.transcribe
```

For a split audiobook, repeat the `tracks` field in playback order. The
server accepts up to 1,000 MP3, OGG or Opus tracks and produces one
transcript. Check for `tracks` in the `transfers` array from `/healthz`.

```sh
curl -fS -F 'epub=@Book.epub' -F 'tracks=@01.mp3' -F 'tracks=@02.mp3' \
  'http://127.0.0.1:8765/jobs?wait=1' -o Book.transcribe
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
- The server deletes uploads, checkpoints and results 24 hours after
  completion, failure or pause. To remove them sooner, run
  `curl -fsS -X DELETE "$base/jobs/$id"`. Active jobs return HTTP 409.

### Local files

If the server can read both files, submit their absolute paths over the
Unix socket. Keep them in place until the job finishes. Cleanup leaves
the originals alone.

```sh
socket="${XDG_RUNTIME_DIR:-$HOME/.local/share}/liseur-transcribe.sock"
curl -fsS --unix-socket "$socket" \
  -H 'Content-Type: application/json' \
  -d '{"epub":"/books/Book.epub","m4b":"/books/Book.m4b"}' \
  http://localhost/jobs/local
```

For a split audiobook replace the `m4b` field with an ordered array of
absolute paths such as `"tracks":["/books/01.mp3","/books/02.mp3"]`.

Use `serve --socket PATH` to change the socket location. Anyone with
access to the socket can submit files the server can read. If the server
returns HTTP 422 for an inaccessible path, upload both files instead.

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
