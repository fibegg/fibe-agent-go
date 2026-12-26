package uploads

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fibegg/fibe-agent-go/internal/types"
)

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func makeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}))
	return buf.Bytes()
}

func makeTestGIF(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.White, color.Black})
	var buf bytes.Buffer
	require.NoError(t, gif.Encode(&buf, img, nil))
	return buf.Bytes()
}

// makeMinimalValidGLB builds a minimal self-contained GLB 2.0 passing types.CheckGLB.
func makeMinimalValidGLB(t *testing.T) []byte {
	t.Helper()
	return makeGLBWithCount(t, json.RawMessage("1"))
}

func makeGLBWithCount(t *testing.T, count json.RawMessage) []byte {
	t.Helper()
	doc := map[string]any{
		"asset":       map[string]any{"version": "2.0"},
		"buffers":     []any{map[string]any{"byteLength": 4}},
		"bufferViews": []any{map[string]any{"buffer": 0, "byteOffset": 0, "byteLength": 4}},
		"accessors":   []any{map[string]any{"count": count}},
		"meshes":      []any{map[string]any{"primitives": []any{}}},
		"nodes":       []any{map[string]any{"mesh": 0}},
		"scenes":      []any{map[string]any{"nodes": []int{0}}},
	}
	jsonBytes, err := json.Marshal(doc)
	require.NoError(t, err)
	for len(jsonBytes)%4 != 0 {
		jsonBytes = append(jsonBytes, ' ')
	}
	binBytes := []byte{0, 0, 0, 0}
	totalLen := 12 + 8 + len(jsonBytes) + 8 + len(binBytes)

	var out bytes.Buffer
	// Header: magic "glTF", version 2, totalLen
	_ = binary.Write(&out, binary.LittleEndian, uint32(0x46546c67))
	_ = binary.Write(&out, binary.LittleEndian, uint32(2))
	_ = binary.Write(&out, binary.LittleEndian, uint32(totalLen))
	// JSON chunk
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(jsonBytes)))
	_ = binary.Write(&out, binary.LittleEndian, uint32(0x4e4f534a))
	out.Write(jsonBytes)
	// BIN chunk
	_ = binary.Write(&out, binary.LittleEndian, uint32(len(binBytes)))
	_ = binary.Write(&out, binary.LittleEndian, uint32(0x004e4942))
	out.Write(binBytes)
	return out.Bytes()
}

func TestMimetypeValidationAndMapping(t *testing.T) {
	// Allowed types.
	for _, allowed := range []string{
		"image/png",
		"image/jpeg",
		"image/webp",
		"audio/webm",
		"audio/ogg",
		"audio/webm;codecs=opus",
		"audio/custom",
		"application/pdf",
		"application/zip",
		"application/x-zip-compressed",
		"application/json",
		"text/plain",
		"text/csv",
		"text/markdown",
		"model/gltf-binary",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"application/rtf",
	} {
		require.NoError(t, ValidateUploadMimetype(allowed), "expected allowed: %s", allowed)
	}

	// Blocked types including executables, JS, HTML, and SVG.
	for _, blocked := range []string{
		"",
		"application/x-msdownload",
		"application/x-msi",
		"application/x-executable",
		"application/x-sh",
		"application/x-shellscript",
		"application/javascript",
		"text/javascript",
		"text/javascript; charset=utf-8",
		"application/x-bat",
		"application/x-csh",
		"application/vnd.microsoft.portable-executable",
		"text/html",
		"text/html; charset=utf-8",
		"image/svg+xml",
		"application/xhtml+xml",
		"application/x-foo-bar",
	} {
		err := ValidateUploadMimetype(blocked)
		require.Error(t, err, "expected blocked: %s", blocked)
		var uErr *UploadError
		require.ErrorAs(t, err, &uErr)
		require.Equal(t, http.StatusBadRequest, uErr.StatusCode)
	}

	// ExtFromMimetype parity with uploads-handler.test.ts.
	require.Equal(t, "pdf", ExtFromMimetype("application/pdf"))
	require.Equal(t, "zip", ExtFromMimetype("application/zip"))
	require.Equal(t, "zip", ExtFromMimetype("application/x-zip-compressed"))
	require.Equal(t, "txt", ExtFromMimetype("text/plain"))
	require.Equal(t, "jpg", ExtFromMimetype("image/jpeg"))
	require.Equal(t, "png", ExtFromMimetype("image/png"))
	require.Equal(t, "gif", ExtFromMimetype("image/gif"))
	require.Equal(t, "svg+xml", ExtFromMimetype("image/svg+xml"))
	require.Equal(t, "webm", ExtFromMimetype("audio/webm"))
	require.Equal(t, "ogg", ExtFromMimetype("audio/ogg"))
	require.Equal(t, "m4a", ExtFromMimetype("audio/mp4"))
	require.Equal(t, "webm", ExtFromMimetype("audio/x-custom"))
	require.Equal(t, "webm", ExtFromMimetype("audio/webm;codecs=opus"))
	require.Equal(t, "ogg", ExtFromMimetype("audio/ogg;codecs=opus"))
	require.Equal(t, "glb", ExtFromMimetype("model/gltf-binary"))
	require.Equal(t, "bin", ExtFromMimetype("application/x-custom-binary"))

	// ContentTypeFromFilename parity.
	require.Equal(t, "application/zip", ContentTypeFromFilename("archive.zip"))
	require.Equal(t, "image/png", ContentTypeFromFilename("screenshot.PNG"))
	require.Equal(t, "text/plain", ContentTypeFromFilename("notes.txt"))
	require.Equal(t, "model/gltf-binary", ContentTypeFromFilename("horse.glb"))
	require.Equal(t, "application/octet-stream", ContentTypeFromFilename("unknown.bin"))

	// IsImageDataURL parity.
	require.True(t, IsImageDataURL("data:image/png;base64,"+base64.StdEncoding.EncodeToString([]byte("x"))))
	require.False(t, IsImageDataURL("data:text/plain;base64,YQ=="))
	require.False(t, IsImageDataURL("data:image/png;base64,"))
	require.False(t, IsImageDataURL("data:image/png;base64,abcde")) // len%4 == 1
	require.False(t, IsImageDataURL("https://example.com/a.png"))

	// Reply file validation including GLB check.
	validGLB := makeMinimalValidGLB(t)
	mt, err := ValidateReplyFile("horse.glb", validGLB)
	require.NoError(t, err)
	require.Equal(t, "model/gltf-binary", mt)
	_, err = ValidateReplyFile("corrupt.glb", []byte("not a glb"))
	require.Error(t, err)
	_, err = ValidateReplyFile("index.html", []byte("<h1>hi</h1>"))
	require.Error(t, err)
	_, err = ValidateReplyFile("empty.txt", nil)
	require.Error(t, err)
}

func TestUploadsServiceStorageMetadataDataURLAndFork(t *testing.T) {
	dataDir := t.TempDir()
	svc := NewUploadsService(Options{
		DefaultConversationDataDir: func() string { return filepath.Join(dataDir, "default") },
		DataDir:                    func() string { return dataDir },
	})

	require.Equal(t, filepath.Join(dataDir, "default", "uploads"), svc.GetUploadsDir("default"))
	require.Equal(t, filepath.Join(dataDir, "conversations", "thread-2", "uploads"), svc.GetUploadsDir("thread-2"))

	// Persist file + attachment metadata sidecar and verify reload.
	stored, err := svc.SaveFileFromBuffer([]byte("document"), "application/pdf", "default", "dir/Résumé 2026.pdf")
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(stored, ".pdf"))

	meta := svc.GetAttachmentMetadata(stored, "default", "document")
	require.Equal(t, stored, meta.StoredFilename)
	require.Equal(t, "Résumé 2026.pdf", meta.OriginalFilename)
	require.Equal(t, "application/pdf", meta.MediaType)
	require.NotNil(t, meta.Size)
	require.Equal(t, int64(8), *meta.Size)
	require.Equal(t, "document", meta.Kind)

	// ReadUpload & ToDataURL.
	raw, ct, err := svc.ReadUpload(stored, "default")
	require.NoError(t, err)
	require.Equal(t, []byte("document"), raw)
	require.Equal(t, "application/pdf", ct)

	dataURL, err := svc.ToDataURL(stored, "default")
	require.NoError(t, err)
	require.Equal(t, "data:application/pdf;base64,"+base64.StdEncoding.EncodeToString([]byte("document")), dataURL)

	// Legacy image via SaveImage (no .attachment.json sidecar).
	pngBytes := makeTestPNG(t, 12, 8)
	imgName, err := svc.SaveImage("data:image/png;base64,"+base64.StdEncoding.EncodeToString(pngBytes), "default")
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(imgName, ".png"))
	imgMeta := svc.GetAttachmentMetadata(imgName, "default", "image")
	require.Equal(t, types.AttachmentMetadata{StoredFilename: imgName, OriginalFilename: imgName, Kind: "image"}, imgMeta)

	// Path traversal rejected.
	require.Empty(t, svc.GetPath("../etc/passwd", "default"))
	require.Empty(t, svc.GetPath("foo/bar.png", "default"))
	require.Empty(t, svc.GetPath("nonexistent.png", "default"))

	// SaveAudio & SaveAudioFromBuffer.
	audName, err := svc.SaveAudioFromBuffer([]byte("audio"), "audio/ogg;codecs=opus", "default")
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(audName, ".ogg"))

	// ForkUploads copies only referenced files + .attachment.json (not unreferenced files or .meta.json).
	unreferenced, err := svc.SaveFileFromBuffer([]byte("secret"), "text/plain", "default", "secret.txt")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(svc.GetPath(imgName, "default")+".meta.json", []byte(`{"text":"x"}`), 0o644))

	destConvDir := filepath.Join(dataDir, "conversations", "forked")
	err = ForkUploads(filepath.Join(dataDir, "default"), destConvDir, []types.StoredMessage{
		{
			ID:                  "m1",
			Role:                "user",
			ImageURLs:           []string{imgName},
			AttachmentFilenames: []string{stored},
		},
	})
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(destConvDir, "uploads", imgName))
	require.FileExists(t, filepath.Join(destConvDir, "uploads", stored))
	require.FileExists(t, filepath.Join(destConvDir, "uploads", stored+".attachment.json"))
	require.NoFileExists(t, filepath.Join(destConvDir, "uploads", imgName+".meta.json"))
	require.NoFileExists(t, filepath.Join(destConvDir, "uploads", unreferenced))
}

func TestPureGoImageDimensionsAndOCRFallbacks(t *testing.T) {
	// Pure-Go PNG, JPEG, GIF dimension extraction (zero external binaries).
	w, h, fmtName, err := ExtractImageDimensions(makeTestPNG(t, 32, 16))
	require.NoError(t, err)
	require.Equal(t, 32, w)
	require.Equal(t, 16, h)
	require.Equal(t, "png", fmtName)

	w, h, fmtName, err = ExtractImageDimensions(makeTestJPEG(t, 40, 20))
	require.NoError(t, err)
	require.Equal(t, 40, w)
	require.Equal(t, 20, h)
	require.Equal(t, "jpg", fmtName)

	w, h, fmtName, err = ExtractImageDimensions(makeTestGIF(t, 15, 10))
	require.NoError(t, err)
	require.Equal(t, 15, w)
	require.Equal(t, 10, h)
	require.Equal(t, "gif", fmtName)

	// Pure-Go WebP dimension extraction (minimal lossless VP8L 2x3 WebP or generated via magick if present).
	// Hand-crafted minimal 1x1 VP8L WebP (standard 26-byte lossless WebP).
	webp1x1, err := base64.StdEncoding.DecodeString("UklGRh4AAABXRUJQVlA4TBEAAAAvAAAAAAfQ//73v/+BiOh/AAA=")
	require.NoError(t, err)
	w, h, fmtName, err = ExtractImageDimensions(webp1x1)
	require.NoError(t, err)
	require.Equal(t, 1, w)
	require.Equal(t, 1, h)
	require.Equal(t, "webp", fmtName)

	// Test ExtractImageInfo caching + mocked tesseract + graceful degradation when tesseract missing.
	dir := t.TempDir()
	ocrCalls := 0
	svc := NewUploadsService(Options{
		DefaultConversationDataDir: func() string { return dir },
		RunTesseractFunc: func(ctx context.Context, imgBytes []byte) (string, error) {
			ocrCalls++
			return "  hello OCR\nline2  ", nil
		},
	})

	pngName, err := svc.SaveImage("data:image/png;base64,"+base64.StdEncoding.EncodeToString(makeTestPNG(t, 64, 32)), "default")
	require.NoError(t, err)
	info1, err := svc.ExtractImageInfo(context.Background(), pngName, "default")
	require.NoError(t, err)
	require.Equal(t, &ImageInfo{Text: "hello OCR\nline2", Width: 64, Height: 32, Format: "png"}, info1)
	require.Equal(t, 1, ocrCalls)
	require.FileExists(t, svc.GetPath(pngName, "default")+".meta.json")

	// Second call hits .meta.json cache.
	info2, err := svc.ExtractImageInfo(context.Background(), pngName, "default")
	require.NoError(t, err)
	require.Equal(t, info1, info2)
	require.Equal(t, 1, ocrCalls)

	// Prompt attachment resolution formatting matches chat-prompt-context.service.ts.
	gifName, err := svc.SaveImage("data:image/gif;base64,"+base64.StdEncoding.EncodeToString(makeTestGIF(t, 4, 4)), "default")
	require.NoError(t, err)
	docName, err := svc.SaveFileFromBuffer([]byte("hello"), "text/plain", "default", "notes.txt")
	require.NoError(t, err)
	audName, err := svc.SaveAudioFromBuffer([]byte("a"), "audio/webm", "default")
	require.NoError(t, err)

	imgCtx, voiceCtx, attCtx := svc.ResolvePromptAttachments(
		context.Background(),
		[]string{pngName, gifName},
		audName,
		[]string{docName, pngName},
		"default",
	)
	require.Contains(t, imgCtx, "The user attached 2 image(s).")
	require.Contains(t, imgCtx, "Metadata: 64x32 pixels png")
	require.Contains(t, imgCtx, "Extracted Text:\n  ---\n  hello OCR\n  line2\n  ---")
	require.Contains(t, imgCtx, "OCR: unavailable for this image format; visual reference only.")
	require.Contains(t, voiceCtx, "The user attached a voice recording. File path: "+svc.GetPath(audName, "default"))
	require.Contains(t, attCtx, "The user attached 2 file(s).")
	require.Contains(t, attCtx, "- "+svc.GetPath(docName, "default"))
	require.Contains(t, attCtx, "Type: image visual reference.")

	// Graceful degradation when tesseract binary is absent: still returns pure-Go dimensions!
	dirMissing := t.TempDir()
	svcNoTess := NewUploadsService(Options{
		DefaultConversationDataDir: func() string { return dirMissing },
		RunTesseractFunc: func(ctx context.Context, imgBytes []byte) (string, error) {
			return "", exec.ErrNotFound
		},
	})
	pngName2, err := svcNoTess.SaveImage("data:image/png;base64,"+base64.StdEncoding.EncodeToString(makeTestPNG(t, 24, 12)), "default")
	require.NoError(t, err)
	degraded, err := svcNoTess.ExtractImageInfo(context.Background(), pngName2, "default")
	require.NoError(t, err)
	require.Equal(t, &ImageInfo{Text: "", Width: 24, Height: 12, Format: "png"}, degraded)

	// Graceful degradation when ImageMagick is absent for WebP: pure-Go WebP still yields dimensions!
	svcNoMagick := NewUploadsService(Options{
		DefaultConversationDataDir: func() string { return dirMissing },
		ConvertImageFunc: func(ctx context.Context, input []byte, maxOutputBytes int64) ([]byte, error) {
			return nil, exec.ErrNotFound
		},
	})
	webpName, err := svcNoMagick.SaveImage("data:image/webp;base64,"+base64.StdEncoding.EncodeToString(webp1x1), "default")
	require.NoError(t, err)
	webpInfo, err := svcNoMagick.ExtractImageInfo(context.Background(), webpName, "default")
	require.NoError(t, err)
	require.Equal(t, &ImageInfo{Text: "", Width: 1, Height: 1, Format: "webp"}, webpInfo)

	// Convertible format input cap enforced without invoking converter.
	convertCalled := false
	svcCapped := NewUploadsService(Options{
		DefaultConversationDataDir: func() string { return dirMissing },
		OCRConversionMaxBytes:      func() int64 { return 4 },
		ConvertImageFunc: func(ctx context.Context, input []byte, maxOutputBytes int64) ([]byte, error) {
			convertCalled = true
			return makeTestPNG(t, 10, 10), nil
		},
	})
	webpBig, err := svcCapped.SaveImage("data:image/webp;base64,"+base64.StdEncoding.EncodeToString(webp1x1), "default")
	require.NoError(t, err)
	cappedInfo, err := svcCapped.ExtractImageInfo(context.Background(), webpBig, "default")
	require.NoError(t, err)
	require.Nil(t, cappedInfo)
	require.False(t, convertCalled)

	// Convertible format output cap rejects oversized converted PNG.
	svcOutCap := NewUploadsService(Options{
		DefaultConversationDataDir:  func() string { return dirMissing },
		OCRConversionMaxOutputBytes: func() int64 { return 4 },
		ConvertImageFunc: func(ctx context.Context, input []byte, maxOutputBytes int64) ([]byte, error) {
			return nil, errors.New("exceeded output limit")
		},
	})
	webpOut, err := svcOutCap.SaveImage("data:image/webp;base64,"+base64.StdEncoding.EncodeToString(webp1x1), "default")
	require.NoError(t, err)
	outInfo, err := svcOutCap.ExtractImageInfo(context.Background(), webpOut, "default")
	require.NoError(t, err)
	require.Nil(t, outInfo)

	// Corrupt PNG returns nil gracefully.
	corruptName, err := svc.SaveImage("data:image/png;base64,"+base64.StdEncoding.EncodeToString([]byte("corrupt")), "default")
	require.NoError(t, err)
	corruptInfo, err := svc.ExtractImageInfo(context.Background(), corruptName, "default")
	require.NoError(t, err)
	require.Nil(t, corruptInfo)
}

func TestRealImageMagickAndTesseractWhenInstalled(t *testing.T) {
	_, hasMagick := exec.LookPath("magick")
	_, hasConvert := exec.LookPath("convert")
	_, hasTesseract := exec.LookPath("tesseract")
	if (hasMagick != nil && hasConvert != nil) || hasTesseract != nil {
		t.Skip("ImageMagick or tesseract not installed on host")
	}

	webp1x1, err := base64.StdEncoding.DecodeString("UklGRh4AAABXRUJQVlA4TBEAAAAvAAAAAAfQ//73v/+BiOh/AAA=")
	require.NoError(t, err)

	dir := t.TempDir()
	svc := NewUploadsService(Options{
		DefaultConversationDataDir: func() string { return dir },
	})
	webpName, err := svc.SaveImage("data:image/webp;base64,"+base64.StdEncoding.EncodeToString(webp1x1), "default")
	require.NoError(t, err)

	info, err := svc.ExtractImageInfo(context.Background(), webpName, "default")
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Equal(t, 1, info.Width)
	require.Equal(t, 1, info.Height)
	require.Equal(t, "png", info.Format) // converted to PNG via ImageMagick!
	require.FileExists(t, svc.GetPath(webpName, "default")+".meta.json")
}

func postMultipartUpload(t *testing.T, svc *UploadsService, filename, mimeType string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", `form-data; name="file"; filename="`+filename+`"`)
	h.Set("Content-Type", mimeType)
	part, err := mw.CreatePart(h)
	require.NoError(t, err)
	_, err = part.Write(content)
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	req := httptest.NewRequest(http.MethodPost, "/api/uploads", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rr := httptest.NewRecorder()
	svc.HandleUploadHTTP(rr, req)
	return rr
}

func TestSharedFilesKeepTheirEncodingThroughUploadAndFork(t *testing.T) {
	for _, file := range []struct{ media, suffix, download string }{
		{"image/heic", ".heic", "image/heic"},
		{"image/heif", ".heif", "image/heif"},
		{"image/avif", ".avif", "image/avif"},
		{"image/bmp", ".bmp", "image/bmp"},
		{"image/tiff", ".tiff", "image/tiff"},
		{"image/tif", ".tif", "image/tiff"},
		{"image/jpeg", ".jpg", "image/jpeg"},
		{"text/tab-separated-values", ".tsv", "text/tab-separated-values"},
		{"text/rtf", ".rtf", "application/rtf"},
		{"application/rtf", ".rtf", "application/rtf"},
		{"audio/mpeg", ".mp3", "audio/mpeg"},
		{"audio/wav", ".wav", "audio/wav"},
		{"audio/webm", ".webm", "audio/webm"},
	} {
		t.Run(file.media, func(t *testing.T) {
			dir := t.TempDir()
			source := filepath.Join(dir, "default")
			svc := NewUploadsService(Options{
				DefaultConversationDataDir: func() string { return source },
				DataDir:                    func() string { return dir },
			})
			// A staged file can arrive with no suffix. Its media type survives the fork.
			payload := []byte("shared file " + file.media)
			response := postMultipartUpload(t, svc, "part-0", file.media+";name=part-0", payload)
			require.Equal(t, http.StatusCreated, response.Code)
			var upload UploadResult
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &upload))
			require.Equal(t, file.media, upload.MediaType)
			require.Equal(t, file.suffix, filepath.Ext(upload.Filename))

			messages := []types.StoredMessage{{ID: "message", Role: "user", AttachmentFilenames: []string{upload.Filename}}}
			require.NoError(t, ForkUploads(source, filepath.Join(dir, "conversations", "branch"), messages))
			for _, id := range []string{"default", "branch"} {
				meta := svc.GetAttachmentMetadata(upload.Filename, id, "document")
				require.Equal(t, file.media, meta.MediaType)
				require.Equal(t, "part-0", meta.OriginalFilename)
				require.Equal(t, upload.Kind, meta.Kind)
				download := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodGet, "/api/uploads/"+upload.Filename+"?conversationId="+id, nil)
				svc.HandleDownloadHTTP(download, request, upload.Filename)
				require.Equal(t, http.StatusOK, download.Code)
				require.Equal(t, payload, download.Body.Bytes())
				require.Equal(t, file.download, download.Header().Get("Content-Type"))
				data, kind, err := svc.ReadUpload(upload.Filename, id)
				require.NoError(t, err)
				require.Equal(t, payload, data)
				require.Equal(t, file.download, kind)
			}
		})
	}
}

func TestVoiceFilesKeepTheirRecordingFormat(t *testing.T) {
	for mime, suffix := range map[string]string{"audio/wav": ".wav", "audio/mpeg": ".mp3", "audio/mp4": ".m4a", "audio/ogg": ".ogg", "audio/webm": ".webm"} {
		t.Run(mime, func(t *testing.T) {
			dir := t.TempDir()
			svc := NewUploadsService(Options{DefaultConversationDataDir: func() string { return dir }})
			voice := []byte("voice")
			saved, err := svc.SaveAudioFromBuffer(voice, mime+";codecs=example", "default")
			require.NoError(t, err)
			pasted, err := svc.SaveAudio("data:"+mime+";base64,"+base64.StdEncoding.EncodeToString(voice), "default")
			require.NoError(t, err)
			parameterized, err := svc.SaveAudio("data:"+strings.ToUpper(mime)+";codecs=example;base64,"+base64.StdEncoding.EncodeToString(voice), "default")
			require.NoError(t, err)
			for _, name := range []string{saved, pasted, parameterized} {
				require.Equal(t, suffix, filepath.Ext(name))
				data, kind, err := svc.ReadUpload(name, "default")
				require.NoError(t, err)
				require.Equal(t, mime, kind)
				require.Equal(t, voice, data)
			}
		})
	}
}

func TestHTTPUploadDownloadLimitsAndGLB(t *testing.T) {
	dir := t.TempDir()
	svc := NewUploadsService(Options{
		DefaultConversationDataDir: func() string { return dir },
	})

	postMultipart := func(filename, mimeType string, content []byte) *httptest.ResponseRecorder {
		t.Helper()
		return postMultipartUpload(t, svc, filename, mimeType, content)
	}

	// Non-multipart request -> 400 No file uploaded.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/uploads", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	svc.HandleUploadHTTP(rr, req)
	require.Equal(t, http.StatusBadRequest, rr.Code)

	// Valid PDF upload -> 201 + metadata + inline download.
	rr = postMultipart("My report.pdf", "application/pdf", []byte("example"))
	require.Equal(t, http.StatusCreated, rr.Code)
	var upRes UploadResult
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &upRes))
	require.Equal(t, "My report.pdf", upRes.OriginalFilename)
	require.Equal(t, "application/pdf", upRes.MediaType)
	require.Equal(t, int64(7), upRes.Size)
	require.Equal(t, "document", upRes.Kind)
	require.Equal(t, upRes.Filename, upRes.StoredFilename)

	dlRR := httptest.NewRecorder()
	svc.HandleDownloadHTTP(dlRR, httptest.NewRequest(http.MethodGet, "/api/uploads/"+upRes.Filename, nil), upRes.Filename)
	require.Equal(t, http.StatusOK, dlRR.Code)
	require.Equal(t, "application/pdf", dlRR.Header().Get("Content-Type"))
	require.Equal(t, `inline; filename="`+upRes.Filename+`"`, dlRR.Header().Get("Content-Disposition"))
	require.Equal(t, "example", dlRR.Body.String())

	// Valid text/plain upload with charset parameter strips parameters like busboy/fastify-multipart.
	rr = postMultipart("notes.txt", "text/plain;charset=utf-8", []byte("hello world"))
	require.Equal(t, http.StatusCreated, rr.Code)
	var txtRes UploadResult
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &txtRes))
	require.Equal(t, "text/plain", txtRes.MediaType)
	require.Equal(t, "notes.txt", txtRes.OriginalFilename)
	require.Equal(t, "document", txtRes.Kind)
	txtMeta := svc.GetAttachmentMetadata(txtRes.StoredFilename, "default", "document")
	require.Equal(t, "text/plain", txtMeta.MediaType)

	// Missing upload download -> 404 empty body.
	dlRR = httptest.NewRecorder()
	svc.HandleDownloadHTTP(dlRR, httptest.NewRequest(http.MethodGet, "/api/uploads/missing.pdf", nil), "missing.pdf")
	require.Equal(t, http.StatusNotFound, dlRR.Code)
	require.Empty(t, dlRR.Body.Bytes())

	// Blocked executable / SVG / HTML -> 400.
	for _, blocked := range []string{"application/x-executable", "image/svg+xml", "text/html"} {
		rr = postMultipart("bad.bin", blocked, []byte("fake"))
		require.Equal(t, http.StatusBadRequest, rr.Code, "mime %s", blocked)
	}

	// Valid GLB accepted; corrupt GLB rejected.
	rr = postMultipart("horse.glb", "model/gltf-binary", makeMinimalValidGLB(t))
	require.Equal(t, http.StatusCreated, rr.Code)
	rr = postMultipart("bad.glb", "model/gltf-binary", []byte("corrupt glb data"))
	require.Equal(t, http.StatusBadRequest, rr.Code)

	// > 20 MiB upload -> exact 413 FST_REQ_FILE_TOO_LARGE envelope!
	oversized := make([]byte, MaxUploadBytes+1)
	rr = postMultipart("huge.pdf", "application/pdf", oversized)
	require.Equal(t, http.StatusRequestEntityTooLarge, rr.Code)
	var errBody map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errBody))
	require.Equal(t, map[string]any{
		"statusCode": float64(413),
		"message":    "FST_REQ_FILE_TOO_LARGE",
		"error":      "PayloadTooLargeException",
	}, errBody)
}

func TestUploadsRefuseUnknownAndPathLikeConversations(t *testing.T) {
	root := t.TempDir()
	svc := NewUploadsService(Options{
		DefaultConversationDataDir: func() string { return filepath.Join(root, "default") },
		DataDir:                    func() string { return root },
		ConversationExists:         func(id string) bool { return id == "known" || id == "job..1" },
	})

	for _, id := range []string{"unknown", "../outside", "a/b", ".", ".."} {
		_, err := svc.SaveFileFromBuffer([]byte("x"), "text/plain", id, "x.txt")
		var uErr *UploadError
		require.ErrorAs(t, err, &uErr, id)
		require.Equal(t, http.StatusNotFound, uErr.StatusCode)
	}
	require.NoDirExists(t, filepath.Join(root, "conversations"))

	// Dots inside an ID are valid.
	for _, id := range []string{"known", "job..1"} {
		name, err := svc.SaveFileFromBuffer([]byte("x"), "text/plain", id, "x.txt")
		require.NoError(t, err)
		require.NotEmpty(t, svc.GetPath(name, id))
		require.Empty(t, svc.GetPath(name, "known/../"+id))
	}
}

func TestImageUploadPathsUseOnlyValidatedMIMEExtensions(t *testing.T) {
	root := t.TempDir()
	svc := NewUploadsService(Options{DefaultConversationDataDir: func() string { return root }})
	for _, bad := range []string{"image/", "image/png/other", "image/png\\other", "image/.png", "image/png.ext", "image/html", "image/svg+xml", "image/png\x00"} {
		t.Run(bad, func(t *testing.T) {
			require.Error(t, ValidateUploadMimetype(bad))
			require.True(t, IsSafeFilename("generated."+ExtFromMimetype(bad)))
			dataURL := "data:" + bad + ";base64,eA=="
			require.False(t, IsImageDataURL(dataURL))
			_, err := svc.SaveImage(dataURL, "default")
			require.Error(t, err)
			_, err = svc.SaveFileFromBuffer([]byte("x"), bad, "default", "image")
			require.Error(t, err)
			_, err = svc.SaveFileFromReader(strings.NewReader("x"), bad, "default", "image", 128)
			require.Error(t, err)
		})
	}
	require.NoDirExists(t, svc.GetUploadsDir("default"))
	for _, img := range []string{"jpeg", "png", "avif", "tiff", "webp", "heic"} {
		dataURL := "data:image/" + img + ";base64,eA=="
		require.True(t, IsImageDataURL(dataURL))
		name, err := svc.SaveImage(dataURL, "default")
		require.NoError(t, err)
		require.True(t, IsImageFilename(name))
		require.Equal(t, svc.GetUploadsDir("default"), filepath.Dir(svc.GetPath(name, "default")))
	}
}

func TestImageMetadataRetriesFailuresButCachesSuccessfulBlankText(t *testing.T) {
	for _, failure := range []error{context.DeadlineExceeded, context.Canceled, exec.ErrNotFound, errors.New("output exceeded limit")} {
		t.Run(failure.Error(), func(t *testing.T) {
			root := t.TempDir()
			calls := 0
			opts := Options{DefaultConversationDataDir: func() string { return root }, RunTesseractFunc: func(context.Context, []byte) (string, error) {
				calls++
				if calls == 1 {
					return "partial", failure
				}
				return "  ", nil
			}}
			svc := NewUploadsService(opts)
			name, err := svc.SaveImage("data:image/png;base64,"+base64.StdEncoding.EncodeToString(makeTestPNG(t, 3, 2)), "default")
			require.NoError(t, err)
			for i := 0; i < 3; i++ {
				info, err := NewUploadsService(opts).ExtractImageInfo(context.Background(), name, "default")
				require.NoError(t, err)
				require.Equal(t, &ImageInfo{Width: 3, Height: 2, Format: "png"}, info)
			}
			require.Equal(t, 2, calls)
		})
	}
}

func TestLateOCRFailureCannotReplaceAnAlreadyCompletedResult(t *testing.T) {
	root := t.TempDir()
	started, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	opts := Options{DefaultConversationDataDir: func() string { return root }, RunTesseractFunc: func(ctx context.Context, _ []byte) (string, error) {
		close(started)
		select {
		case <-ctx.Done():
		case <-release:
		}
		return "partial", context.DeadlineExceeded
	}}
	first := NewUploadsService(opts)
	name, err := first.SaveImage("data:image/png;base64,"+base64.StdEncoding.EncodeToString(makeTestPNG(t, 3, 2)), "default")
	require.NoError(t, err)
	done := make(chan *ImageInfo, 1)
	go func() { info, _ := first.ExtractImageInfo(ctx, name, "default"); done <- info }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("recognizer did not start")
	}
	calls := 0
	opts.RunTesseractFunc = func(context.Context, []byte) (string, error) { calls++; return "available", nil }
	info, err := NewUploadsService(opts).ExtractImageInfo(ctx, name, "default")
	require.NoError(t, err)
	require.Equal(t, "available", info.Text)
	close(release)
	require.Equal(t, &ImageInfo{Width: 3, Height: 2, Format: "png"}, <-done)
	again, err := NewUploadsService(opts).ExtractImageInfo(ctx, name, "default")
	require.NoError(t, err)
	require.Equal(t, info, again)
	require.Equal(t, 1, calls)
}

func TestGLBCountsAgreeAcrossUploadAndReply(t *testing.T) {
	for literal, allowed := range map[string]bool{
		"3": true, "3.0": true, "3e0": true, "6000000.0": true,
		"3.5": false, "6000001": false, "-1": false, "0": false, "null": false, `"3"`: false,
	} {
		t.Run(literal, func(t *testing.T) {
			data := makeGLBWithCount(t, json.RawMessage(literal))
			uploadErr := ValidateUploadContent("model/gltf-binary", data)
			_, replyErr := ValidateReplyFile("object.glb", data)
			if allowed {
				require.NoError(t, uploadErr)
				require.NoError(t, replyErr)
			} else {
				require.Error(t, uploadErr)
				require.Error(t, replyErr)
			}
		})
	}
}

func TestStagedDocumentsKeepEmptyAndSingleBytePayloadsThroughFork(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "default")
	svc := NewUploadsService(Options{
		DefaultConversationDataDir: func() string { return source },
		DataDir:                    func() string { return dir },
	})

	// An accepted zero-byte document is distinct from a missing file.
	files := []struct {
		name, media string
		data        []byte
	}{
		{"empty.txt", "text/plain", []byte{}},
		{"ok.pdf", "application/pdf", []byte{1}},
	}
	var keys []string
	for _, file := range files {
		response := postMultipartUpload(t, svc, file.name, file.media, file.data)
		require.Equal(t, http.StatusCreated, response.Code)
		var upload UploadResult
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &upload))
		require.NotEmpty(t, upload.StoredFilename)
		require.Equal(t, int64(len(file.data)), upload.Size)
		keys = append(keys, upload.StoredFilename)
	}

	messages := []types.StoredMessage{{ID: "message", Role: "user", AttachmentFilenames: keys}}
	require.NoError(t, ForkUploads(source, filepath.Join(dir, "conversations", "branch"), messages))
	for _, id := range []string{"default", "branch"} {
		prompt := svc.BuildAttachmentContext(t.Context(), keys, id)
		for i, key := range keys {
			file := files[i]
			meta := svc.GetAttachmentMetadata(key, id, "document")
			require.Equal(t, file.name, meta.OriginalFilename)
			require.Equal(t, file.media, meta.MediaType)
			require.Equal(t, key, meta.StoredFilename)
			require.NotNil(t, meta.Size)
			require.Equal(t, int64(len(file.data)), *meta.Size)
			stored := svc.GetPath(key, id)
			require.NotEmpty(t, stored)
			require.Contains(t, prompt, stored)
			download := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/api/uploads/"+key+"?conversationId="+id, nil)
			svc.HandleDownloadHTTP(download, request, key)
			require.Equal(t, http.StatusOK, download.Code)
			require.Equal(t, file.media, download.Header().Get("Content-Type"))
			require.True(t, bytes.Equal(file.data, download.Body.Bytes()))
			if id == "default" {
				// The fork must preserve both bytes and metadata independently.
				require.NoError(t, os.Remove(stored))
				require.NoError(t, os.Remove(stored+".attachment.json"))
			}
		}
	}
}
