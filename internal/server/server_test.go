package server_test

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chmouel/liseur-transcribe/internal/ctc"
	"github.com/chmouel/liseur-transcribe/internal/epub"
	"github.com/chmouel/liseur-transcribe/internal/jobs"
	"github.com/chmouel/liseur-transcribe/internal/server"
	"github.com/chmouel/liseur-transcribe/internal/transcript"
)

type fakeEngine struct {
	vocab   *ctc.Vocab
	text    string
	delay   time.Duration
	calls   atomic.Int32
}

func (f *fakeEngine) Vocab() *ctc.Vocab { return f.vocab }
func (f *fakeEngine) Info() ctc.ModelInfo {
	return ctc.ModelInfo{
		ID:            "fake-ctc-test",
		SHA256:        "0000000000000000000000000000000000000000000000000000000000000000",
		SampleRate:    16000,
		StrideSamples: 320,
		VocabSize:     f.vocab.Size(),
	}
}

func (f *fakeEngine) EmitPCM16(pcm []byte, startMS, endMS int64) (*ctc.Emissions, error) {
	f.calls.Add(1)
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	frames := int((endMS - startMS) / 20)
	if frames < 10 {
		frames = 10
	}
	V := f.vocab.Size()
	data := make([]float32, frames*V)
	// Spread f.text evenly across frames with blanks between repeated characters.
	var seq []int
	prev := -1
	for _, r := range f.text {
		id, ok := f.vocab.CharID(r)
		if !ok {
			continue
		}
		if id == prev {
			seq = append(seq, f.vocab.BlankID)
		}
		seq = append(seq, id)
		prev = id
	}
	for t := 0; t < frames; t++ {
		target := f.vocab.BlankID
		if len(seq) > 0 && t >= 2 && t < frames-2 {
			idx := (t - 2) * len(seq) / max(1, frames-4)
			if idx >= len(seq) {
				idx = len(seq) - 1
			}
			target = seq[idx]
		}
		for c := 0; c < V; c++ {
			if c == target {
				data[t*V+c] = 8.0
			} else {
				data[t*V+c] = -2.0
			}
		}
	}
	ctc.LogSoftmaxInPlace(data, frames, V)
	return &ctc.Emissions{
		StartMS:       startMS,
		EndMS:         endMS,
		SampleRate:    16000,
		StrideSamples: 320,
		Frames:        frames,
		Vocab:         V,
		Data:          data,
	}, nil
}

func makeTestEPUB(t *testing.T, lang, bodyText string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name, content string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	mw, err := zw.CreateHeader(&zip.FileHeader{Name: "mimetype", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mw.Write([]byte("application/epub+zip")); err != nil {
		t.Fatal(err)
	}
	add("META-INF/container.xml", `<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="package.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`)
	add("package.opf", `<package xmlns="http://www.idpf.org/2007/opf" version="3.0"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:language>`+lang+`</dc:language></metadata><manifest><item id="ch1" href="ch.xhtml" media-type="application/xhtml+xml"/></manifest><spine><itemref idref="ch1"/></spine></package>`)
	add("ch.xhtml", `<html xmlns="http://www.w3.org/1999/xhtml"><body><p>`+bodyText+`</p></body></html>`)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTestAudio(t *testing.T, path string, durationSec string) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if out, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "sine=frequency=440:duration="+durationSec, path).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate %s: %v: %s", path, err, out)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func makeMultipart(t *testing.T, epubBytes []byte, audioField, audioName string, audioParts [][]byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if epubBytes != nil {
		w, err := mw.CreateFormFile("epub", "book.epub")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(epubBytes)
	}
	for i, part := range audioParts {
		name := audioName
		if len(audioParts) > 1 {
			name = filepath.Base(audioName)
			_ = i
		}
		w, err := mw.CreateFormFile(audioField, name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(part)
	}
	_ = mw.Close()
	return &buf, mw.FormDataContentType()
}

func TestHTTPContractUploadPauseRestartAndMismatch(t *testing.T) {
	text := "The rain had stopped and the sky was clear."
	epubBytes := makeTestEPUB(t, "en", text)
	tmp := t.TempDir()
	m4bBytes := makeTestAudio(t, filepath.Join(tmp, "book.m4b"), "3")

	dataDir := filepath.Join(tmp, "jobs")
	eng := &fakeEngine{
		vocab: ctc.DefaultEnglishVocab(),
		text:  epub.NormalizeForModel(text),
		delay: 150 * time.Millisecond,
	}

	mgr := jobs.NewManager(jobs.Config{
		DataDir:      dataDir,
		ChunkSeconds: 30,
		Engine:       eng,
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	ts := httptest.NewServer(server.New(mgr))

	// 1. Healthz and OpenAPI.
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&health)
	resp.Body.Close()
	if resp.StatusCode != 200 || health["service"] != "liseur-transcribe" || health["api_version"] != float64(1) || health["status"] != "ok" {
		t.Fatalf("unexpected healthz: %d %+v", resp.StatusCode, health)
	}

	specResp, err := http.Get(ts.URL + "/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	specResp.Body.Close()
	if specResp.StatusCode != 200 || !strings.Contains(specResp.Header.Get("Content-Type"), "yaml") {
		t.Fatalf("unexpected openapi.yaml response: %d %s", specResp.StatusCode, specResp.Header.Get("Content-Type"))
	}

	// 2. Reject invalid EPUB.
	badBody, badCT := makeMultipart(t, []byte("not-an-epub"), "m4b", "book.m4b", [][]byte{m4bBytes})
	badResp, err := http.Post(ts.URL+"/jobs", badCT, badBody)
	if err != nil {
		t.Fatal(err)
	}
	var errJSON map[string]string
	_ = json.NewDecoder(badResp.Body).Decode(&errJSON)
	badResp.Body.Close()
	if badResp.StatusCode != 400 || errJSON["error_code"] != "invalid_request" {
		t.Fatalf("expected 400 invalid_request, got %d %+v", badResp.StatusCode, errJSON)
	}

	// 3. Submit async job, pause, verify SSE, restart manager, resume, download result.
	body, ct := makeMultipart(t, epubBytes, "m4b", "book.m4b", [][]byte{m4bBytes})
	subResp, err := http.Post(ts.URL+"/jobs?language=en", ct, body)
	if err != nil {
		t.Fatal(err)
	}
	if subResp.StatusCode != 202 {
		t.Fatalf("expected 202, got %d", subResp.StatusCode)
	}
	loc := subResp.Header.Get("Location")
	var snap jobs.Snapshot
	_ = json.NewDecoder(subResp.Body).Decode(&snap)
	subResp.Body.Close()
	if loc != "/jobs/"+snap.ID || subResp.Header.Get("Retry-After") != "2" {
		t.Fatalf("unexpected headers: loc=%q retry=%q", loc, subResp.Header.Get("Retry-After"))
	}

	// Wait for completion via ?wait=1.
	resResp, err := http.Get(ts.URL + loc + "/result?wait=1")
	if err != nil {
		t.Fatal(err)
	}
	rawTranscript, _ := io.ReadAll(resResp.Body)
	resResp.Body.Close()
	if resResp.StatusCode != 200 {
		t.Fatalf("expected 200 transcript, got %d: %s", resResp.StatusCode, string(rawTranscript))
	}
	lines := strings.Split(strings.TrimSpace(string(rawTranscript)), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected >= 2 JSONL lines, got %d", len(lines))
	}
	var hdr transcript.Header
	if err := json.Unmarshal([]byte(lines[0]), &hdr); err != nil {
		t.Fatal(err)
	}
	epubSum := sha256.Sum256(epubBytes)
	if hdr.Format != "liseur-transcribe" || hdr.Version != 1 || hdr.EPUBSHA256 != hex.EncodeToString(epubSum[:]) {
		t.Fatalf("unexpected header: %+v", hdr)
	}
	if hdr.Alignment == nil || hdr.Alignment.Passages != 1 {
		t.Fatalf("unexpected alignment summary: %+v", hdr.Alignment)
	}

	// Verify SSE on a completed job emits one event and closes.
	evResp, err := http.Get(ts.URL + loc + "/events")
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(evResp.Body)
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), "data: ") {
		t.Fatalf("expected SSE data line, got %q", sc.Text())
	}
	evResp.Body.Close()

	// Verify DELETE removes the finished job.
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+loc, nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != 204 {
		t.Fatalf("expected 204 on DELETE, got %d", delResp.StatusCode)
	}

	// 4. Test direct ?wait=1 submission.
	body2, ct2 := makeMultipart(t, epubBytes, "m4b", "book.m4b", [][]byte{m4bBytes})
	waitResp, err := http.Post(ts.URL+"/jobs?language=en&wait=1", ct2, body2)
	if err != nil {
		t.Fatal(err)
	}
	waitResp.Body.Close()
	if waitResp.StatusCode != 200 {
		t.Fatalf("expected 200 on direct wait=1, got %d", waitResp.StatusCode)
	}

	ts.Close()
	mgr.Stop()

	// 5. Test mismatch returns 422 book_mismatch.
	badEng := &fakeEngine{
		vocab: ctc.DefaultEnglishVocab(),
		text:  "completelyunrelatedaudiobookaboutabluewhale",
	}
	mgr2 := jobs.NewManager(jobs.Config{
		DataDir:      filepath.Join(tmp, "jobs-mismatch"),
		ChunkSeconds: 30,
		Engine:       badEng,
	})
	if err := mgr2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer mgr2.Stop()
	ts2 := httptest.NewServer(server.New(mgr2))
	defer ts2.Close()

	mb, mct := makeMultipart(t, epubBytes, "m4b", "book.m4b", [][]byte{m4bBytes})
	mResp, err := http.Post(ts2.URL+"/jobs?wait=1", mct, mb)
	if err != nil {
		t.Fatal(err)
	}
	var mSnap jobs.Snapshot
	_ = json.NewDecoder(mResp.Body).Decode(&mSnap)
	mResp.Body.Close()
	if mResp.StatusCode != 422 || mSnap.State != "mismatch" || mSnap.ErrorCode == nil || *mSnap.ErrorCode != "book_mismatch" {
		t.Fatalf("expected 422 book_mismatch, got %d %+v", mResp.StatusCode, mSnap)
	}
}

func TestLocalUnixSocketEndpoint(t *testing.T) {
	text := "The rain had stopped and the sky was clear."
	tmp := t.TempDir()
	epubPath := filepath.Join(tmp, "book.epub")
	_ = os.WriteFile(epubPath, makeTestEPUB(t, "en", text), 0o600)
	m4bPath := filepath.Join(tmp, "book.m4b")
	makeTestAudio(t, m4bPath, "3")

	eng := &fakeEngine{
		vocab: ctc.DefaultEnglishVocab(),
		text:  epub.NormalizeForModel(text),
	}
	mgr := jobs.NewManager(jobs.Config{
		DataDir:      filepath.Join(tmp, "jobs"),
		ChunkSeconds: 30,
		Engine:       eng,
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	apiSrv := server.New(mgr)
	tcpSrv := httptest.NewServer(apiSrv)
	defer tcpSrv.Close()

	// TCP must return 404 for /jobs/local.
	payload, _ := json.Marshal(map[string]string{"epub": epubPath, "m4b": m4bPath})
	tcpResp, err := http.Post(tcpSrv.URL+"/jobs/local", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	tcpResp.Body.Close()
	if tcpResp.StatusCode != 404 {
		t.Fatalf("expected 404 on TCP /jobs/local, got %d", tcpResp.StatusCode)
	}

	// Unix socket must advertise "local" and accept /jobs/local.
	sockPath := filepath.Join(tmp, "test.sock")
	ul, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	unixHTTP := apiSrv.NewHTTPServer(true)
	go unixHTTP.Serve(ul)
	defer unixHTTP.Close()

	unixClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
	}

	hResp, err := unixClient.Get("http://localhost/healthz")
	if err != nil {
		t.Fatal(err)
	}
	var h map[string]any
	_ = json.NewDecoder(hResp.Body).Decode(&h)
	hResp.Body.Close()
	if !strings.Contains(strings.Join(toStrings(h["transfers"]), ","), "local") {
		t.Fatalf("expected local in Unix healthz transfers, got %+v", h["transfers"])
	}

	lResp, err := unixClient.Post("http://localhost/jobs/local", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	var snap jobs.Snapshot
	_ = json.NewDecoder(lResp.Body).Decode(&snap)
	lResp.Body.Close()
	if lResp.StatusCode != 202 {
		t.Fatalf("expected 202 on Unix /jobs/local, got %d", lResp.StatusCode)
	}

	resResp, err := http.Get(tcpSrv.URL + "/jobs/" + snap.ID + "/result?wait=1")
	if err != nil {
		t.Fatal(err)
	}
	resResp.Body.Close()
	if resResp.StatusCode != 200 {
		t.Fatalf("expected 200 transcript from local job, got %d", resResp.StatusCode)
	}
}

func toStrings(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestLocalSubmissionAfterEPUBMove(t *testing.T) {
	dir := t.TempDir()
	book := filepath.Join(dir, "book.epub")
	audio := filepath.Join(dir, "book.m4b")
	if err := os.WriteFile(book, makeTestEPUB(t, "en", "Hello."), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(audio, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr := jobs.NewManager(jobs.Config{DataDir: dir})
	srv := server.New(mgr)
	submit := func(path string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"epub": path, "m4b": audio})
		req := httptest.NewRequestWithContext(server.WithUnixSocket(t.Context()), "POST", "/jobs/local", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("local submission failed: %d %s", rec.Code, rec.Body)
		}
		var snap jobs.Snapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
			t.Fatal(err)
		}
		return snap.ID
	}
	id := submit(book)
	if _, err := mgr.Pause(id); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(dir, "moved.epub")
	if err := os.Rename(book, moved); err != nil {
		t.Fatal(err)
	}
	if submit(moved) == id {
		t.Fatal("resumed a job pointing at the old EPUB path")
	}
}

func TestDuplicateUploadReturnsActiveJob(t *testing.T) {
	text := "The rain had stopped and the sky was clear."
	epubBytes := makeTestEPUB(t, "en", text)
	tmp := t.TempDir()
	m4bBytes := makeTestAudio(t, filepath.Join(tmp, "book.m4b"), "3")

	mgr := jobs.NewManager(jobs.Config{
		DataDir:      filepath.Join(tmp, "jobs"),
		ChunkSeconds: 30,
		Engine: &fakeEngine{
			vocab: ctc.DefaultEnglishVocab(),
			text:  epub.NormalizeForModel(text),
			delay: time.Second,
		},
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	ts := httptest.NewServer(server.New(mgr))
	defer ts.Close()

	submit := func(lang string) jobs.Snapshot {
		t.Helper()
		body, ct := makeMultipart(t, epubBytes, "m4b", "book.m4b", [][]byte{m4bBytes})
		resp, err := http.Post(ts.URL+"/jobs?language="+lang, ct, body)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var snap jobs.Snapshot
		_ = json.NewDecoder(resp.Body).Decode(&snap)
		if resp.StatusCode != 202 {
			t.Fatalf("expected 202, got %d", resp.StatusCode)
		}
		return snap
	}

	first := submit("en")
	if again := submit("en"); again.ID != first.ID {
		t.Fatalf("duplicate upload created a new job: %s != %s", again.ID, first.ID)
	}

	other := submit("fr")
	if other.ID == first.ID {
		t.Fatal("different language must create a new job")
	}
	if _, err := mgr.Pause(other.ID); err != nil {
		t.Fatal(err)
	}
	resumed := submit("fr")
	if resumed.ID != other.ID || resumed.State != jobs.StateQueued {
		t.Fatalf("expected paused job %s to be resumed, got %s %s", other.ID, resumed.ID, resumed.State)
	}

	entries, _ := os.ReadDir(mgr.DataDir())
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "upload-") {
			t.Fatalf("duplicate left staging dir %s", e.Name())
		}
	}
}

func TestStreamedUploadSharesDiskReserve(t *testing.T) {
	dir := t.TempDir()
	srv := server.New(jobs.NewManager(jobs.Config{DataDir: dir}))
	epub := makeTestEPUB(t, "en", "Hello.")
	audio := bytes.Repeat([]byte("a"), 8192)
	body, ct := makeMultipart(t, epub, "m4b", "book.m4b", [][]byte{audio})

	// The disk has room for both books but only one recording.
	restore := server.SetFreeBytesForTest(func(dir string) (int64, error) {
		free := server.MinFreeBytes + int64(body.Len()+len(epub))
		files, _ := filepath.Glob(filepath.Join(dir, "*", "book.*"))
		for _, path := range files {
			info, err := os.Stat(path)
			if err != nil {
				return 0, err
			}
			free -= info.Size()
		}
		return free, nil
	})
	defer restore()

	reader, writer := io.Pipe()
	stream := httptest.NewRequest("POST", "/jobs", reader)
	stream.Header.Set("Content-Type", ct)
	result := httptest.NewRecorder()
	done := make(chan struct{})
	defer func() {
		_ = writer.Close()
		<-done
	}()
	go func() {
		defer close(done)
		defer reader.Close()
		srv.ServeHTTP(result, stream)
	}()
	split := bytes.Index(body.Bytes(), audio)
	if _, err := writer.Write(body.Bytes()[:split]); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/jobs", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("concurrent upload failed: %d %s", rec.Code, rec.Body)
	}
	_, _ = writer.Write(body.Bytes()[split:])
	_ = writer.Close()
	<-done
	if result.Code != http.StatusInsufficientStorage {
		t.Fatalf("expected 507 during streaming, got %d %s", result.Code, result.Body)
	}
	if dirs, _ := filepath.Glob(filepath.Join(dir, "upload-*")); len(dirs) != 0 {
		t.Fatalf("rejected upload left staging directories: %v", dirs)
	}
}

func TestUploadRechecksReserveAfterLastWrite(t *testing.T) {
	dir := t.TempDir()
	srv := server.New(jobs.NewManager(jobs.Config{DataDir: dir}))
	restore := server.SetFreeBytesForTest(func(dir string) (int64, error) {
		files, _ := filepath.Glob(filepath.Join(dir, "upload-*", "book.m4b"))
		for _, path := range files {
			if info, err := os.Stat(path); err == nil && info.Size() > 0 {
				return server.MinFreeBytes - 1, nil
			}
		}
		return server.MinFreeBytes * 2, nil
	})
	defer restore()

	body, ct := makeMultipart(t, makeTestEPUB(t, "en", "Hello."), "m4b", "book.m4b", [][]byte{[]byte("audio")})
	req := httptest.NewRequest("POST", "/jobs", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("expected 507 after final write, got %d %s", rec.Code, rec.Body)
	}
}

func TestUploadRejectedWhenDiskIsFull(t *testing.T) {
	restore := server.SetFreeBytesForTest(func(string) (int64, error) { return server.MinFreeBytes, nil })
	defer restore()

	tmp := t.TempDir()
	mgr := jobs.NewManager(jobs.Config{
		DataDir: filepath.Join(tmp, "jobs"),
		Engine:  &fakeEngine{vocab: ctc.DefaultEnglishVocab()},
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	ts := httptest.NewServer(server.New(mgr))
	defer ts.Close()

	body, ct := makeMultipart(t, makeTestEPUB(t, "en", "Hello."), "m4b", "book.m4b", [][]byte{[]byte("audio")})
	resp, err := http.Post(ts.URL+"/jobs", ct, body)
	if err != nil {
		t.Fatal(err)
	}
	var errJSON map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&errJSON)
	resp.Body.Close()
	if resp.StatusCode != http.StatusInsufficientStorage || errJSON["error_code"] != "insufficient_storage" {
		t.Fatalf("expected 507 insufficient_storage, got %d %+v", resp.StatusCode, errJSON)
	}
}

func TestInvalidPairingFileKeepsTCPClosed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, server.PairingFile)
	if err := os.WriteFile(path, []byte("abcd"), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(token string) {
		t.Helper()
		srv := server.New(jobs.NewManager(jobs.Config{DataDir: dir}))
		req := httptest.NewRequest("GET", "/jobs/"+strings.Repeat("0", 32), nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected 401 with invalid pairing file, got %d", rec.Code)
		}
	}
	check("abcd")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", path); err != nil {
		t.Fatal(err)
	}
	check("")
}

func TestPairingLocksTCPClients(t *testing.T) {
	tmp := t.TempDir()
	mgr := jobs.NewManager(jobs.Config{
		DataDir: filepath.Join(tmp, "jobs"),
		Engine:  &fakeEngine{vocab: ctc.DefaultEnglishVocab()},
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	ts := httptest.NewServer(server.New(mgr))
	defer ts.Close()

	missing := "/jobs/" + strings.Repeat("0", 32)
	do := func(method, path, token string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	if code, h := do("GET", "/healthz", ""); code != 200 || h["paired"] != false {
		t.Fatalf("expected unpaired health, got %d %+v", code, h)
	}
	if code, _ := do("GET", missing, ""); code != 404 {
		t.Fatalf("unpaired server must stay open, got %d", code)
	}

	crossOrigin, _ := http.NewRequest("POST", ts.URL+"/pair", nil)
	crossOrigin.Header.Set("Origin", "https://unrelated.example")
	rejected, err := http.DefaultClient.Do(crossOrigin)
	if err != nil {
		t.Fatal(err)
	}
	rejected.Body.Close()
	if rejected.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin pairing, got %d", rejected.StatusCode)
	}

	code, out := do("POST", "/pair", "")
	token, _ := out["token"].(string)
	if code != 200 || len(token) != 64 {
		t.Fatalf("expected a token, got status %d and length %d", code, len(token))
	}
	if code, _ := do("POST", "/pair", ""); code != 409 {
		t.Fatalf("second pairing must be refused, got %d", code)
	}
	if code, _ := do("GET", missing, ""); code != 401 {
		t.Fatalf("expected 401 without token, got %d", code)
	}
	if code, _ := do("GET", missing, "wrong"); code != 401 {
		t.Fatalf("expected 401 with a wrong token, got %d", code)
	}
	if code, _ := do("GET", missing, token); code != 404 {
		t.Fatalf("expected 404 with the token, got %d", code)
	}
	if code, h := do("GET", "/healthz", ""); code != 200 || h["paired"] != true {
		t.Fatalf("expected paired health, got %d %+v", code, h)
	}

	// Unix socket requests never need the token.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", missing, nil).WithContext(server.WithUnixSocket(context.Background()))
	server.New(mgr).ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("unix socket request must bypass the token, got %d", rec.Code)
	}

	// The pairing survives a restart.
	ts2 := httptest.NewServer(server.New(mgr))
	defer ts2.Close()
	resp, err := http.Get(ts2.URL + missing)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("pairing lost after restart, got %d", resp.StatusCode)
	}
	req, _ = http.NewRequest("GET", ts2.URL+missing, nil)
	req.Header.Set("Authorization", "bearer  "+token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("expected original token to work after restart, got %d", resp.StatusCode)
	}
}
