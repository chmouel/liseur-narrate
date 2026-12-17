package ctc

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"

	ort "github.com/yalue/onnxruntime_go"
)

const (
	// MMSModelID identifies the production CTC model used by liseur-transcribe v2.
	MMSModelID = "mms-300m-1130-forced-aligner-fp32"
	// MMSSampleRate is the required 16 kHz mono input sample rate.
	MMSSampleRate = 16000
	// MMSStrideSamples is the Wav2Vec2 convolutional feature extractor stride (5*2*2*2*2*2*2 = 320 samples = 20ms).
	MMSStrideSamples = 320
	// MinInputSamples is the minimum Wav2Vec2 convolutional receptive field (400 samples = 25ms).
	MinInputSamples = 400
)

var (
	ortInitMu   sync.Mutex
	ortInitDone bool
)

// InitORT initializes the ONNX Runtime shared library once per process.
func InitORT(libPath string) error {
	ortInitMu.Lock()
	defer ortInitMu.Unlock()
	if ortInitDone {
		return nil
	}
	if libPath == "" {
		libPath = discoverORTLib()
	}
	if libPath != "" {
		ort.SetSharedLibraryPath(libPath)
	}
	if err := ort.InitializeEnvironment(); err != nil {
		return fmt.Errorf("initialize onnxruntime (lib=%q): %w", libPath, err)
	}
	ortInitDone = true
	return nil
}

func discoverORTLib() string {
	if p := os.Getenv("LISEUR_ORT_LIB"); p != "" {
		return p
	}
	if p := os.Getenv("ONNXRUNTIME_SHARED_LIBRARY_PATH"); p != "" {
		return p
	}
	var candidates []string
	if home, err := os.UserHomeDir(); err == nil {
		cache := os.Getenv("XDG_CACHE_HOME")
		if cache == "" {
			cache = filepath.Join(home, ".cache")
		}
		candidates = append(candidates,
			filepath.Join(cache, "liseur-transcribe", "ort", "libonnxruntime.so"),
		)
	}
	candidates = append(candidates,
		"/usr/local/lib/libonnxruntime.so",
		"/usr/lib/libonnxruntime.so",
		"/usr/lib/x86_64-linux-gnu/libonnxruntime.so",
		"/usr/lib/aarch64-linux-gnu/libonnxruntime.so",
	)
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return ""
}

// ModelInfo describes the verified ONNX model tensor signature and identity.
type ModelInfo struct {
	ID            string
	Path          string
	SHA256        string
	InputNames    []string
	OutputNames   []string
	SampleRate    int
	StrideSamples int
	VocabSize     int
}

// Emitter runs CTC acoustic emission inference through a reusable ONNX Runtime session.
type Emitter struct {
	mu      sync.Mutex
	session *ort.DynamicAdvancedSession
	vocab   *Vocab
	info    ModelInfo
	hasMask bool
}

// NewEmitter loads the MMS CTC ONNX model and vocab from modelDir.
// Expected files in modelDir: model.onnx and vocab.json.
func NewEmitter(modelDir, ortLibPath string, threads int) (*Emitter, error) {
	if err := InitORT(ortLibPath); err != nil {
		return nil, err
	}
	modelPath := filepath.Join(modelDir, "model.onnx")
	vocabPath := filepath.Join(modelDir, "vocab.json")
	if _, err := os.Stat(modelPath); err != nil {
		return nil, fmt.Errorf("model file missing at %s: %w", modelPath, err)
	}
	vocab, err := LoadVocab(vocabPath)
	if err != nil {
		return nil, err
	}

	inputs, outputs, err := ort.GetInputOutputInfo(modelPath)
	if err != nil {
		return nil, fmt.Errorf("inspect model I/O: %w", err)
	}
	if len(inputs) == 0 || len(outputs) == 0 {
		return nil, fmt.Errorf("unexpected model I/O count: %d inputs, %d outputs", len(inputs), len(outputs))
	}

	inputNames := make([]string, len(inputs))
	hasMask := false
	for i, in := range inputs {
		inputNames[i] = in.Name
		if in.Name == "attention_mask" {
			hasMask = true
		}
	}
	outputNames := []string{outputs[0].Name}

	opts, err := ort.NewSessionOptions()
	if err != nil {
		return nil, fmt.Errorf("create session options: %w", err)
	}
	defer opts.Destroy()
	if threads < 1 {
		threads = 1
	}
	if err := opts.SetIntraOpNumThreads(threads); err != nil {
		return nil, err
	}
	if err := opts.SetInterOpNumThreads(1); err != nil {
		return nil, err
	}
	if err := opts.SetGraphOptimizationLevel(ort.GraphOptimizationLevelEnableAll); err != nil {
		return nil, err
	}

	sess, err := ort.NewDynamicAdvancedSession(modelPath, inputNames, outputNames, opts)
	if err != nil {
		return nil, fmt.Errorf("create onnx session: %w", err)
	}

	hash, err := fileSHA256(modelPath)
	if err != nil {
		sess.Destroy()
		return nil, err
	}

	return &Emitter{
		session: sess,
		vocab:   vocab,
		hasMask: hasMask,
		info: ModelInfo{
			ID:            MMSModelID,
			Path:          modelPath,
			SHA256:        hash,
			InputNames:    inputNames,
			OutputNames:   outputNames,
			SampleRate:    MMSSampleRate,
			StrideSamples: MMSStrideSamples,
			VocabSize:     vocab.Size(),
		},
	}, nil
}

// Close releases the underlying ONNX Runtime session.
func (e *Emitter) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.session != nil {
		err := e.session.Destroy()
		e.session = nil
		return err
	}
	return nil
}

// Info returns verified metadata about the loaded ONNX model.
func (e *Emitter) Info() ModelInfo {
	return e.info
}

// Vocab returns the loaded CTC vocabulary.
func (e *Emitter) Vocab() *Vocab {
	return e.vocab
}

// NormalizePCM16 converts signed 16-bit little-endian mono PCM bytes to
// Wav2Vec2 zero-mean unit-variance float32 samples.
func NormalizePCM16(pcm []byte) []float32 {
	n := len(pcm) / 2
	if n == 0 {
		return nil
	}
	out := make([]float32, n)
	var sum float64
	for i := 0; i < n; i++ {
		s := int16(uint16(pcm[i*2]) | uint16(pcm[i*2+1])<<8)
		v := float64(s) / 32768.0
		out[i] = float32(v)
		sum += v
	}
	mean := sum / float64(n)
	var varSum float64
	for i := 0; i < n; i++ {
		d := float64(out[i]) - mean
		varSum += d * d
	}
	std := math.Sqrt(varSum/float64(n) + 1e-7)
	for i := 0; i < n; i++ {
		out[i] = float32((float64(out[i]) - mean) / std)
	}
	return out
}

// EmitPCM16 runs CTC inference on a single PCM16 mono 16kHz audio slice spanning [startMS, endMS).
func (e *Emitter) EmitPCM16(pcm []byte, startMS, endMS int64) (*Emissions, error) {
	samples := NormalizePCM16(pcm)
	if len(samples) < MinInputSamples {
		padded := make([]float32, MinInputSamples)
		copy(padded, samples)
		samples = padded
	}
	return e.EmitSamples(samples, startMS, endMS)
}

// EmitSamples runs CTC inference on pre-normalized float32 samples spanning [startMS, endMS).
func (e *Emitter) EmitSamples(samples []float32, startMS, endMS int64) (*Emissions, error) {
	if len(samples) < MinInputSamples {
		return nil, fmt.Errorf("input too short: %d samples (min %d)", len(samples), MinInputSamples)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.session == nil {
		return nil, errors.New("emitter session is closed")
	}

	inputTensor, err := ort.NewTensor(ort.NewShape(1, int64(len(samples))), samples)
	if err != nil {
		return nil, fmt.Errorf("create input tensor: %w", err)
	}
	defer inputTensor.Destroy()

	inputs := []ort.Value{inputTensor}
	if e.hasMask {
		mask := make([]int64, len(samples))
		for i := range mask {
			mask[i] = 1
		}
		maskTensor, err := ort.NewTensor(ort.NewShape(1, int64(len(samples))), mask)
		if err != nil {
			return nil, fmt.Errorf("create attention_mask tensor: %w", err)
		}
		defer maskTensor.Destroy()
		inputs = append(inputs, maskTensor)
	}

	outputs := []ort.Value{nil}
	if err := e.session.Run(inputs, outputs); err != nil {
		return nil, fmt.Errorf("run onnx inference: %w", err)
	}
	if outputs[0] == nil {
		return nil, errors.New("onnx inference returned nil output")
	}
	defer outputs[0].Destroy()

	outTensor, ok := outputs[0].(*ort.Tensor[float32])
	if !ok {
		return nil, fmt.Errorf("unexpected output tensor type %T", outputs[0])
	}
	shape := outTensor.GetShape()
	if len(shape) != 3 || shape[0] != 1 {
		return nil, fmt.Errorf("unexpected output tensor shape %v", shape)
	}
	frames := int(shape[1])
	vocabSize := int(shape[2])
	if vocabSize != e.vocab.Size() {
		return nil, fmt.Errorf("output vocab %d != loaded vocab %d", vocabSize, e.vocab.Size())
	}

	raw := outTensor.GetData()
	data := make([]float32, len(raw))
	copy(data, raw)
	LogSoftmaxInPlace(data, frames, vocabSize)

	return &Emissions{
		StartMS:       startMS,
		EndMS:         endMS,
		SampleRate:    e.info.SampleRate,
		StrideSamples: e.info.StrideSamples,
		Frames:        frames,
		Vocab:         vocabSize,
		Data:          data,
	}, nil
}

func fileSHA256(path string) (string, error) {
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
