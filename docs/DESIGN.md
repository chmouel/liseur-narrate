# Design

## Architecture

`liseur-transcribe` v2 is a native Go HTTP server (`net/http`) executing a
single CTC forced alignment pipeline via ONNX Runtime (`yalue/onnxruntime_go`)
and FFmpeg/ffprobe:

```
EPUB extraction (HTML5 + NFC + UTF-16 offsets)
  → Model text normalisation (NFKD, ligatures, lowercase [a-z'])
  → Incremental FFmpeg PCM decoding (16 kHz mono s16le)
  → ONNX Runtime CTC acoustic emissions (saved in bounded on-disk chunks)
  → Greedy CTC decoding + unique n-gram anchor discovery + piecewise RANSAC
  → Bounded-region CTC Viterbi forced alignment (~2,000 norm chars/region)
  → Word & passage timestamp assembly (canonical EPUB quotes, UTF-16 offsets)
  → Independent quality & mismatch validation
  → Atomic .transcribe v1 JSON Lines output
```

## Production CTC Model Specification

| Field | Value |
| --- | --- |
| Source | `onnx-community/mms-300m-1130-forced-aligner-ONNX` (`main`, `onnx/model.onnx`) |
| Upstream | Meta MMS forced aligner (`MahmoudAshraf/mms-300m-1130-forced-aligner`) |
| Licence | CC-BY-NC-4.0 |
| Precision | float32 (1.26 GB) |
| SHA-256 (`model.onnx`) | `429e5d05c62acc8a9264db874a1b131e359fc626e40c253ac7b1fe52b11149b4` |
| Input sample rate | 16,000 Hz mono PCM |
| Preprocessing | Scale int16 to `[-1, 1]`, then zero-mean unit-variance normalisation `(x - mean) / sqrt(var + 1e-7)` |
| Input tensor | `input_values`, `float32`, shape `[1, num_samples]` (min 400 samples) |
| Output tensor | `logits`, `float32`, shape `[1, num_frames, 31]` (log-softmax applied in Go) |
| Frame geometry | Conv stride `5×2×2×2×2×2×2 = 320` samples = **20.00 ms/frame** |
| Blank token ID | `0` (`<blank>`) |
| Vocabulary | 31 tokens: `<blank>=0`, `<pad>=1`, `</s>=2`, `<unk>=3`, `a-z`, `'` |

## Alignment Pipeline

### 1. EPUB extraction & dual representation (`internal/epub`)

- Follows OPF spine order, skipping non-linear entries and non-HTML resources.
- Extracts canonical chapter text using `golang.org/x/net/html` + NFC
  normalisation, skipping `<head>`, `<script>`, `<style>`, `<template>`,
  `hidden`, `aria-hidden="true"`, and `epub:type` notes (`footnote`,
  `endnote`, `noteref`) — matching `liseur-sync`'s `alignmentText` verbatim.
- Splits canonical text into passages and printed words with exact **UTF-16
  code unit offsets**.
- Maintains a parallel model-normalised character stream (`NormChars`) with a
  reversible character-to-word-to-passage mapping. Displayed quotes are always
  extracted from the canonical EPUB text.

### 2. Incremental audio decoding & emissions (`internal/audio`, `internal/ctc`)

- Supports single `.m4b` files and ordered `.mp3`/`.ogg`/`.opus` tracks (up to
  1,000).
- Decodes incrementally via FFmpeg to 16 kHz mono `s16le` PCM in bounded
  chunks (default 30s), trimming/padding per track so encoder delay never
  accumulates across tracks.
- Multi-track `audio_sha256` is the SHA-256 of the ordered concatenation of
  the raw 32-byte SHA-256 digests of each track.
- Each emission chunk is written atomically to `<job-dir>/emissions/chunk-NNNNNN.ltem`
  with a validated `manifest.json` checkpoint keyed by model ID, model SHA-256,
  EPUB SHA-256, audio SHA-256, sample rate, stride, chunk size, and algorithm
  version.

### 3. Coarse localisation, anchors & Viterbi (`internal/alignment`)

- Lightweight greedy CTC decoding runs directly on the saved emissions (no
  second ASR engine).
- Globally unique character n-grams (5/6/8-grams depending on book length) are
  matched between greedy output and `Book.NormText`.
- Longest Increasing Subsequence (LIS) enforces monotonic reading order, and
  deterministic piecewise RANSAC rejects outliers while tolerating tempo
  changes, intros/outros, and skipped passages.
- Reliable anchors partition the book into bounded alignment regions (~2,000
  normalised characters).
- Native Go CTC Viterbi aligns each region in log-space with interleaved
  blank/label states, stay/advance/skip-blank transitions (prohibiting skip
  across repeated characters), rolling score buffers, and compact 1-byte
  backtracking (automatically switching to banded DP if a region is large).

### 4. Quality & mismatch detection

- Recordings ≥ 10 minutes run an early 3-sample interior check (50%, 20%, 80%)
  before full emission generation.
- Every candidate passage is independently checked against greedy decoding
  LCS similarity (`>= 0.35`) and combined word/greedy match (`>= 0.55`).
  Unmatched regions are left as gaps rather than fabricated.
- Books with `< 35%` text or speech coverage are rejected as `mismatch`
  (HTTP 422, `error_code: "book_mismatch"`).

## File format v1 (`internal/transcript`)

Preserves `.transcribe` v1 JSON Lines compatibility with
`liseur-sync/internal/audiomap/transcript.go`:
- Line 1: header (`format: "liseur-transcribe"`, `version: 1`, `epub_sha256`,
  `audio_sha256`, `duration_ms`, `chapters`, `language`, `engines`,
  `chunk_seconds`, `alignment`).
- Subsequent lines: contiguous chunk records (`start_ms`, `end_ms`, `engine`,
  `words` from greedy CTC decoding, `passages` starting in `[start_ms, end_ms)`
  with nested `[start_offset, end_offset, start_ms, end_ms]` word timings).
