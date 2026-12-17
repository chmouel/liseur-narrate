package alignment

import (
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/chmouel/liseur-transcribe/internal/ctc"
	"github.com/chmouel/liseur-transcribe/internal/epub"
)

// ErrMismatch is returned when the audio and EPUB do not match reliably enough to publish.
var ErrMismatch = errors.New("book mismatch")

// MismatchError wraps ErrMismatch with a human-readable explanation.
type MismatchError struct {
	Reason string
}

func (e *MismatchError) Error() string { return e.Reason }
func (e *MismatchError) Unwrap() error { return ErrMismatch }

// AlignedWord is a single canonical EPUB word with absolute timestamps and confidence.
type AlignedWord struct {
	StartOffset int
	EndOffset   int
	StartMS     int64
	EndMS       int64
	Confidence  float64
}

// AlignedPassage is a canonical EPUB passage ready for .transcribe v1 serialization.
type AlignedPassage struct {
	Href        string        `json:"href"`
	StartOffset int           `json:"start_offset"`
	EndOffset   int           `json:"end_offset"`
	Text        string        `json:"text"`
	StartMS     int64         `json:"start_ms"`
	EndMS       int64         `json:"end_ms"`
	Match       float64       `json:"match"`
	Words       [][4]int64    `json:"words"`
}

// Summary holds the v1 header alignment quality metrics.
type Summary struct {
	Passages        int     `json:"passages"`
	MatchedText     float64 `json:"matched_text"`
	MatchedSpeech   float64 `json:"matched_speech"`
	PassageCoverage float64 `json:"passage_coverage"`
}

// Result holds the aligned passages and summary metrics.
type Result struct {
	Passages []AlignedPassage
	Summary  Summary
}

// CheckSample verifies whether a single greedy-decoded sample string contains enough
// unique book n-gram hits to indicate a matching book pair.
func CheckSample(idx *NGramIndex, greedyText string) bool {
	if idx == nil || len(greedyText) < idx.N {
		return false
	}
	return idx.CountUniqueHits(greedyText) >= 5
}

// AlignBook runs coarse localisation, anchor discovery, region partitioning,
// CTC Viterbi forced alignment, word/passage assembly, and quality validation.
//
// chunks must be ordered, contiguous emission chunks covering the recording.
func AlignBook(book *epub.Book, chunks []*ctc.Emissions, vocab *ctc.Vocab, audioDurationMS int64) (*Result, error) {
	if book == nil || len(book.NormChars) == 0 || len(book.Passages) == 0 {
		return nil, &MismatchError{Reason: "Too little EPUB text to verify the recording"}
	}
	if len(chunks) == 0 {
		return nil, &MismatchError{Reason: "No acoustic emissions to align"}
	}

	idx := BuildNGramIndex(book.NormText, 0)
	greedy := GreedyPointsFromChunks(chunks, vocab)
	if len(greedy) == 0 {
		return nil, &MismatchError{Reason: "Recording contains no recognizable speech"}
	}

	anchors := FindAnchors(idx, greedy)
	if len(anchors) == 0 {
		return nil, &MismatchError{Reason: "EPUB/audio mismatch: no reliable shared anchors found"}
	}

	regions := BuildRegions(book, anchors, audioDurationMS, 2000)
	if len(regions) == 0 {
		return nil, &MismatchError{Reason: "EPUB/audio mismatch: could not form alignment regions"}
	}

	// Align each bounded region using CTC Viterbi.
	type wordTiming struct {
		startMS    int64
		endMS      int64
		confidence float64
		aligned    bool
	}
	wordTimings := make([]wordTiming, len(book.Words))

	for _, reg := range regions {
		regEm := sliceEmissions(chunks, reg.StartMS, reg.EndMS)
		if regEm == nil || regEm.Frames == 0 {
			continue
		}
		charCount := reg.EndChar - reg.StartChar
		tokens := make([]int, 0, charCount+charCount/4)
		charMap := make([]int, 0, charCount+charCount/4) // maps token pos -> book.NormChars index (-1 for space)
		prevWordIdx := -1
		for ci := reg.StartChar; ci < reg.EndChar; ci++ {
			nc := book.NormChars[ci]
			if vocab.SpaceID >= 0 && prevWordIdx != -1 && nc.WordIdx != prevWordIdx {
				tokens = append(tokens, vocab.SpaceID)
				charMap = append(charMap, -1)
			}
			if id, ok := vocab.CharID(nc.Rune); ok {
				tokens = append(tokens, id)
				charMap = append(charMap, ci)
				prevWordIdx = nc.WordIdx
			}
		}
		if len(tokens) == 0 {
			continue
		}

		spans, _, err := ViterbiAlign(regEm, tokens, vocab.BlankID)
		if err != nil && vocab.SpaceID >= 0 {
			// Fallback without inserted spaces if the region's frame count is tight.
			tokens = tokens[:0]
			charMap = charMap[:0]
			for ci := reg.StartChar; ci < reg.EndChar; ci++ {
				if id, ok := vocab.CharID(book.NormChars[ci].Rune); ok {
					tokens = append(tokens, id)
					charMap = append(charMap, ci)
				}
			}
			spans, _, err = ViterbiAlign(regEm, tokens, vocab.BlankID)
		}
		if err != nil {
			// Region couldn't align cleanly (e.g. skipped text or too few frames): leave unmapped.
			continue
		}

		// Aggregate character spans into word timings.
		type accum struct {
			firstFrame int
			lastFrame  int
			lpSum      float64
			count      int
		}
		byWord := make(map[int]*accum)
		for ti, sp := range spans {
			if charMap[ti] < 0 {
				continue
			}
			wIdx := book.NormChars[charMap[ti]].WordIdx
			a, ok := byWord[wIdx]
			if !ok {
				byWord[wIdx] = &accum{
					firstFrame: sp.StartFrame,
					lastFrame:  sp.EndFrame,
					lpSum:      sp.MeanLogProb,
					count:      1,
				}
			} else {
				if sp.StartFrame < a.firstFrame {
					a.firstFrame = sp.StartFrame
				}
				if sp.EndFrame > a.lastFrame {
					a.lastFrame = sp.EndFrame
				}
				a.lpSum += sp.MeanLogProb
				a.count++
			}
		}

		for wIdx, a := range byWord {
			w := book.Words[wIdx]
			// Require all characters of the word to have been aligned in this region.
			if a.count != (w.LastChar - w.FirstChar) {
				continue
			}
			sMS := regEm.FrameStartMS(a.firstFrame)
			eMS := regEm.FrameEndMS(a.lastFrame - 1)
			if eMS <= sMS {
				eMS = sMS + 1
			}
			// Reject implausible word stretches (> 5 seconds for a single word).
			if eMS-sMS > 5000 {
				continue
			}
			meanLP := a.lpSum / float64(a.count)
			wordTimings[wIdx] = wordTiming{
				startMS:    sMS,
				endMS:      eMS,
				confidence: math.Exp(meanLP),
				aligned:    true,
			}
		}
	}

	// Build passages in strict EPUB reading order and validate each passage
	// independently against greedy decoding agreement + acoustic sanity.
	var passages []AlignedPassage
	matchedBookWords := 0
	coveredBookWords := 0
	var lastEndMS int64

	for _, p := range book.Passages {
		totalWords := p.LastWord - p.FirstWord
		if totalWords <= 0 {
			continue
		}
		var pWords [][4]int64
		alignedCount := 0
		var pStartMS, pEndMS int64
		var confSum float64
		var lastWordEnd int64

		for wIdx := p.FirstWord; wIdx < p.LastWord; wIdx++ {
			wt := wordTimings[wIdx]
			if !wt.aligned {
				continue
			}
			if alignedCount == 0 {
				pStartMS = wt.startMS
			}
			// Enforce non-overlapping word intervals inside the passage.
			sMS, eMS := wt.startMS, wt.endMS
			if len(pWords) > 0 && sMS < lastWordEnd {
				sMS = lastWordEnd
			}
			if eMS <= sMS {
				continue
			}
			w := book.Words[wIdx]
			pWords = append(pWords, [4]int64{
				int64(w.StartOffset),
				int64(w.EndOffset),
				sMS,
				eMS,
			})
			lastWordEnd = eMS
			pEndMS = eMS
			confSum += wt.confidence
			alignedCount++
		}

		if alignedCount == 0 || pEndMS <= pStartMS {
			continue
		}
		// Ensure passage timestamps are strictly non-overlapping and within recording bounds.
		if len(passages) > 0 && pStartMS < lastEndMS {
			continue
		}
		if pEndMS > audioDurationMS+1000 {
			pEndMS = audioDurationMS
		}
		if pEndMS <= pStartMS {
			continue
		}
		// Reject passages with huge internal silence gaps (> 5s between consecutive words).
		if hasExcessiveGap(pWords, 5000) {
			continue
		}

		// Independent quality check: compare greedy CTC decoded chars in [pStartMS, pEndMS]
		// against the passage's normalized text using character-level LCS similarity.
		greedySlice := greedyCharsInWindow(greedy, pStartMS-200, pEndMS+200)
		passageNorm := passageNormText(book, p)
		greedySim := charSimilarity(passageNorm, greedySlice)
		wordCov := float64(alignedCount) / float64(totalWords)

		// Match score combines word coverage and independent greedy-decoding agreement.
		// Never report raw acoustic probability as the textual match ratio.
		matchScore := 0.5*wordCov + 0.5*greedySim
		if matchScore < 0.55 || greedySim < 0.35 {
			continue
		}
		if matchScore > 1.0 {
			matchScore = 1.0
		}

		// Trim any word whose end_ms exceeds clamped pEndMS.
		validWords := pWords[:0]
		for _, w := range pWords {
			if w[2] >= pStartMS && w[3] <= pEndMS && w[3] > w[2] {
				validWords = append(validWords, w)
			}
		}

		passages = append(passages, AlignedPassage{
			Href:        p.Href,
			StartOffset: p.StartOffset,
			EndOffset:   p.EndOffset,
			Text:        p.Text,
			StartMS:     pStartMS,
			EndMS:       pEndMS,
			Match:       math.Round(matchScore*10000) / 10000,
			Words:       validWords,
		})
		lastEndMS = pEndMS
		matchedBookWords += alignedCount
		coveredBookWords += totalWords
	}

	if len(passages) == 0 {
		return nil, &MismatchError{Reason: "EPUB/audio mismatch: no verifiable passages aligned"}
	}

	textRatio := float64(matchedBookWords) / float64(len(book.Words))
	passageCov := float64(coveredBookWords) / float64(len(book.Words))

	// Estimate speech coverage: fraction of greedy speech characters falling inside accepted passages.
	speechMatched := 0
	for _, gp := range greedy {
		if timeInPassages(passages, gp.TimeMS) {
			speechMatched++
		}
	}
	speechRatio := float64(speechMatched) / float64(max(1, len(greedy)))

	// Require minimum overall match quality on both text and speech sides to reject unrelated books.
	if textRatio < 0.35 || speechRatio < 0.35 {
		return nil, &MismatchError{
			Reason: fmt.Sprintf("EPUB/audio mismatch: %.1f%% of text and %.1f%% of speech matched", textRatio*100, speechRatio*100),
		}
	}

	return &Result{
		Passages: passages,
		Summary: Summary{
			Passages:        len(passages),
			MatchedText:     math.Round(textRatio*10000) / 10000,
			MatchedSpeech:   math.Round(speechRatio*10000) / 10000,
			PassageCoverage: math.Round(passageCov*10000) / 10000,
		},
	}, nil
}

// sliceEmissions extracts a contiguous Emissions view covering [startMS, endMS) from ordered chunks.
func sliceEmissions(chunks []*ctc.Emissions, startMS, endMS int64) *ctc.Emissions {
	if len(chunks) == 0 || endMS <= startMS {
		return nil
	}
	var data []float32
	var actualStart int64 = -1
	var actualEnd int64
	sampleRate := chunks[0].SampleRate
	stride := chunks[0].StrideSamples
	vocab := chunks[0].Vocab
	totalFrames := 0

	for _, ch := range chunks {
		if ch.EndMS <= startMS || ch.StartMS >= endMS {
			continue
		}
		frameMS := ch.FrameDurationMS()
		f0 := 0
		if startMS > ch.StartMS {
			f0 = int(math.Floor(float64(startMS-ch.StartMS) / frameMS))
		}
		f1 := ch.Frames
		if endMS < ch.EndMS {
			f1 = int(math.Ceil(float64(endMS-ch.StartMS) / frameMS))
		}
		f0 = max(0, min(f0, ch.Frames))
		f1 = max(f0, min(f1, ch.Frames))
		if f1 <= f0 {
			continue
		}
		if actualStart < 0 {
			actualStart = ch.FrameStartMS(f0)
		}
		actualEnd = ch.FrameEndMS(f1 - 1)
		data = append(data, ch.Data[f0*vocab:f1*vocab]...)
		totalFrames += f1 - f0
	}

	if totalFrames == 0 {
		return nil
	}
	return &ctc.Emissions{
		StartMS:       actualStart,
		EndMS:         actualEnd,
		SampleRate:    sampleRate,
		StrideSamples: stride,
		Frames:        totalFrames,
		Vocab:         vocab,
		Data:          data,
	}
}

func hasExcessiveGap(words [][4]int64, maxGapMS int64) bool {
	for i := 1; i < len(words); i++ {
		if words[i][2]-words[i-1][3] > maxGapMS {
			return true
		}
	}
	return false
}

func greedyCharsInWindow(greedy []GreedyPoint, startMS, endMS int64) []rune {
	i := sort.Search(len(greedy), func(k int) bool {
		return greedy[k].TimeMS >= startMS
	})
	var buf []rune
	for k := i; k < len(greedy) && greedy[k].TimeMS <= endMS; k++ {
		buf = append(buf, greedy[k].Rune)
	}
	return buf
}

func passageNormText(book *epub.Book, p epub.Passage) []rune {
	if p.FirstWord >= p.LastWord {
		return nil
	}
	c0 := book.Words[p.FirstWord].FirstChar
	c1 := book.Words[p.LastWord-1].LastChar
	out := make([]rune, c1-c0)
	for i := c0; i < c1; i++ {
		out[i-c0] = book.NormChars[i].Rune
	}
	return out
}

// charSimilarity computes normalized rune-level LCS similarity in [0, 1].
func charSimilarity(a, b []rune) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	// Cap length for very long passages to keep O(n*m) tiny.
	if len(a) > 600 {
		a = a[:600]
	}
	if len(b) > 600 {
		b = b[:600]
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for i := 1; i <= len(a); i++ {
		ai := a[i-1]
		for j := 1; j <= len(b); j++ {
			if ai == b[j-1] {
				curr[j] = prev[j-1] + 1
			} else if prev[j] >= curr[j-1] {
				curr[j] = prev[j]
			} else {
				curr[j] = curr[j-1]
			}
		}
		prev, curr = curr, prev
		for j := range curr {
			curr[j] = 0
		}
	}
	lcs := prev[len(b)]
	return float64(lcs) / float64(max(len(a), len(b)))
}

func timeInPassages(passages []AlignedPassage, ms int64) bool {
	idx := sort.Search(len(passages), func(i int) bool {
		return passages[i].EndMS > ms
	})
	return idx < len(passages) && ms >= passages[idx].StartMS-200 && ms <= passages[idx].EndMS+200
}
