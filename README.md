# liseur-transcribe

Native Go CTC forced alignment server powered by ONNX Runtime. Matches an
audiobook (`.m4b` or ordered `.mp3`/`.ogg`/`.opus` tracks) directly to its
EPUB and emits `.transcribe` v1 word and passage timings compatible with
[Liseur Sync](https://github.com/chmouel/liseur-sync). Both originals remain
intact.

## Install and run

Requires Go 1.26+, FFmpeg, ffprobe, and ONNX Runtime (`libonnxruntime.so`).
No Python or Node.js runtime is required.

```sh
scripts/setup            # downloads ONNX Runtime + MMS forced-aligner FP32 ONNX model
go build -o liseur-transcribe ./cmd/liseur-transcribe
./liseur-transcribe serve --bind 127.0.0.1 --port 8765
```

Submit a book and wait for the `.transcribe` v1 output:

```sh
curl -fS \
  -F 'm4b=@Book.m4b' \
  -F 'epub=@Book.epub' \
  'http://127.0.0.1:8765/jobs?language=fr&wait=1' \
  -o Book.transcribe
```

The server has no authentication or TLS. Run it only on a trusted network.

## Container

```sh
docker compose up -d
```

Or run directly:

```sh
docker run --rm -p 127.0.0.1:8765:8765 \
  -v transcribe-data:/data \
  -v transcribe-models:/data/cache/liseur-transcribe \
  ghcr.io/chmouel/liseur-transcribe:latest serve --bind 0.0.0.0 --port 8765
```

The container downloads the MMS model once into `transcribe-models` when
`LISEUR_SETUP_MODEL=1` (default) and persists jobs and checkpoints in
`transcribe-data`. Mount a pre-populated model directory at `/model` with
`-e LISEUR_MODEL_DIR=/model -e LISEUR_SETUP_MODEL=0` to run completely offline.

## Model

Production model: [`onnx-community/mms-300m-1130-forced-aligner-ONNX`](https://huggingface.co/onnx-community/mms-300m-1130-forced-aligner-ONNX)
(ONNX export of Meta's Massively Multilingual Speech forced aligner,
1,130+ languages including French and English, licensed under
[CC BY-NC 4.0](https://creativecommons.org/licenses/by-nc/4.0/)).

See [docs/DESIGN.md](docs/DESIGN.md) for the verified tensor signatures,
alignment pipeline, and `.transcribe` v1 contract, and
[docs/USAGE.md](docs/USAGE.md) for API and server configuration details.

## License

MIT, see [LICENSE](LICENSE).
