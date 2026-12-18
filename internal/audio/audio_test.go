package audio

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestDecodeM4BFollowsPlaybackTimestamps(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}

	// Compress the timestamps so counting decoded AAC samples alone
	// would run past the end of the recording by more than a second.
	src := Source{Single: filepath.Join(t.TempDir(), "drift.m4b")}
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=14",
		"-af", "asetpts=PTS*0.9", "-c:a", "aac", "-f", "mp4", src.Single).CombinedOutput(); err != nil {
		t.Fatalf("generate M4B: %v: %s", err, out)
	}
	meta, err := Describe(t.Context(), src)
	if err != nil {
		t.Fatal(err)
	}
	for _, start := range []int64{0, 5000} {
		end := start
		err := DecodeChunks(t.Context(), src, start, 5, meta.Chapters, func(c Chunk) error {
			if c.StartMS != end || c.EndMS <= end {
				t.Fatalf("unexpected chunk [%d,%d) after %d", c.StartMS, c.EndMS, end)
			}
			end = c.EndMS
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if delta := end - meta.DurationMS; delta < -150 || delta > 150 {
			t.Errorf("from %d ms: decoded end %d ms, playback end %d ms", start, end, meta.DurationMS)
		}
	}
}

func TestDescribeAndDecodeMultiTrack(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}

	dir := t.TempDir()
	p1 := filepath.Join(dir, "01.mp3")
	p2 := filepath.Join(dir, "02.ogg")
	for _, p := range []string{p1, p2} {
		if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=2", p).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg generate %s: %v: %s", p, err, out)
		}
	}

	ctx := context.Background()
	src := Source{Tracks: []string{p1, p2}}
	meta, err := Describe(ctx, src)
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	if len(meta.Chapters) != 2 {
		t.Fatalf("got %d chapters, want 2", len(meta.Chapters))
	}
	if meta.Chapters[0].StartMS != 0 || meta.Chapters[0].EndMS != meta.Chapters[1].StartMS {
		t.Fatalf("non-contiguous chapters: %+v", meta.Chapters)
	}
	if meta.Chapters[1].EndMS != meta.DurationMS {
		t.Fatalf("last chapter end %d != duration %d", meta.Chapters[1].EndMS, meta.DurationMS)
	}

	// Verify multi-track digest is SHA-256 of concatenated raw 32-byte track digests.
	s1, _ := fileSHA256Bytes(p1)
	s2, _ := fileSHA256Bytes(p2)
	h := sha256.New()
	h.Write(s1)
	h.Write(s2)
	wantDigest := hex.EncodeToString(h.Sum(nil))
	if meta.AudioSHA256 != wantDigest {
		t.Fatalf("digest %s != %s", meta.AudioSHA256, wantDigest)
	}

	var decoded []Chunk
	err = DecodeChunks(ctx, src, 0, 30, meta.Chapters, func(c Chunk) error {
		decoded = append(decoded, c)
		return nil
	})
	if err != nil {
		t.Fatalf("DecodeChunks: %v", err)
	}
	if len(decoded) != 2 {
		t.Fatalf("got %d chunks, want 2", len(decoded))
	}
	if decoded[0].StartMS != 0 || decoded[0].EndMS != decoded[1].StartMS || decoded[1].EndMS != meta.DurationMS {
		t.Fatalf("unexpected chunk timeline: [%d,%d), [%d,%d), dur=%d",
			decoded[0].StartMS, decoded[0].EndMS, decoded[1].StartMS, decoded[1].EndMS, meta.DurationMS)
	}
}
