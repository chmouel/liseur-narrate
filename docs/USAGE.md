# Usage reference

## Setup

From a checkout, run `docker compose up -d --build` to build the image with
FFmpeg and ONNX Runtime. Export `OPENAI_API_KEY` first to enable translation
and audiobook generation. Leave it unset for alignment alone. Compose binds
to localhost by default. Keep the HTTP server on a trusted network.

To run from source, use Go 1.26 or later. Install FFmpeg with ffprobe for
audio jobs. From the repository root, run

```sh
go build -o liseur-narrate ./cmd/liseur-narrate
./liseur-narrate serve
```

For alignment, the first job in a language downloads its QuartzNet model.
Set `LISEUR_ALLOW_DOWNLOAD=0` to work offline with previously cached models.
The [design notes](DESIGN.md) list supported languages.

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
- `--text-model` (default `gpt-6-luna`) for translation and character analysis via OpenAI Responses
- `--audio-model` (default `gpt-audio-1.5`) for WAV speech via OpenAI Chat Completions
- `--narration-instruction` (optional) for delivery guidance shared by all speakers
- `--allow-download` (default `true`, env `LISEUR_ALLOW_DOWNLOAD=0` disables): Download missing language models on demand
- `-v`, `--verbose`: Log stage transitions, per-chunk progress/speed, and alignment summary to stderr

## HTTP API (v1)

Endpoints:

- `GET /healthz`
- `GET /openapi.yaml`
- `POST /pair` (first caller gets the pairing token; later calls get `409 already_paired`)
- `POST /jobs` (multipart fields: `epub` + `m4b`, or `epub` + repeated `tracks`; optional `?language=fr-FR&wait=1`)
- `POST /jobs/translate` (multipart `epub` and optional `glossary` JSON file, required `?language=fr`)
- `POST /jobs/generate` (multipart `epub` and optional `voices` JSON file)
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

## Translate an EPUB

Set `OPENAI_API_KEY` on the server. Translation sends book text to OpenAI
and uses your paid API account. Choose one target language per job.
The model uses the EPUB language and the source text to identify the original
language. Translation works independently of the speech models.

```sh
scripts/translate -l fr --preview Book.epub
scripts/translate -l fr Book.epub
scripts/translate -l pt-BR --quality standard -o Portuguese.epub Book.epub
printf '%s\n' '{"The Watch":"La Garde","Blackwood":"Blackwood"}' > glossary.json
scripts/translate -l fr --glossary glossary.json -o Custom.epub Book.epub
scripts/translate --job JOB_ID -o Book-fr.epub
```

The helper needs Bash, curl and jq. It reads `LISEUR_NARRATE_URL` and
`LISEUR_NARRATE_TOKEN` or accepts `--server` and `--token-file`.
Use `--multilingual` (API `output=multilingual`) to keep the original and translations in one EPUB 3. Pass the result back with another target to add a language. Readers without rendition selection open the original. This mode requires a full translation.

The default output is `Book-fr.epub`. A paid preview translates only the
opening complete paragraphs that fit in 2,500 characters, including titles
and formatting markers. The rest of `Book-fr-preview.epub` stays in the
original language. A full job starts from the original book.

| Quality | How it translates |
| --- | --- |
| `fast` | Drafts groups of paragraphs with nearby text for context. |
| `standard` | Also samples the book for style, tracks characters and keeps a glossary and a running summary. |
| `literary` (default) | Also reviews each passage against the source, applies corrections and flags inconsistent terms and repeated passages. |

Use a UTF-8 EPUB 2 or 3 with XHTML chapters. Signed, encrypted and
already narrated books are unsupported. A single paragraph can be up to 32,000 bytes. The translator processes chapter
text, navigation labels and titles. Images, scripts and code are left alone.
Review the result before recording an audiobook. A translation can still
miss details, and grammatical inflections can trigger glossary warnings.

To use the API, upload the EPUB and optionally a JSON map of preferred
translations (up to 64 KiB). Add `wait=1` to download the EPUB directly.
Otherwise the server returns the job ID.

```sh
url=http://127.0.0.1:8765
curl -fsS -F epub=@Book.epub -F glossary=@glossary.json \
  "$url/jobs/translate?language=fr&quality=literary&preview=1"
```

Status and events report `kind: translate` and `result_type: epub`. The
`translation` object includes paragraph counts, warnings and cumulative
token usage. Download from `GET /jobs/{id}/result` with or without
`?format=epub`. Stop and resume with the same job ID.

```sh
id=JOB_ID
curl -fsS -X POST "$url/jobs/$id/pause"
curl -fsS -X POST "$url/jobs/$id/resume"
scripts/translate --job "$id" -o Book-fr.epub
```

Each job keeps its guide, drafts and editorial corrections in its
`translation/` directory. Resume reuses completed requests with matching
inputs and model. Changing the server's text model can repeat paid work.
Delete the job to remove these files before expiry.

## Generate an audiobook

Set `OPENAI_API_KEY` in the server environment before starting it.
Anyone who can submit jobs can spend money on that account. Keep the server private. Alignment works without a key.

The server sends book text to OpenAI. Previews also incur charges. Listen to a
preview of up to 500 words or 2,500 characters before generating a whole book.
The plan preserves the EPUB text, but the speech model can change words, and
its own transcript cannot verify the recording. See
[OpenAI's audio pricing](https://developers.openai.com/api/docs/models/gpt-audio-1.5).

The helper needs Bash, curl and jq. It uses `LISEUR_NARRATE_URL` and
`LISEUR_NARRATE_TOKEN` like `scripts/narrate`.

```sh
scripts/audiobook --language fr-FR --preview Book.epub
scripts/audiobook --language fr-FR Book.epub
scripts/audiobook --single-voice --language en-GB -o English.m4b Book.epub
printf '%s\n' '{"Claire":"coral","Paul":"echo"}' > voices.json
scripts/audiobook --narrator sage --voices voices.json Book.epub
scripts/audiobook --job JOB_ID
```

The default filenames are `Book-preview.m4b` and `Book.m4b`. When following
a job, the helper uses its ID as the base name. Use `-o` for another file or
directory. EPUB 2 and 3 text books work. Each nonempty spine document becomes
one chapter. You can later align the M4B with the original EPUB as a separate job.

The server uses the requested language, then the EPUB language, then the
server's `--language`, falling back to French. The default narrator is `alloy`.
The other voices are `ash`, `coral`, `echo`, `sage`, `shimmer` and `ballad`.
Use a character's ID, name or alias in the JSON file. The server keeps these
overrides on resume. Single voice skips analysis entirely.

The equivalent HTTP upload returns a job snapshot. Omit `voices` for automatic
casting. Set `single_voice=1` for narration only, or `wait=1` to download the
M4B directly.

```sh
url=http://127.0.0.1:8765
curl -fsS -F epub=@Book.epub -F voices=@voices.json \
  "$url/jobs/generate?language=fr-FR&preview=1&narrator=alloy"
```

Status and events include `kind: generate`, `result_type: m4b` and a
`generation` object with the chapter, clip counts, warnings and cumulative
token usage reported by OpenAI. Audio output tokens are part of the output
total. The helper prints the job ID and progress. Stopping the helper leaves
the server running. To interrupt or continue generation, use the same job ID.

```sh
id=JOB_ID
curl -fsS -X POST "$url/jobs/$id/pause"
curl -fsS -X POST "$url/jobs/$id/resume"
scripts/audiobook --job "$id" -o Book.m4b
```

Resume failed jobs before they expire. A new upload after failure starts over.
The server keeps the cast and source segments in `job-<id>/plan.json`.
Each WAV in `clips/` has a JSON file with its request, transcript and usage.
Resuming reuses matching clips and completed analysis. Changing the audio
model or narration instruction makes the server record the affected clips
again. Allow space for both the WAVs and a temporary uncompressed copy.
Delete the job to remove these files early.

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
