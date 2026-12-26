package server

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chmouel/liseur-narrate/internal/ctc"
	"github.com/chmouel/liseur-narrate/internal/epub"
	"github.com/chmouel/liseur-narrate/internal/generate"
	"github.com/chmouel/liseur-narrate/internal/jobs"
	"github.com/chmouel/liseur-narrate/internal/mediaoverlay"
)

//go:embed openapi.yaml
var openAPISpec []byte

const (
	MaxUploadBytes int64 = 8 * 1024 * 1024 * 1024 // 8 GiB
	MaxTracks            = 1000
	// MinFreeBytes is kept free on the data disk for checkpoints and results.
	MinFreeBytes int64 = 1024 * 1024 * 1024 // 1 GiB
)

type ctxKey int

const unixSocketKey ctxKey = 1

// WithUnixSocket marks a context as originating from the local Unix domain socket.
func WithUnixSocket(ctx context.Context) context.Context {
	return context.WithValue(ctx, unixSocketKey, true)
}

func isUnixRequest(r *http.Request) bool {
	v, _ := r.Context().Value(unixSocketKey).(bool)
	return v
}

// Server implements the Liseur Narrate v1 HTTP API using net/http.
type Server struct {
	mgr *jobs.Manager
	mux *http.ServeMux

	uploadMu sync.Mutex

	tokenMu sync.Mutex
	token   string
}

// New creates a new HTTP API server backed by mgr.
func New(mgr *jobs.Manager) *Server {
	s := &Server{
		mgr:   mgr,
		mux:   http.NewServeMux(),
		token: loadToken(mgr.DataDir()),
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /openapi.yaml", s.handleOpenAPI)
	s.mux.HandleFunc("POST /pair", s.handlePair)
	s.mux.HandleFunc("POST /jobs", s.handleCreateUpload)
	s.mux.HandleFunc("POST /jobs/generate", s.handleGenerate)
	s.mux.HandleFunc("POST /jobs/translate", s.handleTranslate)
	s.mux.HandleFunc("POST /jobs/local", s.handleCreateLocal)
	s.mux.HandleFunc("GET /jobs/{id}", s.handleStatus)
	s.mux.HandleFunc("DELETE /jobs/{id}", s.handleDelete)
	s.mux.HandleFunc("GET /jobs/{id}/events", s.handleEvents)
	s.mux.HandleFunc("POST /jobs/{id}/pause", s.handlePause)
	s.mux.HandleFunc("POST /jobs/{id}/resume", s.handleResume)
	s.mux.HandleFunc("GET /jobs/{id}/result", s.handleResult)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, "unauthorized", "Missing or wrong pairing token")
		return
	}
	s.mux.ServeHTTP(w, r)
}

// NewHTTPServer builds an *http.Server wired to s. Set unix=true for the Unix socket listener.
func (s *Server) NewHTTPServer(unix bool) *http.Server {
	srv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 30 * time.Second,
	}
	if unix {
		srv.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
			return WithUnixSocket(ctx)
		}
	}
	return srv
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ready, busy, queued := s.mgr.Health()
	transfers := []string{"upload", "tracks"}
	if isUnixRequest(r) {
		transfers = append(transfers, "local")
	}
	status := "ok"
	code := http.StatusOK
	if !ready {
		status = "unavailable"
		code = http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{
		"service":           "liseur-narrate",
		"api_version":       1,
		"instance_id":       s.mgr.InstanceID(),
		"transfers":         transfers,
		"status":            status,
		"busy":              busy,
		"queued":            queued,
		"max_upload_bytes":  MaxUploadBytes,
		"retention_seconds": s.mgr.RetentionSeconds(),
		"paired":            s.currentToken() != "",
		"multilingual":      s.mgr.CanGenerate(),
	})
}

func (s *Server) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(openAPISpec)
}

func (s *Server) handleCreateUpload(w http.ResponseWriter, r *http.Request) {
	lang, err := s.parseLanguage(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	s.upload(w, r, lang, nil, nil)
}

func (s *Server) handleGenerate(w http.ResponseWriter, r *http.Request) {
	if !s.mgr.CanGenerate() {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Generation requires OPENAI_API_KEY on the server")
		return
	}
	q := r.URL.Query()
	for _, key := range []string{"preview", "single_voice"} {
		if q.Has(key) && q.Get(key) != "1" && q.Get(key) != "0" {
			writeError(w, http.StatusBadRequest, "invalid_request", key+" must be 0 or 1")
			return
		}
	}
	opts := generate.Options{Language: q.Get("language"), Preview: q.Get("preview") == "1", SingleVoice: q.Get("single_voice") == "1", Narrator: q.Get("narrator")}
	if err := opts.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	s.upload(w, r, nil, &opts, nil)
}

func (s *Server) handleTranslate(w http.ResponseWriter, r *http.Request) {
	if !s.mgr.CanGenerate() {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Translation requires OPENAI_API_KEY on the server")
		return
	}
	q := r.URL.Query()
	for key, values := range q {
		if len(values) != 1 || (key != "language" && key != "quality" && key != "output" && key != "preview" && key != "wait") {
			writeError(w, http.StatusBadRequest, "invalid_request", "Expected one target language and optional quality, output, preview and wait")
			return
		}
		if (key == "preview" || key == "wait") && values[0] != "0" && values[0] != "1" {
			writeError(w, http.StatusBadRequest, "invalid_request", key+" must be 0 or 1")
			return
		}
	}
	tr := generate.TranslationOptions{Output: q.Get("output"), Language: q.Get("language"), Quality: q.Get("quality"), Preview: q.Get("preview") == "1"}
	if err := tr.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	s.upload(w, r, nil, nil, &tr)
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request, lang *string, opts *generate.Options, tr *generate.TranslationOptions) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		writeError(w, http.StatusBadRequest, "invalid_request", "Expected a multipart upload")
		return
	}

	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "Expected a multipart upload")
		return
	}

	if !s.hasFreeSpace(max(r.ContentLength, 0)) {
		writeInsufficientStorage(w)
		return
	}

	id := jobs.NewHexID()
	staging := filepath.Join(s.mgr.DataDir(), "upload-"+id)
	if err := os.MkdirAll(staging, 0o700); err != nil {
		writeStorageError(w, err)
		return
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(staging)
		}
	}()

	var total int64
	seenGlossary := false
	seenEPUB := false
	seenM4B := false
	trackCount := 0
	epubHasher := sha256.New()
	audioHasher := sha256.New()
	buf := make([]byte, 256*1024)

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "Invalid multipart upload")
			return
		}
		field := part.FormName()
		if tr != nil {
			if field == "glossary" && !seenGlossary {
				seenGlossary = true
				raw, err := io.ReadAll(io.LimitReader(part, 65537))
				part.Close()
				if err != nil || len(raw) > 65536 || json.Unmarshal(raw, &tr.Glossary) != nil || tr.Glossary == nil || tr.Validate() != nil {
					writeError(w, http.StatusBadRequest, "invalid_request", "Expected a JSON map of terms to translations up to 64 KiB")
					return
				}
				continue
			}
			if field != "epub" || seenEPUB {
				part.Close()
				writeError(w, http.StatusBadRequest, "invalid_request", "Expected one EPUB and optional glossary")
				return
			}
		}
		if opts != nil && field == "voices" && opts.Voices == nil {
			raw, err := io.ReadAll(io.LimitReader(part, 65537))
			part.Close()
			if err != nil || len(raw) > 65536 || json.Unmarshal(raw, &opts.Voices) != nil || opts.Voices == nil || opts.Validate() != nil {
				writeError(w, http.StatusBadRequest, "invalid_request", "Expected a JSON map of names or IDs to supported voices")
				return
			}
			continue
		}
		if opts != nil && (field != "epub" || seenEPUB) {
			part.Close()
			writeError(w, http.StatusBadRequest, "invalid_request", "Expected one EPUB and optional voices")
			return
		}
		var outName string
		switch field {
		case "epub":
			if seenEPUB {
				_ = part.Close()
				writeError(w, http.StatusBadRequest, "invalid_request", "Expected one EPUB and either M4B or tracks")
				return
			}
			seenEPUB = true
			outName = "book.epub"
		case "m4b":
			if seenM4B || trackCount > 0 {
				_ = part.Close()
				writeError(w, http.StatusBadRequest, "invalid_request", "Expected one EPUB and either M4B or tracks")
				return
			}
			seenM4B = true
			outName = "book.m4b"
		case "tracks":
			if seenM4B {
				_ = part.Close()
				writeError(w, http.StatusBadRequest, "invalid_request", "Expected one EPUB and either M4B or tracks")
				return
			}
			ext := strings.ToLower(filepath.Ext(part.FileName()))
			if !jobs.TrackExtensionAllowed(ext) || trackCount >= MaxTracks {
				_ = part.Close()
				writeError(w, http.StatusBadRequest, "invalid_request", "Invalid track format or count")
				return
			}
			outName = fmt.Sprintf("track-%04d%s", trackCount, ext)
			trackCount++
		default:
			_ = part.Close()
			writeError(w, http.StatusBadRequest, "invalid_request", "Expected one EPUB and either M4B or tracks")
			return
		}

		dst, err := os.OpenFile(filepath.Join(staging, outName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			writeStorageError(w, err)
			return
		}

		if field != "epub" {
			fmt.Fprintf(audioHasher, "%s\x00", outName)
		}
		var partBytes int64
		for {
			n, rerr := part.Read(buf)
			if n > 0 {
				total += int64(n)
				if total > MaxUploadBytes {
					_ = dst.Close()
					_ = part.Close()
					writeError(w, http.StatusRequestEntityTooLarge, "upload_too_large", "Upload exceeds maximum size")
					return
				}
				if werr := s.writeUploadChunk(dst, buf[:n]); werr != nil {
					_ = dst.Close()
					writeStorageError(w, werr)
					return
				}
				if field == "epub" {
					epubHasher.Write(buf[:n])
				} else {
					audioHasher.Write(buf[:n])
				}
				partBytes += int64(n)
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				_ = dst.Close()
				_ = part.Close()
				writeError(w, http.StatusBadRequest, "invalid_request", "Incomplete upload")
				return
			}
		}
		if err := dst.Close(); err != nil {
			writeStorageError(w, err)
			return
		}
		_ = part.Close()

		if partBytes == 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "Empty upload")
			return
		}
	}

	if !seenEPUB || (opts == nil && tr == nil && !seenM4B && trackCount == 0) {
		writeError(w, http.StatusBadRequest, "invalid_request", "Missing recording or EPUB")
		return
	}

	if err := epub.Validate(filepath.Join(staging, "book.epub")); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "Invalid EPUB")
		return
	}

	if !s.hasFreeSpace(0) {
		writeInsufficientStorage(w)
		return
	}
	epubDigest := hex.EncodeToString(epubHasher.Sum(nil))
	var snap jobs.Snapshot
	if tr != nil {
		key := dedupKey(nil, epubDigest, tr)
		// Different Sync readers must be able to cancel and collect their own job.
		if tr.Output == "multilingual" {
			key = ""
		}
		snap, err = s.mgr.EnqueueTranslation(id, staging, epubDigest, key, *tr)
	} else if opts != nil {
		key := dedupKey(nil, epubDigest, opts)
		snap, err = s.mgr.EnqueueGeneration(id, staging, epubDigest, key, *opts)
	} else {
		key := dedupKey(lang, epubDigest, hex.EncodeToString(audioHasher.Sum(nil)))
		snap, err = s.mgr.Enqueue(id, staging, lang, epubDigest, key, nil)
	}
	if err != nil {
		writeStorageError(w, err)
		return
	}
	cleanup = false

	if r.URL.Query().Get("wait") == "1" {
		s.serveResult(w, r, snap.ID, true, "")
		return
	}
	writeJobResponse(w, http.StatusAccepted, snap)
}

func (s *Server) handleCreateLocal(w http.ResponseWriter, r *http.Request) {
	if !isUnixRequest(r) {
		writeError(w, http.StatusNotFound, "not_found", "Not found")
		return
	}
	lang, err := s.parseLanguage(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	var req struct {
		EPUB   string   `json:"epub"`
		M4B    string   `json:"m4b"`
		Tracks []string `json:"tracks"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "Invalid JSON body")
		return
	}
	if req.EPUB == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "Expected an EPUB path")
		return
	}
	hasM4B := req.M4B != ""
	hasTracks := len(req.Tracks) > 0
	if hasM4B == hasTracks || len(req.Tracks) > MaxTracks {
		writeError(w, http.StatusBadRequest, "invalid_request", "Expected either an M4B or 1..1000 tracks")
		return
	}

	if !filepath.IsAbs(req.EPUB) || strings.ToLower(filepath.Ext(req.EPUB)) != ".epub" {
		writeError(w, http.StatusBadRequest, "invalid_request", "Invalid local input path or format")
		return
	}

	recordings := []string{req.M4B}
	if hasTracks {
		recordings = req.Tracks
	}
	for _, p := range recordings {
		if !filepath.IsAbs(p) {
			writeError(w, http.StatusBadRequest, "invalid_request", "Invalid local input path or format")
			return
		}
		ext := strings.ToLower(filepath.Ext(p))
		if hasTracks {
			if !jobs.TrackExtensionAllowed(ext) {
				writeError(w, http.StatusBadRequest, "invalid_request", "Invalid local input path or format")
				return
			}
		} else if ext != ".m4b" {
			writeError(w, http.StatusBadRequest, "invalid_request", "Invalid local input path or format")
			return
		}
	}

	if _, err := jobs.StatFileVersion(req.EPUB); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "http_error", "Local input unavailable")
		return
	}
	epubDigest, err := fileSHA256Hex(req.EPUB)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "http_error", "Local input unavailable")
		return
	}
	versions := make([]jobs.FileVersion, 0, len(recordings))
	for _, p := range recordings {
		v, err := jobs.StatFileVersion(p)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "http_error", "Local input unavailable")
			return
		}
		versions = append(versions, v)
	}
	if err := epub.Validate(req.EPUB); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "Invalid EPUB")
		return
	}

	if !s.hasFreeSpace(0) {
		writeInsufficientStorage(w)
		return
	}

	id := jobs.NewHexID()
	staging := filepath.Join(s.mgr.DataDir(), "upload-"+id)
	if err := os.MkdirAll(staging, 0o700); err != nil {
		writeStorageError(w, err)
		return
	}
	local := &jobs.LocalInputs{
		EPUB:    req.EPUB,
		M4B:     req.M4B,
		Tracks:  req.Tracks,
		Version: versions,
	}
	key := dedupKey(lang, epubDigest, local)
	snap, err := s.mgr.Enqueue(id, staging, lang, epubDigest, key, local)
	if err != nil {
		_ = os.RemoveAll(staging)
		writeStorageError(w, err)
		return
	}
	writeJobResponse(w, http.StatusAccepted, snap)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !jobs.IsValidJobID(id) {
		writeError(w, http.StatusNotFound, "not_found", "Unknown or expired job")
		return
	}
	snap, err := s.mgr.Get(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "Unknown or expired job")
		return
	}
	writeJobResponse(w, http.StatusOK, snap)
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !jobs.IsValidJobID(id) {
		writeError(w, http.StatusNotFound, "not_found", "Unknown or expired job")
		return
	}
	err := s.mgr.Delete(id)
	if errors.Is(err, jobs.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "Unknown or expired job")
		return
	}
	if errors.Is(err, jobs.ErrInvalidState) {
		writeError(w, http.StatusConflict, "invalid_state", "Job is still active")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "Internal server error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !jobs.IsValidJobID(id) {
		writeError(w, http.StatusNotFound, "not_found", "Unknown or expired job")
		return
	}
	snap, err := s.mgr.Pause(id)
	if errors.Is(err, jobs.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "Unknown or expired job")
		return
	}
	if errors.Is(err, jobs.ErrInvalidState) {
		writeError(w, http.StatusConflict, "invalid_state", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "Internal server error")
		return
	}
	writeJobResponse(w, http.StatusAccepted, snap)
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !jobs.IsValidJobID(id) {
		writeError(w, http.StatusNotFound, "not_found", "Unknown or expired job")
		return
	}
	snap, err := s.mgr.Resume(id)
	if errors.Is(err, jobs.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "Unknown or expired job")
		return
	}
	if errors.Is(err, jobs.ErrInvalidState) {
		writeError(w, http.StatusConflict, "invalid_state", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "Internal server error")
		return
	}
	writeJobResponse(w, http.StatusAccepted, snap)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !jobs.IsValidJobID(id) {
		writeError(w, http.StatusNotFound, "not_found", "Unknown or expired job")
		return
	}
	if _, err := s.mgr.Get(id); err != nil {
		writeError(w, http.StatusNotFound, "not_found", "Unknown or expired job")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "internal_error", "Streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	var prevJSON string
	for {
		ch := s.mgr.Changed()
		snap, err := s.mgr.Get(id)
		if err != nil {
			return
		}
		raw, err := json.Marshal(snap)
		if err != nil {
			return
		}
		cur := string(raw)
		if cur != prevJSON {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", cur); err != nil {
				return
			}
			flusher.Flush()
			prevJSON = cur
		}
		if !jobs.IsActive(snap.State) || s.mgr.Stopping() {
			return
		}
		timer := time.NewTimer(15 * time.Second)
		select {
		case <-r.Context().Done():
			timer.Stop()
			return
		case <-ch:
			timer.Stop()
		case <-timer.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleResult(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !jobs.IsValidJobID(id) {
		writeError(w, http.StatusNotFound, "not_found", "Unknown or expired job")
		return
	}
	format, err := parseFormat(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_format", err.Error())
		return
	}
	s.serveResult(w, r, id, r.URL.Query().Get("wait") == "1", format)
}

func (s *Server) serveResult(w http.ResponseWriter, r *http.Request, id string, wait bool, format string) {
	for {
		ch := s.mgr.Changed()
		snap, err := s.mgr.Get(id)
		if err != nil {
			writeError(w, http.StatusNotFound, "not_found", "Unknown or expired job")
			return
		}
		if format != "" && format != snap.ResultType && !(format == "epub" && snap.Kind == jobs.KindAlign) {
			writeError(w, http.StatusBadRequest, "invalid_format", "Format unavailable for this job kind")
			return
		}
		if !wait || !jobs.IsActive(snap.State) || s.mgr.Stopping() {
			switch snap.State {
			case jobs.StateDone:
				if format == "epub" && snap.Kind == jobs.KindAlign {
					s.serveNarrated(w, r, snap.ID)
					return
				}
				if snap.Kind == jobs.KindTranslate {
					w.Header().Set("Content-Type", "application/epub+zip")
					w.Header().Set("Content-Disposition", `attachment; filename="translated.epub"`)
				} else if snap.Kind == jobs.KindGenerate {
					w.Header().Set("Content-Type", "audio/mp4")
					w.Header().Set("Content-Disposition", `attachment; filename="book.m4b"`)
				} else {
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Header().Set("Content-Disposition", `attachment; filename="book.narrate"`)
				}
				w.Header().Set("Location", "/jobs/"+snap.ID)
				w.Header().Set("Cache-Control", "no-store")
				http.ServeFile(w, r, s.mgr.ResultPath(snap.ID, snap.Kind))
			case jobs.StateMismatch:
				writeJobResponse(w, http.StatusUnprocessableEntity, snap)
			default:
				writeJobResponse(w, http.StatusConflict, snap)
			}
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-ch:
		}
	}
}

// serveNarrated builds or reuses a job's narrated EPUB and sends it.
func (s *Server) serveNarrated(w http.ResponseWriter, r *http.Request, id string) {
	res, err := s.mgr.Export(r.Context(), id, jobs.ExportOptions{AllowLocal: isUnixRequest(r), HasSpace: s.hasFreeSpace})
	switch {
	case err == nil:
	case r.Context().Err() != nil:
		return
	case errors.Is(err, jobs.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "Unknown or expired job")
		return
	case errors.Is(err, jobs.ErrLocalExport):
		writeError(w, http.StatusForbidden, "local_export", "Local-file jobs can only be exported over the Unix socket")
		return
	case errors.Is(err, mediaoverlay.ErrInputsChanged), errors.Is(err, fs.ErrNotExist):
		writeError(w, http.StatusConflict, "inputs_changed", "The EPUB or recording no longer matches this job")
		return
	case errors.Is(err, mediaoverlay.ErrUnsupported):
		writeError(w, http.StatusUnprocessableEntity, "unsupported_epub", err.Error())
		return
	case errors.Is(err, jobs.ErrNoSpace), errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		writeInsufficientStorage(w)
		return
	case errors.Is(err, jobs.ErrStopping):
		writeError(w, http.StatusServiceUnavailable, "unavailable", "The server is stopping")
		return
	default:
		writeError(w, http.StatusInternalServerError, "export_failed", "Narrated EPUB export failed")
		return
	}
	coverage := 0.0
	if res.Words > 0 {
		coverage = float64(res.WordPars) / float64(res.Words)
	}
	h := w.Header()
	h.Set("X-Overlay-Word-Coverage", strconv.FormatFloat(coverage, 'f', 4, 64))
	h.Set("X-Overlay-Passage-Fallbacks", strconv.Itoa(res.PassageFallbacks))
	h.Set("X-Overlay-Unaligned-Ms", strconv.FormatInt(res.UnalignedMS, 10))
	h.Set("X-Overlay-Cues", strconv.Itoa(res.Cues))
	if len(res.Warnings) > 0 {
		h.Set("X-Overlay-Warnings", strings.Join(res.Warnings, "; "))
	}
	h.Set("Content-Type", "application/epub+zip")
	h.Set("Content-Disposition", `attachment; filename="book-narrated.epub"`)
	h.Set("Location", "/jobs/"+id)
	h.Set("Cache-Control", "no-store")
	http.ServeFile(w, r, s.mgr.NarratedPath(id))
}

// parseFormat validates the optional format query parameter.
func parseFormat(r *http.Request) (string, error) {
	format := r.URL.Query().Get("format")
	if format != "" && format != "narrate" && format != "epub" && format != "m4b" {
		return "", errors.New("format must be narrate, epub or m4b")
	}
	return format, nil
}

// dedupKey identifies a submission by language, EPUB digest, and input files.
func dedupKey(lang *string, epubSHA256 string, inputs any) string {
	l := ""
	if lang != nil {
		l = *lang
	}
	data, _ := json.Marshal(inputs)
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s", l, epubSHA256, data))
	return hex.EncodeToString(sum[:])
}

func (s *Server) parseLanguage(r *http.Request) (*string, error) {
	if !r.URL.Query().Has("language") {
		// Leave nil so the pipeline applies precedence: request -> EPUB metadata -> server default.
		return nil, nil
	}
	raw := strings.TrimSpace(r.URL.Query().Get("language"))
	if raw == "" {
		return nil, nil
	}
	norm := ctc.NormalizeLanguage(raw)
	if !jobs.ValidateLanguage(norm) {
		return nil, errors.New("Invalid language code")
	}
	return &norm, nil
}

func writeJobResponse(w http.ResponseWriter, status int, snap jobs.Snapshot) {
	w.Header().Set("Location", "/jobs/"+snap.ID)
	if jobs.IsActive(snap.State) {
		w.Header().Set("Retry-After", "2")
	}
	writeJSON(w, status, snap)
}

// freeBytes reports the space available to unprivileged users under dir.
var freeBytes = func(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// hasFreeSpace reports whether the data disk can take need more bytes and
// still keep MinFreeBytes free. An unknown free size never blocks a job.
func (s *Server) hasFreeSpace(need int64) bool {
	free, err := freeBytes(s.mgr.DataDir())
	return err != nil || (free >= MinFreeBytes && free-MinFreeBytes >= need)
}

func (s *Server) writeUploadChunk(dst *os.File, data []byte) error {
	// Another upload must see this write before checking its own space.
	s.uploadMu.Lock()
	defer s.uploadMu.Unlock()
	if !s.hasFreeSpace(int64(len(data))) {
		return syscall.ENOSPC
	}
	_, err := dst.Write(data)
	return err
}

func writeStorageError(w http.ResponseWriter, err error) {
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		writeInsufficientStorage(w)
		return
	}
	writeError(w, http.StatusInternalServerError, "internal_error", "Internal server error")
}

func writeInsufficientStorage(w http.ResponseWriter) {
	writeError(w, http.StatusInsufficientStorage, "insufficient_storage", "Not enough free disk space on the server")
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{
		"error_code": code,
		"error":      msg,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fileSHA256Hex(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
