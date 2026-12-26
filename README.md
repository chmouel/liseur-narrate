> [!WARNING]
> This has been merged back directly into [liseur-sync](https://github.com/chmouel/liseur-sync). Please use that repository instead.
> if you need multiple servers, you can run multiple instances of liseur-sync and specify in settings.

<p align="center"><img src="docs/brand/icon.png" alt="" width="128" height="128"></p>

# liseur-narrate

Turn an EPUB into a translated book or a chaptered audiobook. You can read
the translation first, then have the narrator record that edition. If you
already own the recording, liseur-narrate can match it to the text and
highlight each word as you listen.

With `--multilingual`, liseur-narrate keeps the original EPUB 3 book and
its translations in one multi-rendition file.

## Run the server

From a checkout, export `OPENAI_API_KEY` in your shell and start the server.

```sh
docker compose up -d --build
curl -fsS http://127.0.0.1:8765/healthz
```

Translation and audiobook generation send book text to OpenAI and charge
your API account, including previews. Keep the server private. Anyone who
can submit jobs can spend money on that account.

The scripts below use Bash, curl and jq. They save new files in the current
directory and leave your originals alone.

## Translate a book

```sh
scripts/translate --language fr --preview Book.epub
scripts/translate --language fr Book.epub
```

Read the opening in `Book-fr-preview.epub` before translating the whole book.
The full translation goes into `Book-fr.epub`, with the illustrations, links
and chapter layout from the original.

By default, the translator samples the book to learn the narrator's style
and how the characters speak. It checks each draft against the original.
You can [choose a faster pass or supply a glossary](docs/USAGE.md#translate-an-epub)
for names and terms you want translated a particular way.

## Generate an audiobook

```sh
scripts/audiobook --preview Book-fr.epub
scripts/audiobook Book-fr.epub
```

The narrator reads the text as written. Characters get their own voices,
or you can use `--single-voice` for one reader throughout. The result is a
chaptered `Book-fr.m4b`. The [audiobook guide](docs/USAGE.md#generate-an-audiobook)
covers casting and resuming a recording.

## Read along

```sh
scripts/narrate Book-fr.epub Book-fr.m4b
```

Open `Book-fr-narrated.epub` in Liseur, Thorium or another EPUB 3 reader
with media overlay support. The recording travels with the book.
[Liseur Sync](https://github.com/chmouel/liseur-sync) can also keep the
files separate and use a small `.narrate` file to sync your reading and
listening positions.

Alignment runs on your CPU without an OpenAI key. It downloads a speech
model the first time you use a language. The [usage guide](docs/USAGE.md)
covers offline setup, pairing, running from source and the HTTP API.

## Credits

[Storyteller](https://storyteller-platform.dev/) trained and published the
QuartzNet models under CC BY 4.0. Its aligner inspired the approach
[described here](docs/DESIGN.md). [BookOrbit](https://github.com/bookorbit/bookorbit)
inspired the narrated EPUB export.

[MIT license](LICENSE)
