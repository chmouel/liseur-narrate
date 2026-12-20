# Usage reference

## Setup

Install ONNX Runtime (and optionally pre-seed French and English QuartzNet models):

```sh
scripts/setup           # installs ONNX Runtime + fr and en models
scripts/setup ort       # installs ONNX Runtime only (models download on demand)
scripts/setup model it es  # pre-downloads specific language packs
```

Files are cached under `${XDG_CACHE_HOME:-~/.cache}/liseur-narrate`:
- `ort/libonnxruntime.so`
- `models/quartznet15x5-<lang>/{model.onnx,vocab.txt,config.json}`

## Server

```sh
liseur-narrate serve [flags]
```

Flags:

- `--bind` (default `127.0.0.1`): TCP address to bind (`0.0.0.0` in containers)
- `--port` (default `8765`): TCP port
- `--socket` (default `$XDG_RUNTIME_DIR/liseur-narrate.sock` or `~/.local/share/liseur-narrate.sock`): Unix socket for `/jobs/local`
- `--data-dir` (default `~/.local/share/liseur-narrate/jobs`): Persistent job and checkpoint directory
- `--cache-dir` (default `~/.cache/liseur-narrate`): Persistent QuartzNet model cache directory
- `--model-dir` (optional, env `LISEUR_MODEL_DIR`): Override with a single pre-mounted model directory
- `--ort-lib` (optional, env `LISEUR_ORT_LIB`): Path to `libonnxruntime.so`
- `--threads` (default half logical CPUs): ONNX Runtime intra-op CPU threads
- `--chunk-seconds` (default `30`, range `10..300`): Maximum audio chunk length
- `--cpu-limit` (default `90`, `0` disables): Pause chunk scheduling above system CPU busy percent
- `--retention` (default `24h`): Retention duration for finished, failed, and mismatched jobs. Paused jobs never expire; resume or delete them yourself
- `--language` (optional): Default fallback language code (e.g. `fr`, `en`, `it`, `es`)
- `--allow-download` (default `true`, env `LISEUR_ALLOW_DOWNLOAD=0` disables): Download missing language models on demand
- `-v`, `--verbose`: Log stage transitions, per-chunk progress/speed, and alignment summary to stderr

## HTTP API (v1)

Endpoints:

- `GET /healthz`
- `GET /openapi.yaml`
- `POST /pair` (first caller gets the pairing token; later calls get `409 already_paired`)
- `POST /jobs` (multipart fields: `epub` + `m4b`, or `epub` + repeated `tracks`; optional `?language=fr-FR&wait=1`)
- `POST /jobs/local` (Unix socket only; JSON body `{"epub":"...","m4b":"..."}` or `{"epub":"...","tracks":[...]}`)
- `GET /jobs/{id}`
- `GET /jobs/{id}/events` (SSE stream)
- `POST /jobs/{id}/pause`
- `POST /jobs/{id}/resume`
- `GET /jobs/{id}/result` (optional `?wait=1`, `?format=epub`)
- `DELETE /jobs/{id}`

Once paired, TCP requests other than `/healthz`, `/openapi.yaml` and `/pair`
need `Authorization: Bearer <token>`, or they get `401 unauthorized`. `/healthz`
reports `"paired": true|false`. If `pairing-token` is unreadable, malformed,
or a symbolic link, protected TCP requests are refused. To unpair, stop the
server, delete `pairing-token` from the data directory, and restart.

Submitting the same book, recording, and language again while a matching job is
queued, running, or paused returns that job instead of starting over. A paused
match is resumed. Once a job has finished, failed, or mismatched, a new
submission starts a fresh job.

A new job is refused with `507 insufficient_storage` when accepting it would
leave less than 1 GiB free on the data disk.

## Narrated EPUB

`GET /jobs/{id}/result?format=epub` returns a standalone EPUB 3 with
word-level media overlays and the recording embedded, so the book plays
read-along in Liseur, Thorium and other EPUB 3 readers without this server
or the `.narrate` file:

```sh
curl -fS 'http://127.0.0.1:8765/jobs/<id>/result?format=epub&wait=1' -o Book-narrated.epub
```

`scripts/narrate` does the whole round trip from the command line: it uploads
the book and recording, follows the job and downloads the narrated EPUB into
the current directory.

```sh
scripts/narrate Book.epub Book.m4b              # or a directory of .mp3/.ogg/.opus tracks
scripts/narrate -l fr -o out/ Book.epub tracks/
scripts/narrate -s http://host:8765 -t "$TOKEN" Book.epub Book.m4b
scripts/narrate -j <id>                         # follow or re-download an existing job
```

It refuses books the export would reject (EPUB 2, encrypted, fixed-layout,
already narrated) before uploading. For an EPUB 2 book it offers to convert a
copy to EPUB 3 with calibre's `ebook-convert`; `--convert` does that without
asking. Without arguments it picks both files with
`fzf` from the current directory. See `scripts/narrate --help`.

The first request builds it from the job's original EPUB, recording and
transcript; later requests reuse it until the job expires. Building never
reruns alignment and never changes the originals. AAC (M4B), MP3 and Opus
audio is copied unchanged and tracks stay separate files; other codecs are
re-encoded to AAC. Response headers report `X-Overlay-Word-Coverage`,
`X-Overlay-Passage-Fallbacks`, `X-Overlay-Unaligned-Ms`, `X-Overlay-Cues` and
any `X-Overlay-Warnings`, such as exceeding the 150,000 cues Liseur plays.

Errors: `403 local_export` for a local-file job requested over TCP (use the
Unix socket), `409 inputs_changed` when the EPUB or recording no longer match
the job, `422 unsupported_epub` for EPUB 2, encrypted, signed or fixed-layout
books and books that already have media overlays, and `507
insufficient_storage` when the export would not fit on the data disk. A
failed export leaves the transcript downloadable.
