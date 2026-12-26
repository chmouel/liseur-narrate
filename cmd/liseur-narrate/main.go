package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/chmouel/liseur-narrate/internal/ctc"
	"github.com/chmouel/liseur-narrate/internal/generate"
	"github.com/chmouel/liseur-narrate/internal/jobs"
	"github.com/chmouel/liseur-narrate/internal/server"
)

type modelProvider struct {
	mgr *ctc.ModelManager
}

func (p modelProvider) Acquire(ctx context.Context, lang string) (jobs.EmissionEngine, error) {
	return p.mgr.Acquire(ctx, lang)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve":
		if err := runServe(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "liseur-narrate: %v\n", err)
			os.Exit(1)
		}
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, "Usage: liseur-narrate serve [flags]\n")
}

func defaultSocketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "liseur-narrate.sock")
	}
	return filepath.Join(xdgDataHome(), "liseur-narrate.sock")
}

func xdgDataHome() string {
	if dir := os.Getenv("XDG_DATA_HOME"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return filepath.Join(home, ".local", "share")
}

func xdgCacheHome() string {
	if dir := os.Getenv("XDG_CACHE_HOME"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return filepath.Join(home, ".cache")
}

func envAllowDownload() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv("LISEUR_ALLOW_DOWNLOAD")))
	switch v {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)

	defaultThreads := max(1, runtime.NumCPU()/2)

	bind := fs.String("bind", "127.0.0.1", "TCP address to bind")
	port := fs.Int("port", 8765, "TCP port")
	socketPath := fs.String("socket", defaultSocketPath(), "Unix socket path for /jobs/local (empty disables)")
	dataDir := fs.String("data-dir", filepath.Join(xdgDataHome(), "liseur-narrate", "jobs"), "Persistent job and checkpoint directory")
	cacheDir := fs.String("cache-dir", filepath.Join(xdgCacheHome(), "liseur-narrate"), "Persistent QuartzNet model cache directory")
	modelDir := fs.String("model-dir", os.Getenv("LISEUR_MODEL_DIR"), "Override with a single pre-mounted model directory")
	ortLib := fs.String("ort-lib", os.Getenv("LISEUR_ORT_LIB"), "Path to libonnxruntime.so")
	threads := fs.Int("threads", defaultThreads, "ONNX Runtime intra-op CPU threads")
	chunkSeconds := fs.Int("chunk-seconds", 30, "Maximum audio chunk length (10..300)")
	cpuLimit := fs.Int("cpu-limit", 90, "Pause chunk scheduling above system CPU busy percent (0 disables)")
	retention := fs.Duration("retention", 24*time.Hour, "Retention duration for finished, failed, and mismatched jobs (paused jobs never expire)")
	language := fs.String("language", "", "Default fallback language code (e.g. fr, en, it, es)")
	allowDownload := fs.Bool("allow-download", envAllowDownload(), "Download missing language models on demand")
	textModel := fs.String("text-model", "gpt-6-luna", "OpenAI translation and character analysis model")
	audioModel := fs.String("audio-model", "gpt-audio-1.5", "OpenAI Chat Completions audio model")
	instruction := fs.String("narration-instruction", "", "Additional audiobook delivery instruction")
	verbose := fs.Bool("verbose", false, "Log stage transitions, per-chunk progress/speed, and alignment summary")
	fs.BoolVar(verbose, "v", false, "Shorthand for --verbose")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if *port < 0 || *port > 65535 {
		return fmt.Errorf("invalid --port %d", *port)
	}
	if *chunkSeconds < 10 || *chunkSeconds > 300 {
		return fmt.Errorf("--chunk-seconds must be between 10 and 300")
	}
	if *threads < 1 {
		*threads = 1
	}

	var defaultLang *string
	if trimmed := strings.TrimSpace(*language); trimmed != "" {
		if !jobs.ValidateLanguage(trimmed) {
			return fmt.Errorf("invalid --language %q", trimmed)
		}
		defaultLang = &trimmed
	}

	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	models := &ctc.ModelManager{
		CacheDir:      *cacheDir,
		ModelDir:      strings.TrimSpace(*modelDir),
		ORTLibPath:    strings.TrimSpace(*ortLib),
		Threads:       *threads,
		AllowDownload: *allowDownload,
	}
	defer func() { _ = models.Close() }()

	mgr := jobs.NewManager(jobs.Config{
		DataDir:      *dataDir,
		Language:     defaultLang,
		ChunkSeconds: *chunkSeconds,
		CPULimit:     *cpuLimit,
		Retention:    *retention,
		Provider:     modelProvider{mgr: models},
		OpenAI: generate.Client{
			APIKey:      strings.TrimSpace(os.Getenv("OPENAI_API_KEY")),
			TextModel:   *textModel,
			AudioModel:  *audioModel,
			Instruction: *instruction,
		},
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("start job manager: %w", err)
	}
	defer mgr.Stop()

	srv := server.New(mgr)

	tcpAddr := net.JoinHostPort(*bind, strconv.Itoa(*port))
	tcpLn, err := net.Listen("tcp", tcpAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", tcpAddr, err)
	}
	tcpSrv := srv.NewHTTPServer(false)

	var unixLn net.Listener
	var unixSrv *http.Server
	if sock := strings.TrimSpace(*socketPath); sock != "" {
		if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
			_ = tcpLn.Close()
			return fmt.Errorf("create socket dir: %w", err)
		}
		_ = os.Remove(sock)
		unixLn, err = net.Listen("unix", sock)
		if err != nil {
			_ = tcpLn.Close()
			return fmt.Errorf("listen unix %s: %w", sock, err)
		}
		if err := os.Chmod(sock, 0o660); err != nil {
			_ = unixLn.Close()
			_ = tcpLn.Close()
			return fmt.Errorf("chmod unix socket %s: %w", sock, err)
		}
		defer os.Remove(sock)
		unixSrv = srv.NewHTTPServer(true)
	}

	errCh := make(chan error, 2)
	go func() {
		slog.Info("listening", "addr", tcpLn.Addr().String(), "threads", *threads, "cache_dir", *cacheDir, "allow_download", *allowDownload)
		if err := tcpSrv.Serve(tcpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("tcp server: %w", err)
		}
	}()
	if unixSrv != nil {
		go func() {
			slog.Info("listening on unix socket", "path", *socketPath)
			if err := unixSrv.Serve(unixLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("unix server: %w", err)
			}
		}()
	}

	var serveErr error
	select {
	case <-ctx.Done():
		slog.Info("shutting down")
	case serveErr = <-errCh:
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = tcpSrv.Shutdown(shutCtx)
	if unixSrv != nil {
		_ = unixSrv.Shutdown(shutCtx)
	}

	return serveErr
}
