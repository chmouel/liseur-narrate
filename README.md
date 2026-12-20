<p align="center"><img src="docs/brand/icon.png" alt="" width="128" height="128"></p>

# liseur-narrate

Native Go QuartzNet CTC forced alignment server powered by ONNX Runtime.
Matches an audiobook (`.m4b` or ordered `.mp3`/`.ogg`/`.opus` tracks) directly
to its EPUB and emits `.narrate` v1 word and passage timings compatible with
[Liseur Sync](https://github.com/chmouel/liseur-sync), or a standalone EPUB 3
that plays read-along with word highlighting. Both originals remain
intact. Read [why Liseur keeps them separate](https://chmouel.github.io/liseur-sync/narrate/#why-separate).

## Install and run

Requires Go 1.26+, FFmpeg, ffprobe, and ONNX Runtime (`libonnxruntime.so`).
No Python or Node.js runtime is required.

```sh
scripts/setup ort        # downloads ONNX Runtime shared library
go build -o liseur-narrate ./cmd/liseur-narrate
./liseur-narrate serve --bind 127.0.0.1 --port 8765
```

Language models (~76 MB each) are downloaded on demand on first use with
SHA-256 verification and cached persistently under
`${XDG_CACHE_HOME:-~/.cache}/liseur-narrate/models/quartznet15x5-<lang>/`.
To pre-download French and English ahead of time, run `scripts/setup`.

Submit a book and wait for the `.narrate` v1 output:

```sh
curl -fS \
  -F 'm4b=@Book.m4b' \
  -F 'epub=@Book.epub' \
  'http://127.0.0.1:8765/jobs?language=fr&wait=1' \
  -o Book.narrate
```

Add `?format=epub` to the result URL to download a standalone EPUB 3 with
word-level read-along narration instead (see
[docs/USAGE.md](docs/USAGE.md#narrated-epub)).

The server has no TLS. Run it only on a trusted network. See
[Pairing](#pairing) for how it locks itself to one client.

## Deploy with Docker Compose

The easiest way to run it. You need Docker with the Compose plugin and nothing
else: FFmpeg and ONNX Runtime are in the image.

```sh
curl -fsSLO https://raw.githubusercontent.com/chmouel/liseur-narrate/main/compose.yaml
docker compose up -d
curl http://127.0.0.1:8765/healthz   # should answer ok
```

The first job for a language downloads its model (~76 MB) into the
`narrate-models` volume. Jobs and checkpoints live in `narrate-data`, so
a restart resumes where it stopped.

### Use it from Liseur Sync

- **Sync's own Compose setup** already includes this service. You don't need to
  do anything.
- **Another computer** (a faster desktop, say): start it with
  `LISEUR_NARRATE_BIND=0.0.0.0 docker compose up -d`, then in Liseur Sync
  open **Settings → Administration → Transcription**, enter
  `http://that-computer:8765`, save and restart Sync. See the
  [Liseur Sync guide](https://github.com/chmouel/liseur-sync/blob/main/docs/deployment.md#transcription-server).

The server has no TLS. Bind it to `0.0.0.0` only on a network you trust.

### Pairing

Liseur Sync pairs with the server on its own the first time it connects: it
asks for a secret token, saves it, and sends it with every request. From then
on the server refuses other clients over TCP. You don't need to set anything
up.

Until something pairs, the server stays open as before, so plain `curl` keeps
working. Requests over the Unix socket never need the token.

To pair with a different client, stop the server, delete the `pairing-token`
file from the jobs folder (`/data/liseur-narrate/jobs/` in Docker,
`~/.local/share/liseur-narrate/jobs/` otherwise) and start it again.

### Without Compose

```sh
docker run --rm -p 127.0.0.1:8765:8765 \
  -v narrate-data:/data \
  -v narrate-models:/data/cache/liseur-narrate \
  ghcr.io/chmouel/liseur-narrate:latest serve --bind 0.0.0.0 --port 8765
```

Set `-e LISEUR_ALLOW_DOWNLOAD=0` with pre-populated models in
`/data/cache/liseur-narrate/models/` (or `-e LISEUR_MODEL_DIR=/model`) to run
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
precedence, and the `.narrate` v1 format, and [docs/USAGE.md](docs/USAGE.md)
for server flags and API usage.

## License

MIT, see [LICENSE](LICENSE).
