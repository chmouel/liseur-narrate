# liseur-transcribe

Native Go QuartzNet CTC forced alignment server powered by ONNX Runtime.
Matches an audiobook (`.m4b` or ordered `.mp3`/`.ogg`/`.opus` tracks) directly
to its EPUB and emits `.transcribe` v1 word and passage timings compatible with
[Liseur Sync](https://github.com/chmouel/liseur-sync). Both originals remain
intact.

## Install and run

Requires Go 1.26+, FFmpeg, ffprobe, and ONNX Runtime (`libonnxruntime.so`).
No Python or Node.js runtime is required.

```sh
scripts/setup ort        # downloads ONNX Runtime shared library
go build -o liseur-transcribe ./cmd/liseur-transcribe
./liseur-transcribe serve --bind 127.0.0.1 --port 8765
```

Language models (~76 MB each) are downloaded on demand on first use with
SHA-256 verification and cached persistently under
`${XDG_CACHE_HOME:-~/.cache}/liseur-transcribe/models/quartznet15x5-<lang>/`.
To pre-download French and English ahead of time, run `scripts/setup`.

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

Set `-e LISEUR_ALLOW_DOWNLOAD=0` with pre-populated models in
`/data/cache/liseur-transcribe/models/` (or `-e LISEUR_MODEL_DIR=/model`) to run
completely offline.

## Acoustic models

Standardises on Storyteller's **QuartzNet 15×5 FP32 ONNX** exports (one shared
inference implementation and alignment pipeline; one model session loaded at a
time):

- French: [`storyteller-platform/quartznet15x5-fr`](https://huggingface.co/storyteller-platform/quartznet15x5-fr) (CC-BY-4.0)
- English: [`storyteller-platform/quartznet15x5-en`](https://huggingface.co/storyteller-platform/quartznet15x5-en) (CC-BY-4.0)
- Italian: [`storyteller-platform/quartznet15x5-it`](https://huggingface.co/storyteller-platform/quartznet15x5-it) (CC-BY-4.0)
- Spanish: [`storyteller-platform/quartznet15x5-es`](https://huggingface.co/storyteller-platform/quartznet15x5-es) (CC-BY-4.0)
- Additional Storyteller QuartzNet 15×5 packs registered with verified SHA-256 checksums: `ar`, `ca`, `de`, `fo`, `hy`, `is`, `ja`, `kk`, `mt`, `pl`, `pt`, `ru`, `zh`.

See [docs/DESIGN.md](docs/DESIGN.md) for verified tensor contracts, language
precedence, and the `.transcribe` v1 format, and [docs/USAGE.md](docs/USAGE.md)
for server flags and API usage.

## License

MIT, see [LICENSE](LICENSE).
