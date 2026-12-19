package jobs

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/chmouel/liseur-transcribe/internal/alignment"
	"github.com/chmouel/liseur-transcribe/internal/audio"
	"github.com/chmouel/liseur-transcribe/internal/ctc"
	"github.com/chmouel/liseur-transcribe/internal/epub"
)

type stubCheckEngine struct {
	vocab  *ctc.Vocab
	emitFn func(pcm []byte, startMS, endMS int64) (*ctc.Emissions, error)
}

func (e *stubCheckEngine) Vocab() *ctc.Vocab { return e.vocab }
func (e *stubCheckEngine) Info() ctc.ModelInfo {
	return ctc.ModelInfo{ID: "stub", SampleRate: 16000, StrideSamples: 320, VocabSize: e.vocab.Size()}
}
func (e *stubCheckEngine) EmitPCM16(pcm []byte, startMS, endMS int64) (*ctc.Emissions, error) {
	return e.emitFn(pcm, startMS, endMS)
}

func TestCheckPairErrorsAndCancellationNotMisclassifiedAsMismatch(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}

	vocab := ctc.DefaultEnglishVocab()
	book, err := epub.BuildBook("checkpair", "en", []epub.Chapter{
		{Href: "ch1.xhtml", Text: "The rain had stopped and the sky was clear above the hills."},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := book.NormalizeWith(vocab.NormalizeWord); err != nil {
		t.Fatal(err)
	}

	// 1. Decode error on all 3 samples (missing audio file) must return the decode error, not ErrMismatch.
	missingSrc := audio.Source{Single: filepath.Join(t.TempDir(), "missing.m4b")}
	meta := audio.Metadata{DurationMS: 600_000}
	engOK := &stubCheckEngine{
		vocab: vocab,
		emitFn: func([]byte, int64, int64) (*ctc.Emissions, error) {
			t.Fatal("EmitPCM16 should not be called when decode fails")
			return nil, nil
		},
	}
	err = checkPair(t.Context(), missingSrc, meta, book, engOK, nil)
	if err == nil || errors.Is(err, alignment.ErrMismatch) {
		t.Fatalf("missing audio in checkPair: got %v, want non-mismatch decode error", err)
	}

	// Generate a small real M4B to test inference errors and cancellation during checkPair.
	audioPath := filepath.Join(t.TempDir(), "sample.m4b")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=10",
		"-c:a", "aac", "-f", "mp4", audioPath).CombinedOutput(); err != nil {
		t.Fatalf("generate M4B: %v: %s", err, out)
	}
	src := audio.Source{Single: audioPath}
	shortMeta := audio.Metadata{DurationMS: 10_000}

	// 2. Inference error on all 3 samples must return that error, not ErrMismatch.
	errBoom := errors.New("onnx runtime failure")
	engFail := &stubCheckEngine{
		vocab: vocab,
		emitFn: func([]byte, int64, int64) (*ctc.Emissions, error) {
			return nil, errBoom
		},
	}
	err = checkPair(t.Context(), src, shortMeta, book, engFail, nil)
	if !errors.Is(err, errBoom) {
		t.Fatalf("inference error in checkPair: got %v, want %v", err, errBoom)
	}

	// 3. Partial failure (1 sample non-matching, 1 sample erroring) must return the error, not ErrMismatch.
	errPartial := errors.New("partial sample inference failure")
	calls := 0
	engPartial := &stubCheckEngine{
		vocab: vocab,
		emitFn: func(_ []byte, startMS, endMS int64) (*ctc.Emissions, error) {
			calls++
			if calls == 2 {
				return nil, errPartial
			}
			// Return all-blank emissions (valid decode, non-matching text).
			frames := 10
			data := make([]float32, frames*vocab.Size())
			for f := 0; f < frames; f++ {
				for v := 0; v < vocab.Size(); v++ {
					data[f*vocab.Size()+v] = -10
				}
				data[f*vocab.Size()+vocab.BlankID] = 0
			}
			return &ctc.Emissions{
				StartMS:       startMS,
				EndMS:         endMS,
				SampleRate:    16000,
				StrideSamples: 320,
				Frames:        frames,
				Vocab:         vocab.Size(),
				Data:          data,
			}, nil
		},
	}
	err = checkPair(t.Context(), src, shortMeta, book, engPartial, nil)
	if !errors.Is(err, errPartial) {
		t.Fatalf("partial inference error in checkPair: got %v, want %v", err, errPartial)
	}

	// 4. Cancellation during checkPair must return context.Canceled, not ErrMismatch.
	ctx, cancel := context.WithCancel(t.Context())
	engCancel := &stubCheckEngine{
		vocab: vocab,
		emitFn: func([]byte, int64, int64) (*ctc.Emissions, error) {
			cancel()
			return nil, errors.New("interrupted")
		},
	}
	err = checkPair(ctx, src, shortMeta, book, engCancel, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled checkPair: got %v, want context.Canceled", err)
	}
}
