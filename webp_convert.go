package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	// webpEncodeQuality is the libwebp quality factor used for every upload
	// that has to be transcoded. WebP inputs are stored untouched.
	webpEncodeQuality = "85"
	webpEncodeTimeout = 60 * time.Second
)

// webpFitQualities is the libwebp quality ladder used by ConvertToFit when
// the first-pass WebP is larger than the stored-object cap (p.sda1.dev's
// 5 MiB limit). The first quality whose output fits wins; otherwise the
// smallest output is returned so the caller can answer 413.
var webpFitQualities = []string{"85", "75", "65", "55", "45", "35"}

// ErrImageDecode is returned by webpConverter when ffmpeg cannot decode or
// encode the supplied bytes (corrupt image, unsupported codec, ...). Callers
// map it to a client error; infrastructure problems (missing ffmpeg, temp file
// failures) are returned as plain errors.
var ErrImageDecode = errors.New("image decode/encode failed")

// sniffImageFormat identifies image containers from their magic bytes. It
// returns one of "png", "jpeg", "webp", "gif", "bmp", "avif", "heic" or ""
// when the bytes are not a recognised image. It is only a first-line gate:
// ffmpeg still has to decode the bytes before anything is stored.
func sniffImageFormat(data []byte) string {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}):
		return "png"
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return "jpeg"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "webp"
	case len(data) >= 6 && string(data[:4]) == "GIF8" && (data[4] == '7' || data[4] == '9') && data[5] == 'a':
		return "gif"
	case len(data) >= 26 && data[0] == 'B' && data[1] == 'M':
		return "bmp"
	case len(data) >= 12 && string(data[4:8]) == "ftyp":
		switch string(data[8:12]) {
		case "avif", "avis":
			return "avif"
		case "heic", "heix", "hevc", "hevx", "mif1", "msf1":
			return "heic"
		}
	}
	return ""
}

// isWebPBytes reports whether data starts with a RIFF/WEBP container header.
func isWebPBytes(data []byte) bool {
	return len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP"
}

// webpConverter transcodes images to WebP with ffmpeg. Static images yield a
// still WebP; animated inputs (GIF, animated WebP/AVIF) yield an animated
// WebP with the original frame count and an infinite loop count.
type webpConverter struct {
	ffmpegPath string
}

func newWebPConverter(ffmpegPath string) *webpConverter {
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	resolved, err := exec.LookPath(ffmpegPath)
	if err != nil {
		resolved = ""
	}
	return &webpConverter{ffmpegPath: resolved}
}

func (c *webpConverter) Available() bool {
	return c != nil && c.ffmpegPath != ""
}

// Convert encodes data as WebP. The input is first written to a temp file
// because ffmpeg needs a seekable input for AVIF / animated WebP containers,
// and the output also goes to a temp file.
func (c *webpConverter) Convert(ctx context.Context, data []byte) ([]byte, error) {
	return c.convertWithQuality(ctx, data, webpEncodeQuality)
}

// ConvertToFit encodes data as WebP and, when the first pass exceeds
// maxBytes, retries with progressively lower libwebp quality steps. It
// returns the first output that fits; if none fits, the smallest WebP
// produced is returned and the caller decides what to do with it.
func (c *webpConverter) ConvertToFit(ctx context.Context, data []byte, maxBytes int) ([]byte, error) {
	var smallest []byte
	for _, quality := range webpFitQualities {
		out, err := c.convertWithQuality(ctx, data, quality)
		if err != nil {
			return nil, err
		}
		if len(smallest) == 0 || len(out) < len(smallest) {
			smallest = out
		}
		if maxBytes <= 0 || len(out) <= maxBytes {
			return out, nil
		}
	}
	return smallest, nil
}

func (c *webpConverter) convertWithQuality(ctx context.Context, data []byte, quality string) ([]byte, error) {
	if c == nil || c.ffmpegPath == "" {
		return nil, errors.New("ffmpeg not available")
	}
	dir, err := os.MkdirTemp("", "chatto-webp-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	inPath := filepath.Join(dir, "in")
	outPath := filepath.Join(dir, "out.webp")
	if err := os.WriteFile(inPath, data, 0o600); err != nil {
		return nil, fmt.Errorf("write temp input: %w", err)
	}

	encodeCtx, cancel := context.WithTimeout(ctx, webpEncodeTimeout)
	defer cancel()
	cmd := exec.CommandContext(encodeCtx, c.ffmpegPath,
		"-v", "error", "-y",
		"-i", inPath,
		"-c:v", "libwebp",
		"-q:v", quality,
		"-loop", "0",
		"-f", "webp", outPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if encodeCtx.Err() != nil {
			return nil, fmt.Errorf("%w: %v", ErrImageDecode, encodeCtx.Err())
		}
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > 512 {
			detail = detail[:512] + "..."
		}
		return nil, fmt.Errorf("%w: ffmpeg: %v: %s", ErrImageDecode, err, detail)
	}
	out, err := os.ReadFile(outPath)
	if err != nil {
		return nil, fmt.Errorf("read temp output: %w", err)
	}
	if !isWebPBytes(out) {
		return nil, fmt.Errorf("%w: ffmpeg produced %d bytes that are not webp", ErrImageDecode, len(out))
	}
	return out, nil
}
