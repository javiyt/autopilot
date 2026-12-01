# Pi Autopilot build targets.
#
# Mirrors the release recipe in .github/workflows/release.yml and the
# go-build stage in the Containerfile: static binary, trimmed paths,
# stripped debug info, version/commit stamped at build time.

BIN       := bin/pi-autopilot
CMD       := ./cmd/pi-autopilot
VERSION   ?= dev
COMMIT    ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)

CGO_ENABLED := 0

.PHONY: all build clean test

all: build

## build: Compile the pi-autopilot binary into bin/.
build:
	CGO_ENABLED=$(CGO_ENABLED) go build -trimpath \
		-ldflags "-s -w -X main.Version=$(VERSION) -X main.Commit=$(COMMIT)" \
		-o $(BIN) $(CMD)

## test: Run the full Go test suite.
test:
	go test ./...

## clean: Remove build artifacts.
clean:
	rm -rf bin
