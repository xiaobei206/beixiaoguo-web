package webui

import (
	"bytes"
	"testing"
)

func TestEmbeddedRouteBWasmAssetsExist(t *testing.T) {
	wasmBytes, err := embedded.ReadFile("assets/cenc-range.wasm")
	if err != nil {
		t.Fatalf("missing embedded assets/cenc-range.wasm (run sh scripts/build-cenc-wasm.sh first): %v", err)
	}
	if len(wasmBytes) < 100_000 {
		t.Fatalf("embedded assets/cenc-range.wasm is unexpectedly small: %d bytes", len(wasmBytes))
	}
	if !bytes.HasPrefix(wasmBytes, []byte{0x00, 'a', 's', 'm'}) {
		t.Fatal("embedded assets/cenc-range.wasm does not have a valid WebAssembly magic header")
	}

	execJS, err := embedded.ReadFile("assets/wasm_exec.js")
	if err != nil {
		t.Fatalf("missing embedded assets/wasm_exec.js (run sh scripts/build-cenc-wasm.sh first): %v", err)
	}
	if !bytes.Contains(execJS, []byte("globalThis.Go")) && !bytes.Contains(execJS, []byte("class Go")) {
		t.Fatal("embedded assets/wasm_exec.js does not appear to be Go's WASM runtime")
	}
}
