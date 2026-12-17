package ctc

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRealInferenceFrenchAndEnglish(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	modelDir := os.Getenv("LISEUR_MODEL_DIR")
	if modelDir == "" {
		modelDir = filepath.Join(home, ".cache", "liseur-transcribe", "models", "mms-fa")
	}
	if _, err := os.Stat(filepath.Join(modelDir, "model.onnx")); err != nil {
		t.Skipf("model not installed at %s (set LISEUR_MODEL_DIR to run)", modelDir)
	}
	if _, err := exec.LookPath("espeak-ng"); err != nil {
		t.Skip("espeak-ng not installed")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}

	emitter, err := NewEmitter(modelDir, "", 4)
	if err != nil {
		t.Fatalf("NewEmitter failed: %v", err)
	}
	defer emitter.Close()

	info := emitter.Info()
	t.Logf("Model: %s", info.ID)
	t.Logf("SHA256: %s", info.SHA256)
	t.Logf("Inputs: %v, Outputs: %v, Vocab: %d", info.InputNames, info.OutputNames, info.VocabSize)

	cases := []struct {
		name     string
		voice    string
		sentence string
		wantSub  string
	}{
		{
			name:     "English",
			voice:    "en",
			sentence: "The rain had stopped and the sky was clear.",
			wantSub:  "rain",
		},
		{
			name:     "French",
			voice:    "fr",
			sentence: "Le soleil brillait sur les collines vertes.",
			wantSub:  "solei",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wav := filepath.Join(t.TempDir(), tc.name+".wav")
			if out, err := exec.Command("espeak-ng", "-v", tc.voice, "-w", wav, tc.sentence).CombinedOutput(); err != nil {
				t.Fatalf("espeak-ng failed: %v: %s", err, out)
			}
			pcm, err := exec.Command("ffmpeg", "-v", "error", "-i", wav, "-ac", "1", "-ar", "16000", "-f", "s16le", "-").Output()
			if err != nil {
				t.Fatalf("ffmpeg failed: %v", err)
			}
			durMS := int64(len(pcm)) / 2 * 1000 / 16000
			t0 := time.Now()
			em, err := emitter.EmitPCM16(pcm, 0, durMS)
			elapsed := time.Since(t0)
			if err != nil {
				t.Fatalf("EmitPCM16 failed: %v", err)
			}
			decoded := GreedyDecodeString(em, emitter.Vocab())
			rtf := elapsed.Seconds() / (float64(durMS) / 1000.0)
			t.Logf("%s: audio=%dms frames=%d frame_ms=%.2f elapsed=%v rtf=%.3f decoded=%q",
				tc.name, durMS, em.Frames, em.FrameDurationMS(), elapsed, rtf, decoded)
			if !strings.Contains(decoded, tc.wantSub) {
				t.Fatalf("expected greedy decode %q to contain %q", decoded, tc.wantSub)
			}
		})
	}
}
