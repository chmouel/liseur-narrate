.PHONY: build deploy

build:
	go build -o bin/liseur-transcribe ./cmd/liseur-transcribe

deploy: build
	systemctl --user restart liseur-transcribe
