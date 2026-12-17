# Design

## How matching works

Use the same language and edition. For recordings of at least ten minutes,
the tool checks up to three short samples from the interior of the book
before starting a full transcription. At least one sample must contain
three five-word sequences unique in the book. Resuming a checkpoint skips
this initial check.

The final pass follows distinctive phrases in reading order and matches
individual words in the gaps. It ignores case, accents and punctuation.
At least half the normalized tokens on **each** side must match in order.
Uncertain passages are left out. A mismatch stops the job without publishing
a transcript. Abridgements, translations, noisy recordings and books without
word separators can fail these checks even if the titles match.

After a successful match, the tool checks gaps of at least eight seconds
between verified passages. If at least five EPUB tokens are missing, it
retries chunks overlapping the gap by at least five seconds. Hybrid runs
use the other engine. Whisper retries use the requested language or the
EPUB language when available. Single-engine runs retry only when Whisper
can switch from automatic detection to the EPUB language.

Each chunk gets at most one retry per pass. A replacement must match more
distinctive phrases in the gap. The revised alignment must add passages,
keep every previous passage and maintain the overall text match rate.
If you stop during this step, resuming repeats the retry pass from the
original checkpoint.

The reader follows the EPUB spine, skipping missing and non-linear entries.
It resolves standard XHTML entities locally and falls back to HTML parsing
for malformed chapters. If the container is missing or broken, the reader
can recover the reading order from a single OPF file. It limits individual
documents to 8 MiB, total text input to 32 MiB and the book to 600,000 tokens.

## File format v1

Each line is an independent JSON object. The first is a header with
`format` set to `liseur-transcribe`, integer `version`, `audio_sha256` for
the original recording, `epub_sha256` for the exact EPUB bytes,
container `duration_ms`, `chapters` (title and start/end
milliseconds), requested `language` or null, `engines` and `chunk_seconds`.
The header also includes `alignment` with the number of `passages`, the
fractions of tokens matched on each side (`matched_text`, `matched_speech`)
and the fraction of book tokens within accepted passages (`passage_coverage`).
These measure coverage, not timing accuracy.

For a recording submitted as tracks, each track is a chapter. Its start
is the sum of the preceding durations in milliseconds. Decoding trims or
pads encoder delay at each boundary so it cannot accumulate. The audio
digest is SHA-256 over the ordered concatenation of the raw 32-byte
SHA-256 digests of the individual tracks.

Each following line describes a decoded chunk, including silence.

```json
{"start_ms":0,"end_ms":30000,"engine":"parakeet-tdt-0.6b-v3-int8","words":[{"text":"Bonjour.","start_ms":320,"end_ms":800,"confidence":0.987}],"passages":[]}
```

A passage belongs to the chunk containing its start and can end in a later
chunk. It includes the EPUB archive path `href`, exact normalized quote
`text`, `start_offset` and `end_offset` in UTF-16 code units within that chapter,
`start_ms`, `end_ms`, and `match` (matched tokens divided by the longer span).
Chapter text uses NFC, collapses whitespace within blocks and separates
blocks with a newline. Hidden elements and explicit EPUB notes are skipped.
The output contains book text and should be kept private.

A passage may include a nested `words` array. Each entry is
`[start_offset, end_offset, start_ms, end_ms]` on the same chapter and
recording axes. Only complete printed words matched to a single speech
stamp are emitted. Gaps carry no word highlight. Chunk-level words remain
the raw recognition output.

All time intervals are absolute milliseconds, start inclusive and end exclusive.
The final decoded time can differ slightly from the container duration.
Words are whitespace-delimited with attached punctuation. Timing is estimated.
An optional `estimated_end: true` flags a repaired zero-length or overlapping
interval. Confidence is a model-specific score from zero to one. Avoid
comparing scores across engines.

```sh
jq -r '.words[]?.text' Book.transcribe | paste -sd ' '
jq -c '.passages[]?' Book.transcribe | head
```
