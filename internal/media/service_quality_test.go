package media

import (
	"testing"

	"github.com/beilunyang/openhongguo/sdk/model"
)

func TestChooseStreamFallsBackToNearestAvailableResolution(t *testing.T) {
	streams := []model.Stream{
		{Definition: "720p", Height: 720, Bitrate: 1200, URL: "https://cdn.example/720.mp4"},
		{Definition: "540p", Height: 540, Bitrate: 800, URL: "https://cdn.example/540.mp4"},
	}
	got, _, err := chooseStream(streams, "1080p")
	if err != nil {
		t.Fatalf("1080p fallback returned error: %v", err)
	}
	if got.Definition != "720p" {
		t.Fatalf("1080p fallback = %q, want 720p", got.Definition)
	}

	gotLow, _, err := chooseStream(streams, "360p")
	if err != nil {
		t.Fatalf("360p fallback returned error: %v", err)
	}
	if gotLow.Definition != "540p" {
		t.Fatalf("360p fallback = %q, want 540p", gotLow.Definition)
	}

	if _, _, err := chooseStream(streams, "invalid-quality"); err == nil {
		t.Fatal("expected non-numeric invalid quality to fail")
	}
}
func TestChooseStreamPortraitShortDramaUsesShortEdge(t *testing.T) {
	streams := []model.Stream{
		{Definition: "720p", Width: 720, Height: 1280, Bitrate: 1500, URL: "https://cdn.example/720.mp4"},
		{Definition: "540p", Width: 540, Height: 960, Bitrate: 900, URL: "https://cdn.example/540.mp4"},
		{Definition: "360p", Width: 360, Height: 640, Bitrate: 500, URL: "https://cdn.example/360.mp4"},
	}

	got1080, _, err := chooseStream(streams, "1080p")
	if err != nil {
		t.Fatalf("portrait 1080p fallback error: %v", err)
	}
	if got1080.Definition != "720p" {
		t.Fatalf("portrait 1080p fallback = %q, want 720p", got1080.Definition)
	}

	got720, _, err := chooseStream(streams[1:], "720p")
	if err != nil {
		t.Fatalf("portrait 720p fallback error: %v", err)
	}
	if got720.Definition != "540p" {
		t.Fatalf("portrait 720p fallback = %q, want 540p", got720.Definition)
	}
}
