# liseur-transcribe

liseur-transcribe aligns an M4B audiobook with its matching EPUB. It is a
lightweight alternative to Storyteller's alignment workflow, designed for
efficient local processing. It produces a compact `.transcribe` file with
timed words and passages, leaving the original files separate instead of
creating a large EPUB 3 with embedded audio.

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

`ghcr.io/chmouel/liseur-transcribe` is built for amd64 and arm64 on every
push to `main` and on `v*` tags.

```sh
scripts/setup hybrid
docker run --rm -p 8765:8765 \
  -v "$HOME/.cache/liseur-transcribe:/data/cache" \
  ghcr.io/chmouel/liseur-transcribe:latest serve
```

Mount the cache prepared by `scripts/setup` so the models are available. The
container has no GPU access, so the Vulkan engine is unavailable and the
default selection falls back to the CPU engine. The entrypoint runs
`liseur-transcribe`, so pass a subcommand. Without `--bind` the server listens
on the container's private address, which `-p` forwards.

## Server

```sh
uv run --offline liseur-transcribe serve --bind 127.0.0.1 --port 8765
```

The server has no authentication or TLS. Use it only on a trusted network.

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
