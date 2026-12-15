# liseur-transcribe

liseur-transcribe matches an M4B audiobook to an EPUB and writes word
and passage timings to a `.transcribe` file. Both originals stay intact.

## Install and run

On Linux, install Python 3.12, uv, FFmpeg and ffprobe. The GPU setup also
requires a Vulkan driver and loader, glslc, a C++ compiler, CMake and Ninja.
Setup uses Bash, curl, sha256sum, tar and bzip2.

```sh
uv sync --locked --python 3.12
scripts/setup hybrid
uv run --offline liseur-transcribe "Book.m4b" "Book.epub" --language fr
```

Setup downloads the models and builds whisper.cpp for Vulkan. Use
`scripts/setup parakeet` or `scripts/setup vulkan` to install one engine.
Models are cached locally and are not downloaded during transcription.

The result is saved as `Book.transcribe` beside the audiobook. Use `-o FILE`
to choose another destination. Existing files are not overwritten. Use
matching editions and languages for the audiobook and EPUB. Abridged or
noisy recordings may not align. The output contains book text, so keep it
private.

The default engine uses CPU and GPU together when available. Run
`uv run --offline liseur-transcribe --help` for engine and load options.
You can stop a run with Ctrl+C and repeat the command to resume it.

## Container

```sh
docker run --rm -p 127.0.0.1:8765:8765 \
  -v transcribe-data:/data \
  -v transcribe-models:/data/cache/liseur-transcribe \
  ghcr.io/chmouel/liseur-transcribe:latest serve
```

The container downloads Parakeet once into `transcribe-models` and keeps
jobs in `transcribe-data`. Set `-e LISEUR_SETUP_PARAKEET=0` to skip downloads.

To use your own model, add `-v /srv/models/parakeet:/model:ro` and
`-e LISEUR_PARAKEET_MODEL_DIR=/model`. Mount the directory containing
the three int8 ONNX files and `tokens.txt`.

## Server

```sh
uv run --offline liseur-transcribe serve --bind 127.0.0.1 --port 8765
```

The server has no authentication or TLS. Use it only on a trusted network.
[Liseur Sync](https://github.com/chmouel/liseur-sync) finds it on port 8765.

```sh
curl -fS -F 'm4b=@Book.m4b' -F 'epub=@Book.epub' \
  'http://127.0.0.1:8765/jobs?language=fr&wait=1' -o Book.transcribe
```

See the [usage reference](docs/USAGE.md) for asynchronous jobs, resume
and configuration. The [design](docs/DESIGN.md) describes alignment and the
file format. See [Contributing](CONTRIBUTING.md) for development checks.

The optional [Parakeet model](https://huggingface.co/nvidia/parakeet-tdt-0.6b-v3)
was trained by NVIDIA and distributed under [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).
Setup uses the sherpa-onnx project's quantized ONNX export.

## License

MIT, see [LICENSE](LICENSE).
