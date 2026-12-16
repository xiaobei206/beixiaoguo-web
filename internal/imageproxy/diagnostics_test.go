package imageproxy

import (
	"testing"
	"time"
)

func TestImageDiagnosticsRespectGlobalSwitchAndRingLimit(t *testing.T) {
	p := New()
	p.recordDiagnostic(ImageDiagnostic{At:time.Now(), Method:"GET", Path:"/api/v1/images/:token", Status:502, Error:"UPSTREAM_ERROR"})
	if len(p.RecentDiagnostics(10)) != 0 { t.Fatal("diagnostics should be disabled by default") }
	p.SetDebugEnabled(true)
	for i := 0; i < imageDiagnosticCapacity+5; i++ {
		p.recordDiagnostic(ImageDiagnostic{At:time.Now(), Method:"GET", Path:"/api/v1/images/:token", Status:502, Stage:"fetch-failed"})
	}
	if got := len(p.RecentDiagnostics(imageDiagnosticCapacity+1)); got != imageDiagnosticCapacity { t.Fatalf("ring length=%d", got) }
	p.SetDebugEnabled(false)
	if got := len(p.RecentDiagnostics(imageDiagnosticCapacity)); got != 0 { t.Fatalf("disabled diagnostics retained %d entries", got) }
}
