# Contributing

Run:

```sh
go vet ./...
go test -race ./...
shellcheck scripts/*.sh scripts/setup scripts/narrate
```

Unit tests run without model downloads. Real-model integration tests run automatically when `model.onnx` and `vocab.json` are installed via `scripts/setup` (or `LISEUR_MODEL_DIR`) and `espeak-ng` + `ffmpeg` are available on `PATH`.
