package webui

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHandlerServesFavicon(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req := httptest.NewRequest(method, "/favicon.ico", nil)
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s /favicon.ico status=%d, want 200", method, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != "image/png" {
			t.Fatalf("%s /favicon.ico content-type=%q, want image/png", method, got)
		}
		if method == http.MethodGet && !bytes.HasPrefix(rec.Body.Bytes(), []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}) {
			t.Fatal("favicon response is not a PNG")
		}
		if method == http.MethodHead && rec.Body.Len() != 0 {
			t.Fatal("HEAD /favicon.ico must not return a body")
		}
	}
}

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
