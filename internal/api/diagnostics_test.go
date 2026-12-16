package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDebugDiagnosticsAreDisabledByDefault(t *testing.T) {
	settings := &settingsStore{value: defaultRuntimeSettings()}
	s := &Server{version: "test", settings: settings}
	s.recordDebugEvent("network", "http.request", "info", map[string]any{"path": "/api/v1/health"})
	if got := len(s.recentDebugEvents(10)); got != 0 { t.Fatalf("debug events while disabled = %d, want 0", got) }
	r := httptest.NewRequest(http.MethodGet, "/api/v1/debug/report", nil)
	w := httptest.NewRecorder()
	s.debugReport(w, r)
	if w.Code != http.StatusForbidden { t.Fatalf("debug report status=%d, want 403", w.Code) }
	imageRequest := httptest.NewRequest(http.MethodGet, "/api/v1/debug/images?errors=1", nil)
	imageResponse := httptest.NewRecorder()
	s.debugImages(imageResponse, imageRequest)
	if imageResponse.Code != http.StatusForbidden { t.Fatalf("debug images status=%d, want 403", imageResponse.Code) }
}

func TestRecordHTTPDebugIgnoresSuccessfulDebugEndpoints(t *testing.T) {
	settings := &settingsStore{value: defaultRuntimeSettings()}
	cfg := settings.Get()
	cfg.DebugEnabled = true
	settings.value = cfg
	s := &Server{version: "test", settings: settings}
	recorder := httptest.NewRecorder()
	recorder.WriteHeader(http.StatusOK)
	capture := &diagnosticResponseWriter{ResponseWriter: recorder, status: http.StatusOK, wrote: true}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/debug/report?limit=300", nil)
	s.recordHTTPDebug(req, "test", time.Now(), capture)
	if got := len(s.recentDebugEvents(10)); got != 0 {
		t.Fatalf("successful debug request created %d recursive events, want 0", got)
	}
}

func TestApplySettingsClearsServerEventsWhenDebugDisabled(t *testing.T) {
	settings := &settingsStore{value: defaultRuntimeSettings()}
	cfg := settings.Get()
	cfg.DebugEnabled = true
	settings.value = cfg
	s := &Server{version: "test", settings: settings, apiCache: make(map[string]cacheEntry)}
	s.recordDebugEvent("network", "http.request", "info", map[string]any{"path": "/api/v1/health"})
	if len(s.recentDebugEvents(10)) != 1 {
		t.Fatal("expected one debug event before disabling")
	}
	cfg.DebugEnabled = false
	settings.value = cfg
	s.applySettings()
	if got := len(s.recentDebugEvents(10)); got != 0 {
		t.Fatalf("debug events after disabling = %d, want 0", got)
	}
}

func TestDebugDiagnosticsCaptureAndClearEvents(t *testing.T) {
	settings := &settingsStore{value: defaultRuntimeSettings()}
	cfg := settings.Get()
	cfg.DebugEnabled = true
	settings.value = cfg
	s := &Server{version: "test", settings: settings}
	s.recordDebugEvent("network", "http.request", "error", map[string]any{"path": "/api/v1/play/:episodeID", "clear_key_hex": "0123456789abcdef0123456789abcdef"})
	events := s.recentDebugEvents(10)
	if len(events) != 1 || events[0].Detail["clear_key_hex"] != "[redacted]" { t.Fatalf("unexpected debug events: %#v", events) }
	r := httptest.NewRequest(http.MethodPost, "/api/v1/debug/clear", nil)
	w := httptest.NewRecorder()
	s.clearDebug(w, r)
	if w.Code != http.StatusOK || len(s.recentDebugEvents(10)) != 0 { t.Fatalf("clear status=%d events=%d", w.Code, len(s.recentDebugEvents(10))) }
}
