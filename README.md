<p align="center"><img src="docs/brand/icon.png" alt="" width="128" height="128"></p>

# liseur-narrate

liseur-narrate listens to an audiobook and finds where each word lands in the
ebook. Give it an EPUB and its recording (one `.m4b`, or `.mp3`/`.ogg`/`.opus`
tracks in order) and it gives you back one of two things:

- a `.narrate` timing file, which [Liseur Sync](https://github.com/chmouel/liseur-sync)
  uses to highlight passages as you listen and to keep your reading and
  listening positions in step;
- a standalone EPUB 3 with the audio inside and word-by-word highlighting,
  which plays read-along in Liseur, Thorium and other EPUB 3 readers.

If you only have the EPUB, liseur-narrate can use OpenAI to read it aloud
and save a chaptered `.m4b` with a narrator and character voices.

With `--multilingual`, liseur-narrate keeps the original EPUB 3 book and
its translations in one multi-rendition file.

Your original EPUB and recording are never modified. Liseur Sync explains
[why it keeps them separate](https://chmouel.github.io/liseur-sync/narrate/#why-separate).

It is a small Go server. Speech recognition runs on the CPU with ONNX Runtime
and QuartzNet models, so you need no GPU, Python or Node.js.

## Run it with Docker Compose

This is the easy way: FFmpeg and ONNX Runtime come with the image.

```sh
curl -fsSLO https://raw.githubusercontent.com/chmouel/liseur-narrate/main/compose.yaml
docker compose up -d
curl http://127.0.0.1:8765/healthz
```

The first alignment in a new language downloads that language's model (about
76 MB) into the `narrate-models` volume. Jobs and their checkpoints live in
`narrate-data`, so a restart picks up where it stopped.

Without Compose:

```sh
docker run --rm -p 127.0.0.1:8765:8765 \
  -v narrate-data:/data \
  -v narrate-models:/data/cache/liseur-narrate \
  ghcr.io/chmouel/liseur-narrate:latest serve --bind 0.0.0.0 --port 8765
```

To align books fully offline, put the models in `/data/cache/liseur-narrate/models/`
(or mount one at `/model` with `-e LISEUR_MODEL_DIR=/model`) and set
`-e LISEUR_ALLOW_DOWNLOAD=0`.

## Build from source

You need Go 1.26 or later, FFmpeg with ffprobe, and the ONNX Runtime shared
library. `scripts/setup ort` fetches the library for you.

```sh
scripts/setup ort
go build -o liseur-narrate ./cmd/liseur-narrate
./liseur-narrate serve --bind 127.0.0.1 --port 8765
```

Models download on first use, are checked against their SHA-256, and stay in
`${XDG_CACHE_HOME:-~/.cache}/liseur-narrate/models/`. Run `scripts/setup` to
fetch French and English up front.

## Generate an audiobook

Set `OPENAI_API_KEY` in the server environment. Generation sends the text to
OpenAI and uses your paid API account. Try a preview of up to 500 words or
2,500 characters before recording the whole book.

```sh
scripts/audiobook --language fr-FR --preview Book.epub
scripts/audiobook --language fr-FR Book.epub
```

Use `--single-voice` for one narrator. The [usage guide](docs/USAGE.md#generate-an-audiobook)
covers voice choices, Docker setup and resuming a job.

## Narrate a book

`scripts/narrate` does the whole round trip: it uploads the book and the
recording, shows progress and saves `Book-narrated.epub` in the current
directory.

```sh
scripts/narrate Book.epub Book.m4b
scripts/narrate -l fr Book.epub tracks/
```

It stops before uploading anything the export would reject. Given an EPUB 2
book, it offers to convert a copy to EPUB 3 with calibre's `ebook-convert`
first; `--convert` says yes up front, for scripts. Run
`scripts/narrate --help` for the other options.

With plain curl, ask for the `.narrate` file:

```sh
curl -fS \
  -F 'm4b=@Book.m4b' \
  -F 'epub=@Book.epub' \
  'http://127.0.0.1:8765/jobs?language=fr&wait=1' \
  -o Book.narrate
```

Then fetch `/jobs/<id>/result?format=epub` for the narrated EPUB. The
[usage guide](docs/USAGE.md#narrated-epub) covers that endpoint and the rest
of the API.

## Use it from Liseur Sync

Sync's own Compose setup already runs this server, so there is nothing to do
there. To run it on a faster computer instead, start it with
`LISEUR_NARRATE_BIND=0.0.0.0 docker compose up -d`. Then open
**Settings → Administration → Narration** in Liseur Sync, enter
`http://that-computer:8765`, save and restart Sync. The
[Sync deployment guide](https://github.com/chmouel/liseur-sync/blob/main/docs/deployment.md#narration-server)
has the details.

The server speaks plain HTTP. Only bind it to `0.0.0.0` on a network you
trust.

### Pairing

The first time Liseur Sync connects, it asks the server for a secret token
and sends it with every request from then on. After that the server refuses
any other client over TCP. Until something pairs, the server stays open, so
curl works as above. Requests over the Unix socket never need the token.

To pair with a different client, stop the server, delete the `pairing-token`
file in the jobs folder (`/data/liseur-narrate/jobs/` in Docker,
`~/.local/share/liseur-narrate/jobs/` otherwise) and start it again.

## Models

The server runs the QuartzNet 15×5 ONNX models that the Storyteller project
publishes on Hugging Face under CC-BY-4.0. It has verified checksums for
French, English, Italian, Spanish, German, Portuguese, Catalan, Polish,
Russian, Arabic, Faroese, Armenian, Icelandic, Japanese, Kazakh, Maltese and
Chinese. [docs/DESIGN.md](docs/DESIGN.md) lists each model and describes the
`.narrate` format; [docs/USAGE.md](docs/USAGE.md) covers server flags and the
HTTP API.

## Thanks

[Storyteller](https://storyteller-platform.dev/) made this possible. Its
team trained and published the QuartzNet models this server runs, and its
aligner, `@storyteller/align`, showed how far CTC forced alignment alone can
go. Much of the approach here follows its lead.

[BookOrbit](https://github.com/bookorbit/bookorbit) builds EPUB 3 Media
Overlay editions from a plain EPUB and its audiobook. Seeing that work in a
reading app is what led to the narrated EPUB export here.

## License

MIT, see [LICENSE](LICENSE).
