.PHONY: build deploy

build:
	go build -o bin/liseur-narrate ./cmd/liseur-narrate

deploy: build
	systemctl --user restart liseur-narrate
