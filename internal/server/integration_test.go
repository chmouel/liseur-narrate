package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chmouel/liseur-transcribe/internal/ctc"
	"github.com/chmouel/liseur-transcribe/internal/jobs"
	"github.com/chmouel/liseur-transcribe/internal/server"
	"github.com/chmouel/liseur-transcribe/internal/transcript"
)

type testModelProvider struct {
	mgr *ctc.ModelManager
}

func (p testModelProvider) Acquire(ctx context.Context, lang string) (jobs.EmissionEngine, error) {
	return p.mgr.Acquire(ctx, lang)
}

func TestLanguagePrecedence(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	if got := jobs.ResolveLanguage(strPtr("fr-FR"), "en-GB", strPtr("es")); got != "fr" {
		t.Fatalf("got %q, want fr", got)
	}
	if got := jobs.ResolveLanguage(nil, "en-GB", strPtr("es")); got != "en" {
		t.Fatalf("got %q, want en", got)
	}
	if got := jobs.ResolveLanguage(nil, "", strPtr("it-IT")); got != "it" {
		t.Fatalf("got %q, want it", got)
	}
}

func TestRealQuartzNetEndToEndLanguages(t *testing.T) {
	if _, err := exec.LookPath("espeak-ng"); err != nil {
		t.Skip("espeak-ng not installed")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	cacheDir := filepath.Join(home, ".cache", "liseur-transcribe")
	models := &ctc.ModelManager{
		CacheDir:      cacheDir,
		Threads:       2,
		AllowDownload: true,
	}
	defer models.Close()

	mgr := jobs.NewManager(jobs.Config{
		DataDir:      filepath.Join(t.TempDir(), "jobs"),
		ChunkSeconds: 30,
		Provider:     testModelProvider{mgr: models},
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	ts := httptest.NewServer(server.New(mgr))
	defer ts.Close()

	cases := []struct {
		name     string
		epubLang string
		reqLang  string // empty tests EPUB metadata auto-selection
		voice    string
		passages []string
	}{
		{
			name:     "English",
			epubLang: "en-GB",
			reqLang:  "",
			voice:    "en",
			passages: []string{
				"The rain had stopped and the morning sun shone brightly over the quiet valley.",
				"A cool breeze carried the scent of pine trees along the narrow mountain road.",
				"We walked slowly toward the old stone bridge beside the river.",
			},
		},
		{
			name:     "French",
			epubLang: "fr-CA",
			reqLang:  "fr-FR",
			voice:    "fr",
			passages: []string{
				"Bonjour tout le monde, nous marchions ensemble sur le petit chemin qui mène vers la rivière.",
				"Un vent léger traversait la vallée calme autour du vieux village de pierre.",
				"Les habitants ouvraient leurs volets en bois peint sur la place centrale.",
			},
		},
		{
			name:     "Italian",
			epubLang: "it",
			reqLang:  "",
			voice:    "it",
			passages: []string{
				"Il sole del mattino illuminava lentamente le colline verdi e i grandi alberi.",
				"Una brezza leggera attraversava la valle tranquilla intorno al vecchio paese di pietra.",
				"Camminavamo insieme lungo il piccolo sentiero che porta verso il fiume.",
			},
		},
		{
			name:     "Spanish",
			epubLang: "es-ES",
			reqLang:  "",
			voice:    "es",
			passages: []string{
				"El sol de la mañana iluminaba suavemente las colinas verdes y los grandes árboles.",
				"Una brisa ligera cruzaba el valle tranquilo alrededor del viejo pueblo de piedra.",
				"Caminábamos juntos por el pequeño sendero que lleva hacia el río.",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fullText := strings.Join(tc.passages, " ")
			epubBytes := makeTestEPUB(t, tc.epubLang, fullText)

			dir := t.TempDir()
			wavPath := filepath.Join(dir, "speech.wav")
			m4bPath := filepath.Join(dir, "book.m4b")
			if out, err := exec.Command("espeak-ng", "-v", tc.voice, "-s", "145", "-w", wavPath, fullText).CombinedOutput(); err != nil {
				t.Fatalf("espeak-ng: %v: %s", err, out)
			}
			if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-i", wavPath, "-c:a", "aac", "-b:a", "64k", "-f", "ipod", m4bPath).CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg m4b: %v: %s", err, out)
			}
			m4bBytes, err := os.ReadFile(m4bPath)
			if err != nil {
				t.Fatal(err)
			}

			url := ts.URL + "/jobs?wait=1"
			if tc.reqLang != "" {
				url = ts.URL + "/jobs?language=" + tc.reqLang + "&wait=1"
			}

			t0 := time.Now()
			body, ct := makeMultipart(t, epubBytes, "m4b", "book.m4b", [][]byte{m4bBytes})
			resp, err := http.Post(url, ct, body)
			elapsed := time.Since(t0)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(raw))
			}

			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			var hdr transcript.Header
			if err := json.Unmarshal([]byte(lines[0]), &hdr); err != nil {
				t.Fatal(err)
			}
			rtf := elapsed.Seconds() / (float64(hdr.DurationMS) / 1000.0)
			t.Logf("%s: engine=%v duration=%dms elapsed=%v rtf=%.4f (%.1fx) passages=%d coverage=%.2f%% matched_text=%.2f%% matched_speech=%.2f%%",
				tc.name, hdr.Engines, hdr.DurationMS, elapsed, rtf, 1.0/rtf,
				hdr.Alignment.Passages,
				hdr.Alignment.PassageCoverage*100,
				hdr.Alignment.MatchedText*100,
				hdr.Alignment.MatchedSpeech*100,
			)
			if hdr.Alignment.Passages < 2 {
				t.Fatalf("expected at least 2 aligned passages, got %d", hdr.Alignment.Passages)
			}

			var totalWords int
			for _, line := range lines[1:] {
				var ch transcript.ChunkLine
				if err := json.Unmarshal([]byte(line), &ch); err != nil {
					t.Fatal(err)
				}
				for _, p := range ch.Passages {
					totalWords += len(p.Words)
				}
			}
			if totalWords < 10 {
				t.Fatalf("expected >= 10 aligned words, got %d", totalWords)
			}

			liseurSyncDir := "/home/chmouel/git/perso/liseur-sync"
			if _, err := os.Stat(filepath.Join(liseurSyncDir, "go.mod")); err == nil {
				verifyWithLiseurSync(t, liseurSyncDir, epubBytes, raw, hdr)
			}
		})
	}

	t.Run("MismatchRejection", func(t *testing.T) {
		enEPUB := makeTestEPUB(t, "en", "The rain had stopped and the morning sun shone brightly over the quiet valley. A cool breeze carried the scent of pine trees along the narrow mountain road.")
		dir := t.TempDir()
		wavPath := filepath.Join(dir, "fr.wav")
		m4bPath := filepath.Join(dir, "fr.m4b")
		frText := "Bonjour tout le monde, aujourd'hui nous allons visiter le grand musée d'histoire naturelle à Paris avec nos amis."
		if out, err := exec.Command("espeak-ng", "-v", "fr", "-w", wavPath, frText).CombinedOutput(); err != nil {
			t.Fatalf("espeak-ng: %v: %s", err, out)
		}
		if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-i", wavPath, "-c:a", "aac", "-b:a", "64k", "-f", "ipod", m4bPath).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg: %v: %s", err, out)
		}
		m4bBytes, _ := os.ReadFile(m4bPath)

		body, ct := makeMultipart(t, enEPUB, "m4b", "book.m4b", [][]byte{m4bBytes})
		resp, err := http.Post(ts.URL+"/jobs?language=en&wait=1", ct, body)
		if err != nil {
			t.Fatal(err)
		}
		var snap jobs.Snapshot
		_ = json.NewDecoder(resp.Body).Decode(&snap)
		resp.Body.Close()
		if resp.StatusCode != 422 || snap.State != "mismatch" {
			t.Fatalf("expected 422 mismatch, got %d %+v", resp.StatusCode, snap)
		}
	})
}

func verifyWithLiseurSync(t *testing.T, liseurSyncDir string, epubBytes, transcribeBytes []byte, hdr transcript.Header) {
	t.Helper()
	dir := t.TempDir()
	epubPath := filepath.Join(dir, "book.epub")
	trPath := filepath.Join(dir, "book.transcribe")
	_ = os.WriteFile(epubPath, epubBytes, 0o600)
	_ = os.WriteFile(trPath, transcribeBytes, 0o600)

	harnessDir := filepath.Join(dir, "harness")
	if err := os.MkdirAll(harnessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"go.mod", "go.sum"} {
		raw, err := os.ReadFile(filepath.Join(liseurSyncDir, f))
		if err != nil {
			t.Fatalf("read liseur-sync %s: %v", f, err)
		}
		if err := os.WriteFile(filepath.Join(harnessDir, f), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(liseurSyncDir, "internal"), filepath.Join(harnessDir, "internal")); err != nil {
		t.Fatal(err)
	}

	harness := filepath.Join(harnessDir, "verify_main.go")
	src := `package main

import (
	"context"
	"fmt"
	"os"
	"strconv"

	"github.com/chmouel/liseur-sync/internal/audiomap"
	"github.com/chmouel/liseur-sync/internal/epub"
)

func main() {
	epubPath, trPath, epubSHA, audioSHA := os.Args[1], os.Args[2], os.Args[3], os.Args[4]
	durSec, _ := strconv.ParseFloat(os.Args[5], 64)

	ef, err := os.Open(epubPath)
	if err != nil { panic(err) }
	defer ef.Close()
	fi, _ := ef.Stat()
	pub, err := epub.OpenPublication(context.Background(), ef, fi.Size(), epub.DefaultLimits())
	if err != nil { panic(err) }
	defer pub.Close()

	tf, err := os.Open(trPath)
	if err != nil { panic(err) }
	defer tf.Close()

	m, err := audiomap.ReadTranscript(context.Background(), tf, pub, epubSHA, audioSHA, durSec)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ReadTranscript failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("OK segments=%d duration=%.3f\n", len(m.Segments), m.Duration)
}
`
	if err := os.WriteFile(harness, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	durSec := float64(hdr.DurationMS) / 1000.0
	cmd := exec.Command("go", "run", harness, epubPath, trPath, hdr.EPUBSHA256, hdr.AudioSHA256,
		strings.TrimRight(strings.TrimRight(formatFloat(durSec), "0"), "."))
	cmd.Dir = harnessDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("liseur-sync ReadTranscript verification failed: %v\n%s", err, string(out))
	}
	t.Logf("liseur-sync ReadTranscript: %s", strings.TrimSpace(string(out)))
}

func formatFloat(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}
