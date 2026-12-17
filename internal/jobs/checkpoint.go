package jobs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/chmouel/liseur-transcribe/internal/ctc"
)

const AlgorithmVersion = 2

// CheckpointKey identifies all inputs and model/algorithm settings that must match
// before reusing on-disk emission chunks.
type CheckpointKey struct {
	ModelID          string `json:"model_id"`
	ModelSHA256      string `json:"model_sha256"`
	EPUBSHA256       string `json:"epub_sha256"`
	AudioSHA256      string `json:"audio_sha256"`
	SampleRate       int    `json:"sample_rate"`
	StrideSamples    int    `json:"stride_samples"`
	ChunkSeconds     int    `json:"chunk_seconds"`
	AlgorithmVersion int    `json:"algorithm_version"`
}

// ChunkMeta records one completed emission chunk on disk.
type ChunkMeta struct {
	Index   int              `json:"index"`
	StartMS int64            `json:"start_ms"`
	EndMS   int64            `json:"end_ms"`
	File    string           `json:"file"`
	Words   []ctc.GreedyWord `json:"words"`
}

// CheckpointManifest is persisted atomically in <job-dir>/emissions/manifest.json.
type CheckpointManifest struct {
	Key    CheckpointKey `json:"key"`
	Chunks []ChunkMeta   `json:"chunks"`
}

// LoadCheckpoint loads and validates an existing checkpoint manifest.
// Returns (nil, nil) if no checkpoint exists or if the checkpoint is incompatible/corrupt.
func LoadCheckpoint(emDir string, want CheckpointKey) (*CheckpointManifest, error) {
	manifestPath := filepath.Join(emDir, "manifest.json")
	raw, err := os.ReadFile(manifestPath)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m CheckpointManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, nil
	}
	if m.Key != want {
		return nil, nil
	}
	// Verify every recorded chunk file exists and forms a contiguous timeline from 0.
	var cursor int64
	valid := m.Chunks[:0]
	for _, ch := range m.Chunks {
		if ch.StartMS != cursor || ch.EndMS <= cursor {
			break
		}
		if _, err := os.Stat(filepath.Join(emDir, ch.File)); err != nil {
			break
		}
		valid = append(valid, ch)
		cursor = ch.EndMS
	}
	m.Chunks = valid
	return &m, nil
}

// SaveCheckpoint writes manifest.json atomically.
func SaveCheckpoint(emDir string, m *CheckpointManifest) error {
	if err := os.MkdirAll(emDir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := filepath.Join(emDir, "manifest.json.tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, filepath.Join(emDir, "manifest.json"))
}

// ChunkFilename returns the deterministic on-disk name for chunk index idx.
func ChunkFilename(idx int) string {
	return fmt.Sprintf("chunk-%06d.ltem", idx)
}
