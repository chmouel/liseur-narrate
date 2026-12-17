# Design

## Architecture

`liseur-transcribe` v2 is a native Go HTTP server (`net/http`) executing a
single CTC forced alignment pipeline powered by Storyteller's QuartzNet 15×5
FP32 ONNX exports via ONNX Runtime (`github.com/yalue/onnxruntime_go`) and
FFmpeg/ffprobe:

```
EPUB extraction (HTML5 + NFC + UTF-16 offsets)
  → Language resolution (request > EPUB metadata > server default)
  → On-demand QuartzNet model preparation & single-session reuse
  → Vocabulary-aware text normalisation (preserving native accented tokens)
  → Incremental FFmpeg PCM decoding (16 kHz mono s16le)
  → Pre-emphasis (0.97) + 256-sample reflection padding on each side
  → ONNX Runtime QuartzNet 15×5 emissions (bounded on-disk chunks)
  → Greedy CTC decoding + unique n-gram anchors + LIS + piecewise RANSAC
  → Bounded-region CTC Viterbi forced alignment (~2,000 chars/region)
  → Word & passage timestamp assembly (canonical EPUB quotes, UTF-16 offsets)
  → Independent quality & mismatch validation
  → Atomic .transcribe v1 JSON Lines output
```

## Verified QuartzNet 15×5 ONNX Contract

All Storyteller QuartzNet 15×5 FP32 ONNX exports share the same ONNX graph
interface (`onnx/model.onnx`, `onnx/vocab.txt`, `onnx/config.json`):

- **Input**: `signal`, `float32`, shape `[1, 1, N + 512]`
- **Preprocessing**: scale `s16le` PCM to `[-1, 1]`, pre-emphasis `y[t] = x[t] - 0.97*x[t-1]`, 256 samples of reflection padding on both sides (safe for short inputs `N <= 256`).
- **Output**: `logprobs`, `float32`, shape `[1, T, classes]` (already log-probabilities; no extra log-softmax applied).
- **Sample rate / frame stride**: `16,000 Hz`, `320` samples/frame = **20.00 ms/frame**.
- **Word separator**: `▁` (ID `0`).
- **Vocabulary & blank ID**: loaded dynamically per language from `config.json` and `vocab.txt`.

### Primary verified language packs

| Language | Repo | Revision | Licence | Classes | Blank ID | `onnx/model.onnx` SHA-256 |
| --- | --- | --- | --- | ---: | ---: | --- |
| French (`fr`) | `storyteller-platform/quartznet15x5-fr` | `c4aec6053ee4` | CC-BY-4.0 | 43 | 42 | `8628368023b3962a5082e5a372b9303af64727a4ee30f54d9318fed74ed6908a` |
| English (`en`) | `storyteller-platform/quartznet15x5-en` | `8eaf2c0a8311` | CC-BY-4.0 | 29 | 28 | `3a4cf199c53475ae752694bb65989c05755bf6920d8ac8aaf51581a1021bdf2c` |
| Italian (`it`) | `storyteller-platform/quartznet15x5-it` | `08a6d2548c45` | CC-BY-4.0 | 39 | 38 | `5c2e0d9da3883ccf9ab8c7ac028172d2e5417911e5c459792acab64c8b8a61dd` |
| Spanish (`es`) | `storyteller-platform/quartznet15x5-es` | `00c26922d272` | CC-BY-4.0 | 36 | 35 | `cfdb0656e4d575e70f0b87f3f7576f981532b8ef7eaf5b32a1ff89fff3882b7e` |

Additional Storyteller QuartzNet 15×5 packs (`ar`, `ca`, `de`, `fo`, `hy`, `is`, `ja`, `kk`, `mt`, `pl`, `pt`, `ru`, `zh`) follow the identical `onnx/{model.onnx,vocab.txt,config.json}` layout and are registered with verified SHA-256 checksums in `internal/ctc/models.go` (note: `ja` is Apache-2.0; `mt` is CC-BY-NC-SA-4.0; `ja`/`zh` are ~95 MB due to larger character sets; all others are ~76 MB CC-BY-4.0).

## Language selection & session management

Language selection follows strict precedence:
1. Explicit language supplied in the job request (`?language=...`).
2. EPUB `<dc:language>` metadata.
3. Configured server default (`--language`).

Regional tags (e.g. `fr-FR`, `fr-CA`, `en-GB`, `es-ES`) and 3-letter ISO 639-2
codes (`fra`, `eng`, `ita`, `spa`) are normalised to 2-letter codes.

`ctc.ModelManager` keeps at most one ONNX session loaded at a time, reusing it
across inference chunks and consecutive jobs of the same language. Missing
models are downloaded atomically with SHA-256 verification during the job's
`preparing` stage.

## Alignment pipeline & quality validation

- **EPUB extraction (`internal/epub`)**: HTML5 + NFC canonical text matching
  `liseur-sync`'s `alignmentText` verbatim, with UTF-16 passage/word offsets
  and vocabulary-aware normalisation (`Vocab.NormalizeWord`) that preserves
  native accented characters (`é`, `ç`, `à`, `ñ`, etc.) when present in the
  language model's vocabulary.
- **Audio decoding & checkpointing (`internal/audio`, `internal/jobs`)**:
  Incremental 16 kHz mono FFmpeg decoding (M4B or ordered MP3/OGG/Opus tracks).
  Emission chunks are written atomically to `<job-dir>/emissions/chunk-NNNNNN.ltem`
  with a validated `manifest.json` keyed by model ID, model SHA-256, EPUB/audio
  hashes, sample rate, stride, chunk size, and algorithm version.
- **Coarse localisation & Viterbi (`internal/alignment`)**: Rune-safe unique
  n-gram anchor discovery, LIS + piecewise RANSAC outlier rejection, ~2,000-char
  bounded regions, and native Go CTC Viterbi forced alignment (inserting
  QuartzNet's `▁` space token between words for sharp word boundaries, with
  character-only fallback if a region is frame-tight).
- **Quality & mismatch detection**: 3-sample interior check (50%, 20%, 80%) for
  recordings ≥ 10 min; per-passage independent greedy-decoding LCS similarity
  (`>= 0.35`) and combined match (`>= 0.55`); books below 35% text or speech
  coverage are rejected as `mismatch` (HTTP 422, `book_mismatch`).
