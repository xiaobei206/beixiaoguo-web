package api

import (
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/xiaobei206/beixiaoguo-web/internal/imageproxy"
)

const serverDiagnosticCapacity = 400

type ServerDiagnosticEvent struct {
	At         time.Time      `json:"at"`
	Category   string         `json:"category"`
	Event      string         `json:"event"`
	Level      string         `json:"level"`
	Method     string         `json:"method,omitempty"`
	Path       string         `json:"path,omitempty"`
	Status     int            `json:"status,omitempty"`
	DurationMS int64          `json:"duration_ms,omitempty"`
	Bytes      int            `json:"bytes,omitempty"`
	Detail     map[string]any `json:"detail,omitempty"`
}

type diagnosticResponseWriter struct {
	http.ResponseWriter
	status int
	bytes  int
	wrote  bool
}
func (w *diagnosticResponseWriter) WriteHeader(status int) {
	if w.wrote { return }
	w.status = status
	w.wrote = true
	w.ResponseWriter.WriteHeader(status)
}
func (w *diagnosticResponseWriter) Write(data []byte) (int, error) {
	if !w.wrote { w.WriteHeader(http.StatusOK) }
	n, err := w.ResponseWriter.Write(data)
	w.bytes += n
	return n, err
}

func sanitizeDiagnosticPath(path string) string {
	if strings.HasPrefix(path, "/api/v1/images/") { return "/api/v1/images/:token" }
	if strings.HasPrefix(path, "/api/v1/media/") { return "/api/v1/media/:token" }
	if strings.HasPrefix(path, "/api/v1/play/") { return "/api/v1/play/:episodeID" }
	if strings.HasPrefix(path, "/api/v1/series/") {
		parts := strings.Split(path, "/")
		if len(parts) >= 5 { return "/api/v1/series/:id/" + strings.Join(parts[5:], "/") }
		return "/api/v1/series/:id"
	}
	return path
}

func (s *Server) recordDebugEvent(category, event, level string, detail map[string]any) {
	if s == nil || s.settings == nil || !s.settings.Get().DebugEnabled { return }
	copyDetail := make(map[string]any, len(detail))
	for key, value := range detail {
		lower := strings.ToLower(key)
		if strings.Contains(lower, "clear_key") || strings.Contains(lower, "content_key") ||
			strings.Contains(lower, "signature") || strings.Contains(lower, "cookie") ||
			strings.Contains(lower, "authorization") || lower == "url" || lower == "src" ||
			lower == "token" || strings.Contains(lower, "secret") {
			copyDetail[key] = "[redacted]"
			continue
		}
		if text, ok := value.(string); ok {
			text = strings.ReplaceAll(strings.ReplaceAll(text, "\r", " "), "\n", " ")
			if len(text) > 240 { text = text[:240] + "…" }
			copyDetail[key] = text
		} else { copyDetail[key] = value }
	}
	if len(copyDetail) == 0 { copyDetail = nil }
	item := ServerDiagnosticEvent{At:time.Now(), Category:category, Event:event, Level:level, Detail:copyDetail}
	s.diagMu.Lock()
	if len(s.diagEvents) >= serverDiagnosticCapacity {
		copy(s.diagEvents, s.diagEvents[1:])
		s.diagEvents[len(s.diagEvents)-1] = item
	} else { s.diagEvents = append(s.diagEvents, item) }
	s.diagMu.Unlock()
}
func (s *Server) recentDebugEvents(limit int) []ServerDiagnosticEvent {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()
	if limit <= 0 || limit > len(s.diagEvents) { limit = len(s.diagEvents) }
	start := len(s.diagEvents) - limit
	out := append([]ServerDiagnosticEvent(nil), s.diagEvents[start:]...)
	for left, right := 0, len(out)-1; left < right; left, right = left+1, right-1 {
		out[left], out[right] = out[right], out[left]
	}
	return out
}
func (s *Server) clearDebugEvents() {
	s.diagMu.Lock()
	s.diagEvents = nil
	s.diagMu.Unlock()
}
func (s *Server) recordHTTPDebug(r *http.Request, requestID string, started time.Time, capture *diagnosticResponseWriter) {
	if strings.HasPrefix(r.URL.Path, "/api/v1/debug/") && capture.status < http.StatusBadRequest {
		return
	}
	level := "info"
	if capture.status >= 400 { level = "error" }
	s.recordDebugEvent("network", "http.request", level, map[string]any{
		"request_id":requestID, "method":r.Method, "path":sanitizeDiagnosticPath(r.URL.Path),
		"status":capture.status, "bytes":capture.bytes, "duration_ms":time.Since(started).Milliseconds(),
	})
}
func (s *Server) debugImages(w http.ResponseWriter, r *http.Request) {
	if !s.settings.Get().DebugEnabled {
		writeError(w, http.StatusForbidden, "DEBUG_DISABLED", "请先在设置中启用 Debug 诊断模式", "")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			limit = parsed
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 300 {
		limit = 300
	}
	onlyErrors := r.URL.Query().Get("errors") == "1"
	stats := imageproxy.CacheStats{}
	var events []imageproxy.ImageDiagnostic
	if s.images != nil {
		stats = s.images.Stats()
		events = s.images.RecentDiagnostics(300)
	}
	if onlyErrors {
		filtered := make([]imageproxy.ImageDiagnostic, 0, len(events))
		for _, event := range events {
			if event.Status >= 400 || event.Error != "" || strings.Contains(event.Stage, "failed") || strings.Contains(event.Stage, "not-found") {
				filtered = append(filtered, event)
			}
		}
		events = filtered
	}
	if len(events) > limit {
		events = events[:limit]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"debug_enabled": true,
		"stats": stats,
		"events": events,
		"count": len(events),
		"errors_only": onlyErrors,
	})
}

func (s *Server) debugReport(w http.ResponseWriter, r *http.Request) {
	if !s.settings.Get().DebugEnabled {
		writeError(w, http.StatusForbidden, "DEBUG_DISABLED", "请先在设置中启用 Debug 诊断模式", "")
		return
	}
	limit := 300
	if requested := strings.TrimSpace(r.URL.Query().Get("limit")); requested != "" {
		if parsed, err := strconv.Atoi(requested); err == nil { limit = parsed }
	}
	if limit < 1 { limit = 1 }
	if limit > serverDiagnosticCapacity { limit = serverDiagnosticCapacity }
	cfg := s.settings.Get()
	imageStats := map[string]any{}
	var imageEvents any = []any{}
	if s.images != nil {
		stats := s.images.Stats()
		imageStats = map[string]any{
			"ram_entries":stats.RAMEntries, "ram_bytes":stats.RAMBytes, "ram_limit_bytes":stats.RAMLimitBytes,
			"disk_entries":stats.DiskEntries, "disk_bytes":stats.DiskBytes, "disk_limit_bytes":stats.DiskLimitBytes,
			"disk_free_bytes":stats.DiskFreeBytes, "heic_converter":stats.HEICConverter,
			"fetch_active":stats.FetchActive, "fetch_queued":stats.FetchQueued, "fetch_queue_capacity":stats.FetchQueueCapacity,
		}
		imageEvents = s.images.RecentDiagnostics(limit)
	}
	s.cacheMu.Lock()
	apiEntries, apiBytes := len(s.apiCache), s.cacheBytes
	s.cacheMu.Unlock()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at":time.Now(), "version":s.version,
		"runtime":map[string]any{"go_version":runtime.Version(),"goos":runtime.GOOS,"goarch":runtime.GOARCH,"num_cpu":runtime.NumCPU()},
		"memory":map[string]any{"alloc_bytes":mem.Alloc,"heap_inuse_bytes":mem.HeapInuse,"heap_objects":mem.HeapObjects,"sys_bytes":mem.Sys},
		"settings":map[string]any{"debug_enabled":cfg.DebugEnabled,"preheat_enabled":cfg.PreheatEnabled},
		"cache":map[string]any{"api_entries":apiEntries,"api_bytes":apiBytes,"api_limit_bytes":cfg.APIRAMMiB<<20,"api_limit_entries":cfg.APIMaxEntries},
		"images":imageStats, "image_events":imageEvents,
		"upstream_queue":map[string]any{"active":len(s.slots),"queued":len(s.queue),"capacity":cap(s.queue)},
		"preheat":s.preheatSnapshot(), "server_events":s.recentDebugEvents(limit),
	})
}
func (s *Server) clearDebug(w http.ResponseWriter, r *http.Request) {
	if !s.settings.Get().DebugEnabled {
		writeError(w, http.StatusForbidden, "DEBUG_DISABLED", "请先在设置中启用 Debug 诊断模式", "")
		return
	}
	s.clearDebugEvents()
	if s.images != nil { s.images.ClearDiagnostics() }
	writeJSON(w, http.StatusOK, map[string]any{"ok":true,"cleared":true})
}
