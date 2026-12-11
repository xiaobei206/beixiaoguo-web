APP := beixiaoguo
VERSION ?= $(shell cat VERSION)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: run test build build-arm64 build-cenc-wasm clean

run: build-cenc-wasm
	go run ./cmd/beixiaoguo

test: build-cenc-wasm
	go test ./...

build: build-cenc-wasm
	mkdir -p dist
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/$(APP)-linux-amd64 ./cmd/beixiaoguo

build-arm64: build-cenc-wasm
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/$(APP)-linux-arm64 ./cmd/beixiaoguo

build-cenc-wasm:
	sh scripts/build-cenc-wasm.sh

clean:
	rm -rf dist
