package server

import (
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/chmouel/liseur-transcribe/internal/jobs"
)

// PairingFile holds the shared secret once a client has paired.
const PairingFile = "pairing-token"

const invalidToken = "<invalid>"

// loadToken returns the stored pairing token, or "" while unpaired.
// Only a missing file leaves TCP access open.
func loadToken(dataDir string) string {
	path := filepath.Join(dataDir, PairingFile)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil || !info.Mode().IsRegular() {
		slog.Error("pairing token file unavailable, refusing TCP clients", "error", err)
		return invalidToken
	}
	raw, err := os.ReadFile(path)
	token := strings.TrimSpace(string(raw))
	if decoded, decodeErr := hex.DecodeString(token); err != nil || decodeErr != nil || len(decoded) != 32 {
		slog.Error("invalid pairing token file, refusing TCP clients", "error", err)
		return invalidToken
	}
	return token
}

func (s *Server) currentToken() string {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	return s.token
}

// handlePair hands the secret to the first client. Later calls are refused.
func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	if err := http.NewCrossOriginProtection().Check(r); err != nil {
		writeError(w, http.StatusForbidden, "invalid_request", "Cross-origin pairing is not allowed")
		return
	}
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	if s.token != "" {
		writeError(w, http.StatusConflict, "already_paired", "This server is already paired with a client")
		return
	}
	token := jobs.NewHexID() + jobs.NewHexID()
	path := filepath.Join(s.mgr.DataDir(), PairingFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "Internal server error")
		return
	}
	_, werr := f.WriteString(token + "\n")
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr != nil || cerr != nil {
		_ = os.Remove(path)
		writeError(w, http.StatusInternalServerError, "internal_error", "Internal server error")
		return
	}
	s.token = token
	slog.Info("paired with a client", "remote", r.RemoteAddr)
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
}

// authorized reports whether r may reach the API. Unix socket requests,
// health, the spec, pairing, and every request before pairing are allowed.
func (s *Server) authorized(r *http.Request) bool {
	if isUnixRequest(r) {
		return true
	}
	switch r.URL.Path {
	case "/healthz", "/openapi.yaml", "/pair":
		return true
	}
	token := s.currentToken()
	if token == "" {
		return true
	}
	scheme, got, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if token == invalidToken || !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(strings.TrimLeft(got, " ")), []byte(token)) == 1
}
