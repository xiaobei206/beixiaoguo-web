package imageproxy

import (
	"bytes"
	"context"
	"fmt"
	"image/jpeg"

	"github.com/gen2brain/h265/heic"
)

const (
	maxHEICDecodeWidth  = 4096
	maxHEICDecodeHeight = 4096
	maxHEICDecodePixels = 12_000_000
	heicJPEGQuality     = 85
)

// decodeHEICToJPEGBuiltin decodes an HEIC/HEIF still image using the embedded
// pure-Go decoder. No executable, shared library, CGO, or temporary file is
// required. The caller is responsible for acquiring the global conversion slot.
func decodeHEICToJPEGBuiltin(ctx context.Context, heicBytes []byte) ([]byte, error) {
	if len(heicBytes) == 0 || len(heicBytes) > maxImageBytes {
		return nil, fmt.Errorf("HEIC input size is invalid")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Inspect dimensions before decoding pixels to keep malformed or oversized
	// cover images from causing unbounded allocations on the small N1 device.
	cfg, err := heic.DecodeConfig(bytes.NewReader(heicBytes))
	if err != nil {
		return nil, fmt.Errorf("built-in HEIC header decode failed: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxHEICDecodeWidth || cfg.Height > maxHEICDecodeHeight ||
		int64(cfg.Width)*int64(cfg.Height) > maxHEICDecodePixels {
		return nil, fmt.Errorf("built-in HEIC dimensions out of bounds (%dx%d)", cfg.Width, cfg.Height)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	img, err := heic.Decode(bytes.NewReader(heicBytes), heic.Options{
		FrameSizeLimit: maxHEICDecodePixels,
		Threads:        1,
	})
	if err != nil {
		return nil, fmt.Errorf("built-in HEIC pixel decode failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: heicJPEGQuality}); err != nil {
		return nil, fmt.Errorf("JPEG encode failed: %w", err)
	}
	jpegBytes := out.Bytes()
	if !hasJPEGSignature(jpegBytes) || len(jpegBytes) > maxImageBytes {
		return nil, fmt.Errorf("encoded JPEG is invalid or exceeds size limit")
	}
	return append([]byte(nil), jpegBytes...), nil
}

