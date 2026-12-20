package uploads

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os/exec"
	"strings"
	"time"

	_ "golang.org/x/image/webp"
)

const (
	// DefaultOCRConversionMaxBytes is the default 10 MiB input cap for ImageMagick conversion.
	DefaultOCRConversionMaxBytes int64 = 10 * 1024 * 1024
	// DefaultOCRConversionMaxOutputBytes is the default 25 MiB output cap for converted PNGs.
	DefaultOCRConversionMaxOutputBytes int64 = 25 * 1024 * 1024
	// DefaultOCRConversionTimeout matches uploads.service.ts OCR_CONVERSION_TIMEOUT_MS (10s).
	DefaultOCRConversionTimeout = 10 * time.Second
	// DefaultOCRExecTimeout bounds tesseract execution time.
	DefaultOCRExecTimeout = 30 * time.Second
	// DefaultOCRMaxTextBytes caps OCR stdout so runaway outputs cannot spike memory.
	DefaultOCRMaxTextBytes = 1 * 1024 * 1024
)

// ErrOutputLimitExceeded indicates a subprocess stdout exceeded its configured byte cap.
var ErrOutputLimitExceeded = errors.New("subprocess output exceeded configured limit")

// ImageInfo matches the cached .meta.json structure in uploads.service.ts.
type ImageInfo struct {
	Text   string `json:"text"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Format string `json:"format,omitempty"`
}

// ExtractImageDimensions decodes image dimensions and format purely in Go
// (PNG, JPEG, GIF, WebP) without spawning any external binary.
// JPEG format is normalized to "jpg" to match npm image-size output.
func ExtractImageDimensions(data []byte) (width, height int, format string, err error) {
	cfg, fmtName, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, "", err
	}
	if fmtName == "jpeg" {
		fmtName = "jpg"
	}
	return cfg.Width, cfg.Height, fmtName, nil
}

// ConvertImageToPNG normalizes/converts convertible image bytes to PNG using ImageMagick
// (`magick - -auto-orient -strip png:-`, falling back to `convert` only when `magick` is not found).
func ConvertImageToPNG(ctx context.Context, input []byte, maxOutputBytes int64, timeout time.Duration) ([]byte, error) {
	if maxOutputBytes <= 0 {
		maxOutputBytes = DefaultOCRConversionMaxOutputBytes
	}
	if timeout <= 0 {
		timeout = DefaultOCRConversionTimeout
	}

	out, err := runBoundedCommand(ctx, "magick", []string{"-", "-auto-orient", "-strip", "png:-"}, input, maxOutputBytes, timeout)
	if err != nil && errors.Is(err, exec.ErrNotFound) {
		return runBoundedCommand(ctx, "convert", []string{"-", "-auto-orient", "-strip", "png:-"}, input, maxOutputBytes, timeout)
	}
	return out, err
}

// RunTesseractOCR invokes the `tesseract` CLI on PNG/JPEG image bytes with bounded timeout and output cap.
// Returns exec.ErrNotFound wrapped if `tesseract` is absent so callers can degrade gracefully.
func RunTesseractOCR(ctx context.Context, imgBytes []byte, maxTextBytes int, timeout time.Duration) (string, error) {
	if maxTextBytes <= 0 {
		maxTextBytes = DefaultOCRMaxTextBytes
	}
	if timeout <= 0 {
		timeout = DefaultOCRExecTimeout
	}
	out, err := runBoundedCommand(ctx, "tesseract", []string{"stdin", "stdout", "-l", "eng", "quiet"}, imgBytes, int64(maxTextBytes), timeout)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func runBoundedCommand(
	parent context.Context,
	command string,
	args []string,
	stdinBytes []byte,
	maxOutputBytes int64,
	timeout time.Duration,
) ([]byte, error) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stdin = bytes.NewReader(stdinBytes)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderrBuf cappedBuffer
	stderrBuf.limit = 4096
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	var out bytes.Buffer
	buf := make([]byte, 32*1024)
	var readErr error
	exceeded := false
	for {
		n, err := stdoutPipe.Read(buf)
		if n > 0 {
			if int64(out.Len()+n) > maxOutputBytes {
				exceeded = true
				cancel()
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				break
			}
			_, _ = out.Write(buf[:n])
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
	}

	waitErr := cmd.Wait()

	if exceeded {
		return nil, fmt.Errorf("%s: %w", command, ErrOutputLimitExceeded)
	}
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("%s timed out after %s", command, timeout)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderrBuf.String())
		if msg != "" {
			return nil, fmt.Errorf("%s failed: %w: %s", command, waitErr, msg)
		}
		return nil, fmt.Errorf("%s failed: %w", command, waitErr)
	}
	if readErr != nil {
		return nil, readErr
	}
	return out.Bytes(), nil
}

type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	remaining := c.limit - c.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = c.buf.Write(p[:remaining])
		} else {
			_, _ = c.buf.Write(p)
		}
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	return c.buf.String()
}
