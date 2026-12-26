package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chmouel/liseur-narrate/internal/epub"
	"github.com/chmouel/liseur-narrate/internal/generate"
	"github.com/chmouel/liseur-narrate/internal/jobs"
	"github.com/chmouel/liseur-narrate/internal/server"
)

func TestTranslateHTTP(t *testing.T) {
	dir := t.TempDir()
	original := makeTestEPUB(t, "en", "The Harbour")
	api := stubAPI(func(r *http.Request) *http.Response {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/responses" || !bytes.Contains(raw, []byte("fr-CA")) || !bytes.Contains(raw, []byte("Le Port")) {
			t.Errorf("wrong translation request")
			return reply(400, "")
		}
		return reply(200, fmt.Sprintf(`{"status":"completed","output":[{"content":[{"type":"output_text","text":%q}]}],"usage":{"input_tokens":10}}`, `{"paragraphs":[{"id":1,"text":"Le Port"}]}`))
	})
	m := jobs.NewManager(jobs.Config{DataDir: dir, OpenAI: generate.Client{APIKey: "test", TextModel: "text", Transport: api}})
	if err := m.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	ts := httptest.NewServer(server.New(m))
	defer ts.Close()
	for _, q := range []string{"", "language=English", "language=fr&quality=wrong", "language=fr&preview=yes", "language=fr&language=de"} {
		resp, err := http.Post(ts.URL+"/jobs/translate?"+q, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Fatalf("%s: %d", q, resp.StatusCode)
		}
	}
	form, ct := makeMultipart(t, original, "glossary", "words.json", [][]byte{[]byte(`{"Harbour":"Le Port"}`)})
	resp, err := http.Post(ts.URL+"/jobs/translate?language=fr-CA&quality=fast&wait=1", ct, form)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/epub+zip" {
		t.Fatalf("translation %d %v %.300s", resp.StatusCode, err, data)
	}
	base := ts.URL + resp.Header.Get("Location")
	_, raw, err := get(t, ts.Client(), base)
	var snap jobs.Snapshot
	if err != nil || json.Unmarshal(raw, &snap) != nil || snap.Kind != jobs.KindTranslate || snap.ResultType != "epub" || snap.Translation == nil || snap.Translation.Completed != 1 || snap.Translation.Usage.Input != 10 || snap.Generation != nil {
		t.Fatalf("snapshot: %s %v", raw, err)
	}
	src, err := os.ReadFile(filepath.Join(m.JobDir(snap.ID), "book.epub"))
	if err != nil || !bytes.Equal(src, original) {
		t.Fatal("overwrote input EPUB")
	}
	b, err := epub.ReadBook(m.ResultPath(snap.ID, snap.Kind))
	if err != nil || b.Language != "fr" || b.Chapters[0].Text != "Le Port" {
		t.Fatalf("translated EPUB %+v: %v", b, err)
	}
	res, body, err := get(t, ts.Client(), base+"/result?format=epub")
	if err != nil || res.StatusCode != 200 || !bytes.Equal(body, data) {
		t.Fatal("wrong download for explicit format=epub")
	}
	res, body, err = get(t, ts.Client(), base+"/result?format=m4b")
	if err != nil || res.StatusCode != 400 || !strings.Contains(string(body), "invalid_format") {
		t.Fatal("accepted M4B for translation")
	}
}
