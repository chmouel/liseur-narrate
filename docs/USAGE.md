# Usage reference

## Setup

Download ONNX Runtime and the MMS forced-aligner FP32 ONNX model:

```sh
scripts/setup
```

Files are cached under `${XDG_CACHE_HOME:-~/.cache}/liseur-transcribe`:
- `models/mms-fa/model.onnx` + `vocab.json`
- `ort/libonnxruntime.so`

## Server

```sh
liseur-transcribe serve [flags]
```

Flags:

- `--bind` (default `127.0.0.1`): TCP address to bind (use `0.0.0.0` in containers)
- `--port` (default `8765`): TCP port
- `--socket` (default `$XDG_RUNTIME_DIR/liseur-transcribe.sock` or `~/.local/share/liseur-transcribe.sock`): Unix socket for `/jobs/local`
- `--data-dir` (default `~/.local/share/liseur-transcribe/jobs`): Persistent job and checkpoint directory
- `--model-dir` (default `$LISEUR_MODEL_DIR` or `~/.cache/liseur-transcribe/models/mms-fa`): Model directory
- `--ort-lib` (default `$LISEUR_ORT_LIB` or auto-discovered): Path to `libonnxruntime.so`
- `--threads` (default half logical CPUs): ONNX Runtime intra-op CPU threads
- `--chunk-seconds` (default `30`, range `10..300`): Maximum audio chunk length
- `--cpu-limit` (default `90`, `0` disables): Pause chunk scheduling above system CPU busy percent
- `--retention` (default `24h`): Retention duration for finished, paused, failed, and mismatched jobs
- `--language` (optional): Default 2-3 letter lowercase language code

## HTTP API (v1)

Endpoints:

- `GET /healthz`
- `GET /openapi.yaml`
- `POST /jobs` (multipart fields: `epub` + `m4b`, or `epub` + repeated `tracks` in playback order; optional `?language=fr&wait=1`)
- `POST /jobs/local` (Unix socket only; JSON body `{"epub":"...","m4b":"..."}` or `{"epub":"...","tracks":[...]}`)
- `GET /jobs/{id}`
- `GET /jobs/{id}/events` (SSE stream)
- `POST /jobs/{id}/pause`
- `POST /jobs/{id}/resume`
- `GET /jobs/{id}/result` (optional `?wait=1`)
- `DELETE /jobs/{id}`

### Synchronous upload

```sh
curl -fS -F 'm4b=@Book.m4b' -F 'epub=@Book.epub' \
  'http://127.0.0.1:8765/jobs?language=fr&wait=1' -o Book.transcribe
```

### Multi-track upload

```sh
curl -fS -F 'epub=@Book.epub' -F 'tracks=@01.mp3' -F 'tracks=@02.mp3' \
  'http://127.0.0.1:8765/jobs?wait=1' -o Book.transcribe
```

### Asynchronous job + resume

```sh
base=http://127.0.0.1:8765
id=$(curl -fsS -F 'm4b=@Book.m4b' -F 'epub=@Book.epub' "$base/jobs?language=fr" | jq -er .id)
curl -fsS "$base/jobs/$id" | jq
curl -fsS -X POST "$base/jobs/$id/pause"
curl -fsS -X POST "$base/jobs/$id/resume"
curl -fS "$base/jobs/$id/result?wait=1" -o Book.transcribe
```
