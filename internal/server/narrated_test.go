package server_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chmouel/liseur-transcribe/internal/ctc"
	"github.com/chmouel/liseur-transcribe/internal/epub"
	"github.com/chmouel/liseur-transcribe/internal/jobs"
	"github.com/chmouel/liseur-transcribe/internal/server"
)

const narratedText = "The rain had stopped and the sky was clear."

// rewriteEntry returns a copy of a zip with one entry's content changed.
func rewriteEntry(t *testing.T, raw []byte, name string, edit func(string) string) []byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range zr.File {
		if f.Name != name {
			if err := zw.Copy(f); err != nil {
				t.Fatal(err)
			}
			continue
		}
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		w, _ := zw.Create(name)
		_, _ = io.WriteString(w, edit(string(b)))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func narratedServer(t *testing.T, delay time.Duration) (*jobs.Manager, *server.Server, *httptest.Server, string) {
	t.Helper()
	tmp := t.TempDir()
	mgr := jobs.NewManager(jobs.Config{
		DataDir:      filepath.Join(tmp, "jobs"),
		ChunkSeconds: 30,
		Engine: &fakeEngine{
			vocab: ctc.DefaultEnglishVocab(),
			text:  epub.NormalizeForModel(narratedText),
			delay: delay,
		},
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Stop)
	srv := server.New(mgr)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return mgr, srv, ts, tmp
}

func uploadJob(t *testing.T, ts *httptest.Server, epubBytes, m4b []byte, wait bool) string {
	t.Helper()
	body, ct := makeMultipart(t, epubBytes, "m4b", "book.m4b", [][]byte{m4b})
	url := ts.URL + "/jobs?language=en"
	if wait {
		url += "&wait=1"
	}
	resp, err := http.Post(url, ct, body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if (wait && resp.StatusCode != 200) || (!wait && resp.StatusCode != 202) {
		t.Fatalf("submit: %d", resp.StatusCode)
	}
	return strings.TrimPrefix(resp.Header.Get("Location"), "/jobs/")
}

func get(t *testing.T, c *http.Client, url string) (*http.Response, []byte) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func errorCode(b []byte) string {
	var e map[string]any
	_ = json.Unmarshal(b, &e)
	s, _ := e["error_code"].(string)
	return s
}

func TestNarratedEPUBDownload(t *testing.T) {
	mgr, _, ts, tmp := narratedServer(t, 0)
	m4b := makeTestAudio(t, filepath.Join(tmp, "book.m4b"), "3")
	id := uploadJob(t, ts, makeTestEPUB(t, "en", narratedText), m4b, true)
	base := ts.URL + "/jobs/" + id + "/result"

	if resp, b := get(t, http.DefaultClient, base+"?format=pdf"); resp.StatusCode != 400 || errorCode(b) != "invalid_format" {
		t.Fatalf("bad format: %d %s", resp.StatusCode, b)
	}

	restore := server.SetFreeBytesForTest(func(string) (int64, error) { return 0, nil })
	if resp, b := get(t, http.DefaultClient, base+"?format=epub"); resp.StatusCode != 507 || errorCode(b) != "insufficient_storage" {
		t.Fatalf("full disk: %d %s", resp.StatusCode, b)
	}
	restore()

	// Concurrent requests share one build and get the same file.
	var wg sync.WaitGroup
	bodies := make([][]byte, 3)
	for i := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, b := get(t, http.DefaultClient, base+"?format=epub")
			if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/epub+zip" ||
				resp.Header.Get("X-Overlay-Word-Coverage") == "" || !strings.Contains(resp.Header.Get("Content-Disposition"), "book-narrated.epub") {
				t.Errorf("epub: %d %v %s", resp.StatusCode, resp.Header, b)
			}
			bodies[i] = b
		}()
	}
	wg.Wait()
	for _, b := range bodies[1:] {
		if !bytes.Equal(b, bodies[0]) {
			t.Fatal("concurrent exports returned different files")
		}
	}
	zr, err := zip.NewReader(bytes.NewReader(bodies[0]), int64(len(bodies[0])))
	if err != nil {
		t.Fatal(err)
	}
	var smil bool
	for _, f := range zr.File {
		smil = smil || strings.HasSuffix(f.Name, ".smil")
	}
	if zr.File[0].Name != "mimetype" || !smil {
		t.Fatal("download is not a narrated EPUB")
	}
	entries, _ := os.ReadDir(mgr.JobDir(id))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover %s", e.Name())
		}
	}

	// A later request is served from the cached export with its report.
	resp, b := get(t, http.DefaultClient, base+"?format=epub")
	if resp.StatusCode != 200 || !bytes.Equal(b, bodies[0]) || resp.Header.Get("X-Overlay-Cues") == "" || resp.Header.Get("X-Overlay-Word-Coverage") != "1.0000" {
		t.Fatalf("cached export: %d %v", resp.StatusCode, resp.Header)
	}

	// The default download is unchanged.
	if resp, b := get(t, http.DefaultClient, base); resp.StatusCode != 200 || !strings.HasPrefix(string(b), `{"format":"liseur-transcribe"`) {
		t.Fatalf("transcript: %d %.60s", resp.StatusCode, b)
	}
}

func TestNarratedEPUBUnavailableAndUnsupported(t *testing.T) {
	_, _, ts, tmp := narratedServer(t, 300*time.Millisecond)
	m4b := makeTestAudio(t, filepath.Join(tmp, "book.m4b"), "3")
	epub2 := rewriteEntry(t, makeTestEPUB(t, "en", narratedText), "package.opf", func(s string) string {
		return strings.Replace(s, `version="3.0"`, `version="2.0"`, 1)
	})
	id := uploadJob(t, ts, epub2, m4b, false)
	base := ts.URL + "/jobs/" + id + "/result"
	if resp, _ := get(t, http.DefaultClient, base+"?format=epub"); resp.StatusCode != 409 {
		t.Fatalf("active job: %d", resp.StatusCode)
	}
	if resp, b := get(t, http.DefaultClient, base+"?format=epub&wait=1"); resp.StatusCode != 422 || errorCode(b) != "unsupported_epub" {
		t.Fatalf("epub2: %d %s", resp.StatusCode, b)
	}
	// A failed export leaves the transcript downloadable.
	if resp, _ := get(t, http.DefaultClient, base); resp.StatusCode != 200 {
		t.Fatalf("transcript after failed export: %d", resp.StatusCode)
	}
}

func TestNarratedEPUBLocalJob(t *testing.T) {
	_, srv, ts, tmp := narratedServer(t, 0)
	epubPath := filepath.Join(tmp, "book.epub")
	orig := makeTestEPUB(t, "en", narratedText)
	if err := os.WriteFile(epubPath, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	m4bPath := filepath.Join(tmp, "book.m4b")
	makeTestAudio(t, m4bPath, "3")

	sock := filepath.Join(tmp, "s.sock")
	ul, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	unixHTTP := srv.NewHTTPServer(true)
	go unixHTTP.Serve(ul)
	t.Cleanup(func() { unixHTTP.Close() })
	unix := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}

	payload, _ := json.Marshal(map[string]string{"epub": epubPath, "m4b": m4bPath})
	resp, err := unix.Post("http://localhost/jobs/local?language=en", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	id := strings.TrimPrefix(resp.Header.Get("Location"), "/jobs/")
	if resp, _ := get(t, http.DefaultClient, ts.URL+"/jobs/"+id+"/result?wait=1"); resp.StatusCode != 200 {
		t.Fatalf("local job: %d", resp.StatusCode)
	}
	path := "/jobs/" + id + "/result?format=epub"

	if resp, b := get(t, http.DefaultClient, ts.URL+path); resp.StatusCode != 403 || errorCode(b) != "local_export" {
		t.Fatalf("tcp export of local job: %d %s", resp.StatusCode, b)
	}
	changed := rewriteEntry(t, orig, "ch.xhtml", func(s string) string { return strings.Replace(s, "rain", "snow", 1) })
	if err := os.WriteFile(epubPath, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if resp, b := get(t, unix, "http://localhost"+path); resp.StatusCode != 409 || errorCode(b) != "inputs_changed" {
		t.Fatalf("changed epub: %d %s", resp.StatusCode, b)
	}
	if err := os.WriteFile(epubPath, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	moved := m4bPath + ".moved"
	if err := os.Rename(m4bPath, moved); err != nil {
		t.Fatal(err)
	}
	if resp, b := get(t, unix, "http://localhost"+path); resp.StatusCode != 409 || errorCode(b) != "inputs_changed" {
		t.Fatalf("missing recording: %d %s", resp.StatusCode, b)
	}
	if err := os.Rename(moved, m4bPath); err != nil {
		t.Fatal(err)
	}
	if resp, _ := get(t, unix, "http://localhost"+path); resp.StatusCode != 200 {
		t.Fatalf("unix export: %d", resp.StatusCode)
	}
}

func TestNarratedEPUBDeleteDuringExport(t *testing.T) {
	mgr, _, ts, tmp := narratedServer(t, 0)
	m4b := makeTestAudio(t, filepath.Join(tmp, "book.m4b"), "3")
	id := uploadJob(t, ts, makeTestEPUB(t, "en", narratedText), m4b, true)
	errc := make(chan error, 1)
	go func() {
		_, err := mgr.Export(context.Background(), id, jobs.ExportOptions{})
		errc <- err
	}()
	time.Sleep(20 * time.Millisecond)
	if err := mgr.Delete(id); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil && !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("export after delete: %v", err)
	}
	if _, err := os.Stat(mgr.JobDir(id)); !os.IsNotExist(err) {
		t.Fatalf("job dir survived delete: %v", err)
	}
}
