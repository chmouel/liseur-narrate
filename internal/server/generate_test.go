package server_test

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/chmouel/liseur-narrate/internal/audio"
	"github.com/chmouel/liseur-narrate/internal/generate"
	"github.com/chmouel/liseur-narrate/internal/jobs"
	"github.com/chmouel/liseur-narrate/internal/server"
)

type stubAPI func(*http.Request) *http.Response

func (f stubAPI) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

func reply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Retry-After": {"0"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func passage(t *testing.T, message string) string {
	t.Helper()
	cue, text, ok := strings.Cut(message, "\n<passage>\n")
	if !ok || cue == "" || !strings.HasSuffix(text, "\n</passage>") {
		t.Error("missing narration cue or passage delimiters")
	}
	return strings.TrimSuffix(text, "\n</passage>")
}

func frenchBook(t *testing.T) []byte {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	add := func(name, body string) {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	add("mimetype", "application/epub+zip")
	add("book.opf", `<package version="2.0"><metadata><title>L’été</title><creator>Anne</creator><language>fr-FR</language><meta name="cover" content="art"/></metadata>
	<manifest><item id="art" href="cover.png"/><item id="toc" href="toc.ncx" media-type="application/x-dtbncx+xml"/>
	<item id="b" href="b.xhtml"/><item id="a" href="a.xhtml"/></manifest>
	<spine toc="toc"><itemref idref="a"/><itemref idref="b"/></spine></package>`)
	add("toc.ncx", `<ncx><navMap><navPoint><navLabel><text>Le départ</text></navLabel><content src="a.xhtml#first"/></navPoint></navMap></ncx>`)
	add("a.xhtml", `<p>« Je reviendrai, dit Claire. Attends-moi. »</p><p>— Qui est là ?</p>`)
	add("b.xhtml", `<h2>Retour</h2><p>Il faisait déjà nuit.</p>`)
	w, err := z.Create("cover.png")
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(w, image.NewRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestGenerateResume(t *testing.T) {
	dir := t.TempDir()
	tone := makeTestAudio(t, filepath.Join(dir, "tone.wav"), "0.2")
	// OpenAI returns a streaming WAV with unknown RIFF and data lengths.
	for _, offset := range []int{4, bytes.Index(tone, []byte("data")) + 4} {
		copy(tone[offset:], "\xff\xff\xff\xff")
	}
	wav := base64.StdEncoding.EncodeToString(tone)
	var analysis int
	var texts, voices []string
	api := stubAPI(func(r *http.Request) *http.Response {
		if r.Header.Get("Authorization") != "Bearer test-secret" {
			t.Error("missing authorization")
		}
		switch r.URL.Path {
		case "/v1/responses":
			analysis++
			body, _ := io.ReadAll(r.Body)
			if !bytes.Contains(body, []byte(`"type":"json_schema"`)) {
				t.Error("expected structured output")
			}
			result := `{"characters":[{"id":"c","name":"Claire","aliases":["Claire Martin"],"hint":""}],
			"paragraphs":[{"id":1,"fragments":[{"speaker":"c","text":"« Je reviendrai, "},{"speaker":"narrator","text":"dit Claire. "},{"speaker":"Claire Martin","text":"Attends-moi. »"}]},
			{"id":2,"fragments":[{"speaker":"unknown","text":"— Qui est là ?"}]}]}`
			if analysis > 1 {
				if !bytes.Contains(body, []byte("Claire Martin")) {
					t.Error("cast lost")
				}
				result = `{"characters":[],"paragraphs":[{"id":3,"fragments":[{"speaker":"c","text":"Wrong!"}]}]}`
			}
			return reply(200, fmt.Sprintf(`{"status":"completed","output":[{"content":[{"type":"output_text","text":%q}]}],"usage":{"input_tokens":10,"output_tokens":5}}`, result))
		case "/v1/chat/completions":
			var req struct {
				Audio    struct{ Voice, Format string }
				Messages []struct{ Content string }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 || !strings.Contains(req.Messages[0].Content, "fr-FR") || req.Audio.Format != "wav" {
				t.Error("bad speech request")
				return reply(400, "")
			}
			voices = append(voices, req.Audio.Voice)
			texts = append(texts, passage(t, req.Messages[1].Content))
			if len(texts) == 4 {
				return reply(429, `{"error":{"code":"insufficient_quota","message":"test-secret"}}`)
			}
			return reply(200, fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"audio":{"transcript":"lu","data":"%s"}}}],"usage":{"completion_tokens":9,"completion_tokens_details":{"audio_tokens":8}}}`, wav))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			return reply(400, "")
		}
	})
	start := func() (*jobs.Manager, *httptest.Server) {
		m := jobs.NewManager(jobs.Config{DataDir: dir, OpenAI: generate.Client{APIKey: "test-secret", AudioModel: "audio", TextModel: "text", Transport: api}})
		if err := m.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		return m, httptest.NewServer(server.New(m))
	}
	m, ts := start()
	form, ct := makeMultipart(t, frenchBook(t), "voices", "voices.json", [][]byte{[]byte(`{"Claire":"echo"}`)})
	resp, err := http.Post(ts.URL+"/jobs/generate?wait=1", ct, form)
	if err != nil {
		t.Fatal(err)
	}
	var snap jobs.Snapshot
	err = json.NewDecoder(resp.Body).Decode(&snap)
	resp.Body.Close()
	ts.Close()
	m.Stop()
	if err != nil || resp.StatusCode != 409 || snap.State != "failed" || snap.Generation.Completed != 3 || snap.Generation.Clips != 6 || len(snap.Generation.Warnings) != 1 || !strings.Contains(*snap.Error, "quota") {
		t.Fatalf("expected resumable failure: %+v %v", snap, err)
	}
	jobDir := m.JobDir(snap.ID)
	if _, err := os.Stat(filepath.Join(jobDir, "book.m4b")); !os.IsNotExist(err) {
		t.Fatal("published incomplete book")
	}
	for _, file := range []string{"job.json", "plan.json", "clips/000001.json"} {
		raw, err := os.ReadFile(filepath.Join(jobDir, file))
		if err != nil || bytes.Contains(raw, []byte("test-secret")) {
			t.Fatalf("bad checkpoint %s", file)
		}
		if file == "clips/000001.json" && !bytes.Contains(raw, []byte(`"transcript": "lu"`)) {
			t.Error("transcript lost")
		}
		if file == "plan.json" {
			// A manual narrator change should invalidate just the incise so far.
			raw = bytes.Replace(raw, []byte(`"voice": "alloy"`), []byte(`"voice": "sage"`), 1)
			if err := os.WriteFile(filepath.Join(jobDir, file), raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	m, ts = start()
	defer m.Stop()
	defer ts.Close()
	base := ts.URL + "/jobs/" + snap.ID
	resp, err = http.Post(base+"/resume", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	resp, body, err := get(t, ts.Client(), base+"/result?wait=1")
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "audio/mp4" {
		t.Fatalf("result: %v %.500s", err, body)
	}
	snap, err = m.Get(snap.ID)
	if err != nil || snap.ResultType != "m4b" || snap.Generation.Completed != 6 || snap.Generation.Usage.Audio != 56 || snap.Generation.Usage.Input != 30 {
		t.Fatalf("bad progress %+v", snap.Generation)
	}
	if analysis != 3 || !slices.Equal(voices, []string{"echo", "alloy", "echo", "alloy", "sage", "sage", "sage", "sage"}) || !slices.Equal(texts, []string{"« Je reviendrai, ", "dit Claire. ", "Attends-moi. »", "— Qui est là ?", "dit Claire. ", "— Qui est là ?", "Retour", "Il faisait déjà nuit."}) {
		t.Fatalf("analysis=%d voices=%v text=%q", analysis, voices, texts)
	}
	file := filepath.Join(dir, "download.m4b")
	if err := os.WriteFile(file, body, 0600); err != nil {
		t.Fatal(err)
	}
	meta, err := audio.Describe(t.Context(), audio.Source{Single: file})
	if err != nil || len(meta.Chapters) != 2 || meta.Chapters[0].Title != "Le départ" || meta.Chapters[1].Title != "Retour" || meta.Chapters[1].StartMS != 1720 {
		t.Fatalf("chapters %+v: %v", meta, err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format_tags=title,artist,description:stream=codec_name,sample_rate", file).Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"L’été", "Anne", "AI-generated", "aac", "24000", "png"} {
		if !bytes.Contains(out, []byte(want)) {
			t.Errorf("missing %s: %s", want, out)
		}
	}
}

func TestGenerateSingleVoicePreview(t *testing.T) {
	dir := t.TempDir()
	wav := base64.StdEncoding.EncodeToString(makeTestAudio(t, filepath.Join(dir, "tone.wav"), "0.1"))
	var spoken strings.Builder
	attempts := 0
	api := stubAPI(func(r *http.Request) *http.Response {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected analysis")
			return reply(400, "")
		}
		var req struct {
			Audio    struct{ Voice string }
			Messages []struct{ Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Audio.Voice != "coral" || !strings.Contains(req.Messages[0].Content, "en-GB") {
			t.Error("wrong narrator or locale")
			return reply(400, "")
		}
		attempts++
		switch attempts {
		case 1:
			return reply(429, `{"error":{"code":"rate_limit_exceeded"}}`)
		case 2:
			return reply(200, `{"choices":[{"finish_reason":"length"}]}`)
		}
		spoken.WriteString(passage(t, req.Messages[1].Content))
		return reply(200, fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"audio":{"data":"%s"}}}]}`, wav))
	})
	m := jobs.NewManager(jobs.Config{DataDir: dir, OpenAI: generate.Client{APIKey: "test", Transport: api}})
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	ts := httptest.NewServer(server.New(m))
	defer ts.Close()
	book := makeTestEPUB(t, "fr", strings.Repeat("It’s a lovely day. ", 200))
	form, ct := makeMultipart(t, book, "", "", nil)
	resp, err := http.Post(ts.URL+"/jobs/generate?single_voice=1&preview=1&language=en-GB&narrator=coral&wait=1", ct, form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || spoken.String() != strings.TrimSpace(strings.Repeat("It’s a lovely day. ", 125)) {
		t.Fatalf("status %d, preview %d words", resp.StatusCode, len(strings.Fields(spoken.String())))
	}
}

func TestGenerateProfanityDialogueRejectsConversationalReply(t *testing.T) {
	const dialogue = "— Le fils de pute !"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "book.epub"), makeTestEPUB(t, "fr-FR", dialogue), 0600); err != nil {
		t.Fatal(err)
	}
	wav := base64.StdEncoding.EncodeToString(makeTestAudio(t, filepath.Join(dir, "tone.wav"), "0.1"))
	calls := 0
	var instructions []string
	api := stubAPI(func(r *http.Request) *http.Response {
		var req struct {
			Messages []struct{ Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 || passage(t, req.Messages[1].Content) != dialogue {
			t.Error("dialogue changed")
			return reply(400, "")
		}
		calls++
		instructions = append(instructions, req.Messages[0].Content)
		transcript := "Bien sûr, je peux vous aider à traduire de l’anglais vers le français."
		if calls == 4 {
			transcript = "Traduit de l’anglais."
		}
		return reply(200, fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"audio":{"transcript":%q,"data":"%s"}}}],"usage":{"completion_tokens":9}}`, transcript, wav))
	})
	client := generate.Client{APIKey: "test", Transport: api}
	var usage generate.Usage
	run := func() error {
		return client.Run(t.Context(), dir, generate.Options{SingleVoice: true}, "", usage, func(_, _ string, p generate.Progress) error {
			usage = p.Usage
			return nil
		})
	}
	if err := run(); err == nil || !strings.Contains(err.Error(), "extra words") || calls != 2 {
		t.Fatalf("expected a bounded failure, got %v after %d requests", err, calls)
	}
	if _, err := os.Stat(filepath.Join(dir, "clips", "000001.wav")); !os.IsNotExist(err) {
		t.Fatal("cached an answer instead of a reading")
	}
	if err := run(); err != nil || calls != 4 || usage.Output != 36 {
		t.Fatalf("retry failed: %v, requests %d, usage %+v", err, calls, usage)
	}
	if instructions[0] == instructions[1] || !strings.Contains(instructions[1], "fictional book") || !strings.Contains(instructions[1], "profanity") {
		t.Fatal("retry did not use the stronger narration instruction")
	}
	rec, err := os.ReadFile(filepath.Join(dir, "clips", "000001.json"))
	if err != nil || !bytes.Contains(rec, []byte(`"retry_instruction":`)) {
		t.Fatal("retry instruction not saved with clip metadata")
	}
}

func TestRestoreBeforeJobKinds(t *testing.T) {
	dir := t.TempDir()
	id := jobs.NewHexID()
	m := jobs.NewManager(jobs.Config{DataDir: dir})
	if err := os.Mkdir(m.JobDir(id), 0700); err != nil {
		t.Fatal(err)
	}
	contents := `{"format":"liseur-narrate","version":1,"duration_ms":1000}`
	for name, data := range map[string]string{"job.json": fmt.Sprintf(`{"id":%q,"state":"running"}`, id), "book.narrate": contents} {
		if err := os.WriteFile(filepath.Join(m.JobDir(id), name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	snap, err := m.Get(id)
	if err != nil || snap.State != "done" || snap.Kind != "align" || snap.ResultType != "narrate" || snap.SavedMS != 1000 {
		t.Fatalf("restored %+v %v", snap, err)
	}
	rec := httptest.NewRecorder()
	server.New(m).ServeHTTP(rec, httptest.NewRequest("GET", "/jobs/"+id+"/result", nil))
	if rec.Code != 200 || rec.Body.String() != contents || !strings.Contains(rec.Header().Get("Content-Disposition"), "book.narrate") {
		t.Fatal("wrong legacy download")
	}
}
