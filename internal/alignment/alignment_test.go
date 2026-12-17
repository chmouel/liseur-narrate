package alignment

import (
	"errors"
	"math"
	"testing"

	"github.com/chmouel/liseur-transcribe/internal/ctc"
	"github.com/chmouel/liseur-transcribe/internal/epub"
)

// makeSyntheticEmissions creates deterministic CTC log-probabilities where each
// rune in text occupies framesPerChar frames, separated by 1 blank frame between
// repeated characters (and optionally leading/trailing blanks).
func makeSyntheticEmissions(vocab *ctc.Vocab, text string, leadBlanks, framesPerChar, trailBlanks int, startMS int64) *ctc.Emissions {
	var seq []int
	for i := 0; i < leadBlanks; i++ {
		seq = append(seq, vocab.BlankID)
	}
	prev := -1
	for _, r := range text {
		id, ok := vocab.CharID(r)
		if !ok {
			continue
		}
		if id == prev {
			seq = append(seq, vocab.BlankID)
		}
		for f := 0; f < framesPerChar; f++ {
			seq = append(seq, id)
		}
		prev = id
	}
	for i := 0; i < trailBlanks; i++ {
		seq = append(seq, vocab.BlankID)
	}

	V := vocab.Size()
	T := len(seq)
	data := make([]float32, T*V)
	for t, target := range seq {
		for c := 0; c < V; c++ {
			if c == target {
				data[t*V+c] = 8.0
			} else {
				data[t*V+c] = -2.0
			}
		}
	}
	ctc.LogSoftmaxInPlace(data, T, V)
	endMS := startMS + int64(T)*20
	return &ctc.Emissions{
		StartMS:       startMS,
		EndMS:         endMS,
		SampleRate:    16000,
		StrideSamples: 320,
		Frames:        T,
		Vocab:         V,
		Data:          data,
	}
}

func TestViterbiRepeatedCharsAndBlanks(t *testing.T) {
	vocab := ctc.DefaultEnglishVocab()
	// "bookkeeper" has repeated o, k, e!
	word := "bookkeeper"
	em := makeSyntheticEmissions(vocab, word, 3, 2, 3, 0)
	var tokens []int
	for _, r := range word {
		id, _ := vocab.CharID(r)
		tokens = append(tokens, id)
	}

	spans, score, err := ViterbiAlign(em, tokens, vocab.BlankID)
	if err != nil {
		t.Fatalf("ViterbiAlign failed: %v", err)
	}
	if len(spans) != len(tokens) {
		t.Fatalf("got %d spans, want %d", len(spans), len(tokens))
	}
	if math.IsNaN(score) || score < -1.0 {
		t.Fatalf("unexpected low score: %f", score)
	}
	// Verify strictly monotonic and that repeated characters have at least 1 blank frame between them.
	for i := 1; i < len(spans); i++ {
		if spans[i].StartFrame < spans[i-1].EndFrame {
			t.Fatalf("overlapping spans at %d: %+v vs %+v", i, spans[i-1], spans[i])
		}
		if tokens[i] == tokens[i-1] && spans[i].StartFrame == spans[i-1].EndFrame {
			t.Fatalf("repeated char %d had no intervening blank frame: %+v vs %+v", i, spans[i-1], spans[i])
		}
	}
}

func TestViterbiImpossibleAlignment(t *testing.T) {
	vocab := ctc.DefaultEnglishVocab()
	// "aaa" requires at least 5 frames (a, blank, a, blank, a); give it only 4 frames.
	em := makeSyntheticEmissions(vocab, "ab", 0, 2, 0, 0) // 4 frames
	aID, _ := vocab.CharID('a')
	_, _, err := ViterbiAlign(em, []int{aID, aID, aID}, vocab.BlankID)
	if !errors.Is(err, ErrImpossibleAlignment) {
		t.Fatalf("got err %v, want ErrImpossibleAlignment", err)
	}
}

func TestAlignBookWithIntroAndOutroAndFrenchAccents(t *testing.T) {
	vocab := ctc.DefaultFrenchVocab()
	first := "🌱 Le soleil éclairait déjà les collines."
	last := "Le ciel était bleu quand nous sommes partis."
	book, err := epub.BuildBook("abc123", "fr", []epub.Chapter{
		{Href: "ch1.xhtml", Text: first + "\n" + last},
	})
	if err != nil {
		t.Fatalf("BuildBook: %v", err)
	}
	if err := book.NormalizeWith(vocab.NormalizeWord); err != nil {
		t.Fatalf("NormalizeWith: %v", err)
	}

	// Simulate publisher intro + book text + narrator outro!
	spoken := "editionsgallimardpresente" + book.NormText + "findelalecturemerci"
	em := makeSyntheticEmissions(vocab, spoken, 10, 3, 10, 0)

	res, err := AlignBook(book, []*ctc.Emissions{em}, vocab, em.EndMS)
	if err != nil {
		t.Fatalf("AlignBook failed: %v", err)
	}
	if len(res.Passages) != 2 {
		t.Fatalf("got %d passages, want 2", len(res.Passages))
	}
	if res.Passages[0].Text != first || res.Passages[1].Text != last {
		t.Fatalf("passages text mismatch: %+v", res.Passages)
	}
	if res.Passages[0].StartMS <= 500 {
		t.Fatalf("expected passage 0 to start after intro, got %d ms", res.Passages[0].StartMS)
	}
	if res.Passages[1].EndMS <= res.Passages[0].EndMS {
		t.Fatalf("non-monotonic passages: %d vs %d", res.Passages[0].EndMS, res.Passages[1].EndMS)
	}
	if res.Summary.PassageCoverage != 1.0 {
		t.Fatalf("coverage = %v, want 1.0", res.Summary.PassageCoverage)
	}
}

func TestAlignBookRejectsMismatch(t *testing.T) {
	vocab := ctc.DefaultEnglishVocab()
	book, err := epub.BuildBook("abc123", "en", []epub.Chapter{
		{Href: "ch1.xhtml", Text: "The rain had stopped and the sky was clear above the hills."},
	})
	if err != nil {
		t.Fatal(err)
	}
	unrelated := "completelydifferentstoryaboutabluewhaleinthedarkocean"
	em := makeSyntheticEmissions(vocab, unrelated, 5, 3, 5, 0)

	_, err = AlignBook(book, []*ctc.Emissions{em}, vocab, em.EndMS)
	if !errors.Is(err, ErrMismatch) {
		t.Fatalf("expected ErrMismatch, got %v", err)
	}
}

func TestAnchorDiscoveryRejectsOutliers(t *testing.T) {
	// Build a synthetic sequence of anchors with 20 good linear anchors and 3 wild outliers.
	mono := make([]Anchor, 0, 23)
	for i := 0; i < 20; i++ {
		mono = append(mono, Anchor{
			TimeMS:   int64(i * 5000), // 5s intervals
			BookChar: i * 70,          // 14 chars/sec
		})
	}
	// Inject 3 outliers with huge jump or stall.
	mono = append(mono,
		Anchor{TimeMS: 105000, BookChar: 5000},
		Anchor{TimeMS: 110000, BookChar: 5010},
		Anchor{TimeMS: 115000, BookChar: 9000},
	)
	filtered := piecewiseRANSAC(mono)
	for _, a := range filtered {
		if a.BookChar >= 5000 {
			t.Fatalf("outlier anchor survived RANSAC: %+v", a)
		}
	}
	if len(filtered) < 18 {
		t.Fatalf("too many good anchors dropped: got %d", len(filtered))
	}
}
