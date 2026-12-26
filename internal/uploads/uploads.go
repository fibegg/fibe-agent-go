package uploads

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/types"
)

var uploadsLogger = logger.New("UploadsService")

// Options configures an UploadsService instance.
type Options struct {
	// DefaultConversationDataDir returns <dataDir>/<sanitizedAgentId>.
	DefaultConversationDataDir func() string
	// ConversationDataDir resolves a conversation ID's data dir (optional).
	// When nil, all conversations resolve to DefaultConversationDataDir unless
	// DataDir is provided (in which case non-"default" IDs resolve to <DataDir>/conversations/<id>).
	ConversationDataDir func(conversationID string) string
	// ConversationExists reports whether a conversation ID is registered (optional).
	ConversationExists func(conversationID string) bool
	// DataDir is the root DATA_DIR (used only when ConversationDataDir is nil and conversationID != "default").
	DataDir func() string

	OCRConversionMaxBytes       func() int64
	OCRConversionMaxOutputBytes func() int64
	OCRConversionTimeout        time.Duration
	OCRExecTimeout              time.Duration
	OCRMaxTextBytes             int

	// Optional overrides for testing/custom binary integration.
	ConvertImageFunc func(ctx context.Context, input []byte, maxOutputBytes int64) ([]byte, error)
	RunTesseractFunc func(ctx context.Context, imgBytes []byte) (string, error)
}

// UploadResult matches the JSON payload returned by POST /api/uploads.
type UploadResult struct {
	Filename         string `json:"filename"`
	StoredFilename   string `json:"storedFilename"`
	OriginalFilename string `json:"originalFilename"`
	MediaType        string `json:"mediaType,omitempty"`
	Size             int64  `json:"size"`
	Kind             string `json:"kind"`
}

// UploadsService manages per-conversation uploaded files, sidecar metadata,
// pure-Go image dimensions, ImageMagick conversion, and Tesseract OCR.
type UploadsService struct {
	opts Options
}

// NewUploadsService creates a configured UploadsService.
func NewUploadsService(opts Options) *UploadsService {
	if opts.OCRConversionTimeout <= 0 {
		opts.OCRConversionTimeout = DefaultOCRConversionTimeout
	}
	if opts.OCRExecTimeout <= 0 {
		opts.OCRExecTimeout = DefaultOCRExecTimeout
	}
	if opts.OCRMaxTextBytes <= 0 {
		opts.OCRMaxTextBytes = DefaultOCRMaxTextBytes
	}
	return &UploadsService{opts: opts}
}

func (s *UploadsService) conversationDataDir(conversationID string) string {
	id := strings.TrimSpace(conversationID)
	if id == "" || id == DefaultConversationID {
		if s.opts.DefaultConversationDataDir != nil {
			return s.opts.DefaultConversationDataDir()
		}
		if s.opts.ConversationDataDir != nil {
			return s.opts.ConversationDataDir(DefaultConversationID)
		}
		return ""
	}
	if s.opts.ConversationDataDir != nil {
		return s.opts.ConversationDataDir(id)
	}
	if s.opts.DataDir != nil {
		if root := s.opts.DataDir(); root != "" {
			return filepath.Join(root, "conversations", id)
		}
	}
	if s.opts.DefaultConversationDataDir != nil {
		return s.opts.DefaultConversationDataDir()
	}
	return ""
}

func (s *UploadsService) ocrMaxInputBytes() int64 {
	if s.opts.OCRConversionMaxBytes != nil {
		if v := s.opts.OCRConversionMaxBytes(); v > 0 {
			return v
		}
	}
	return DefaultOCRConversionMaxBytes
}

func (s *UploadsService) ocrMaxOutputBytes() int64 {
	if s.opts.OCRConversionMaxOutputBytes != nil {
		if v := s.opts.OCRConversionMaxOutputBytes(); v > 0 {
			return v
		}
	}
	return DefaultOCRConversionMaxOutputBytes
}

// GetUploadsDir returns <convDir(conversationId)>/uploads.
func (s *UploadsService) GetUploadsDir(conversationID string) string {
	return filepath.Join(s.conversationDataDir(conversationID), "uploads")
}

// safeConversationID reports whether id names one directory and nothing else.
func safeConversationID(id string) bool {
	return id != "." && id != ".." && !strings.ContainsAny(id, `/\`)
}

func (s *UploadsService) ensureUploadsDir(conversationID string) (string, error) {
	id := strings.TrimSpace(conversationID)
	if id != "" && id != DefaultConversationID &&
		(!safeConversationID(id) || (s.opts.ConversationExists != nil && !s.opts.ConversationExists(id))) {
		return "", &UploadError{
			StatusCode: http.StatusNotFound,
			Message:    "Conversation not found. Reload and try again.",
			ErrorName:  "Not Found",
		}
	}
	dir := s.GetUploadsDir(conversationID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// GetPath returns the full path to filename if it is safe and exists as a regular file, else "".
func (s *UploadsService) GetPath(filename, conversationID string) string {
	if !IsSafeFilename(filename) || !safeConversationID(strings.TrimSpace(conversationID)) {
		return ""
	}
	p := filepath.Join(s.GetUploadsDir(conversationID), filename)
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() {
		return ""
	}
	return p
}

// ReadUpload reads an uploaded file and returns its bytes and derived Content-Type.
func (s *UploadsService) ReadUpload(filename, conversationID string) ([]byte, string, error) {
	p := s.GetPath(filename, conversationID)
	if p == "" {
		return nil, "", os.ErrNotExist
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, "", err
	}
	return data, ContentTypeFromFilename(filename), nil
}

// OpenUpload opens an uploaded file for streaming reads (caller must close the returned *os.File).
func (s *UploadsService) OpenUpload(filename, conversationID string) (*os.File, os.FileInfo, string, error) {
	p := s.GetPath(filename, conversationID)
	if p == "" {
		return nil, nil, "", os.ErrNotExist
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, nil, "", err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, "", os.ErrNotExist
	}
	return f, st, ContentTypeFromFilename(filename), nil
}

// SaveImage decodes a base64 data:image/... URL and persists <uuid>.<ext> (no .attachment.json sidecar).
// If dataURL does not start with "data:", returns dataURL unchanged (matching uploads.service.ts).
func (s *UploadsService) SaveImage(dataURL, conversationID string) (string, error) {
	if !strings.HasPrefix(dataURL, "data:") {
		return dataURL, nil
	}
	m := genericDataURLRe.FindStringSubmatch(dataURL)
	if m == nil || !imageSubtypeRE.MatchString(normalizeMimetype(m[1])) {
		return "", &UploadError{StatusCode: http.StatusBadRequest, Message: "Unsupported image type", ErrorName: "BadRequestException"}
	}
	dir, err := s.ensureUploadsDir(conversationID)
	if err != nil {
		return "", err
	}
	ext := ExtFromMimetype(m[1])
	rawB64 := m[2]
	buf, err := decodeBase64Flexible(rawB64)
	if err != nil {
		return "", err
	}
	return writeRandomFile(dir, ext, buf)
}

// SaveAudio decodes a base64 data:audio/... URL and persists <uuid>.<ext>.
func (s *UploadsService) SaveAudio(dataURL, conversationID string) (string, error) {
	dir, err := s.ensureUploadsDir(conversationID)
	if err != nil {
		return "", err
	}
	mimeStr := "audio/webm"
	rawB64 := dataURL
	if m := genericDataURLRe.FindStringSubmatch(dataURL); m != nil {
		mimeStr = m[1]
		rawB64 = m[2]
	} else if idx := strings.Index(dataURL, ";base64,"); idx >= 0 {
		rawB64 = dataURL[idx+len(";base64,"):]
	}
	buf, err := decodeBase64Flexible(rawB64)
	if err != nil {
		return "", err
	}
	return writeRandomFile(dir, audioExtFromMime(mimeStr), buf)
}

// SaveAudioFromBuffer persists audio bytes with the extension mapped from mimeType.
func (s *UploadsService) SaveAudioFromBuffer(buf []byte, mimeType, conversationID string) (string, error) {
	dir, err := s.ensureUploadsDir(conversationID)
	if err != nil {
		return "", err
	}
	return writeRandomFile(dir, audioExtFromMime(mimeType), buf)
}

// SaveFileFromBuffer persists buffer and its <filename>.attachment.json sidecar.
func (s *UploadsService) SaveFileFromBuffer(buf []byte, mimetype, conversationID, originalFilename string) (string, error) {
	if err := ValidateUploadMimetype(mimetype); err != nil {
		return "", err
	}
	dir, err := s.ensureUploadsDir(conversationID)
	if err != nil {
		return "", err
	}
	ext := ExtFromMimetype(mimetype)
	filename, err := writeRandomFile(dir, ext, buf)
	if err != nil {
		return "", err
	}
	size := int64(len(buf))
	meta := types.AttachmentMetadata{
		StoredFilename:   filename,
		OriginalFilename: extractOriginalBasename(originalFilename, filename),
		MediaType:        mimetype,
		Size:             &size,
		Kind:             fmtKind(mimetype),
	}
	if err := writeAttachmentSidecar(dir, filename, meta); err != nil {
		return "", err
	}
	return filename, nil
}

// SaveFileFromReader streams an uploaded file to disk with a strict maxBytes cap
// (defaulting to MaxUploadBytes = 20 MiB), validates MIME type and GLB binaries,
// and writes <filename>.attachment.json.
func (s *UploadsService) SaveFileFromReader(
	r io.Reader,
	mimetype string,
	conversationID string,
	originalFilename string,
	maxBytes int64,
) (UploadResult, error) {
	if maxBytes <= 0 {
		maxBytes = MaxUploadBytes
	}
	if mimetype == "" {
		mimetype = "application/octet-stream"
	}
	if err := ValidateUploadMimetype(mimetype); err != nil {
		return UploadResult{}, err
	}

	dir, err := s.ensureUploadsDir(conversationID)
	if err != nil {
		return UploadResult{}, err
	}

	ext := ExtFromMimetype(mimetype)
	filename := fmt.Sprintf("%s.%s", uuid.NewString(), ext)
	tmpPath := filepath.Join(dir, "."+filename+".tmp")
	finalPath := filepath.Join(dir, filename)

	tmpFile, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return UploadResult{}, err
	}
	cleanupTmp := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	limited := io.LimitReader(r, maxBytes+1)
	buf := make([]byte, 32*1024)
	written, copyErr := io.CopyBuffer(tmpFile, limited, buf)
	if copyErr != nil {
		cleanupTmp()
		return UploadResult{}, copyErr
	}
	if written > maxBytes {
		cleanupTmp()
		return UploadResult{}, errTooLarge()
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return UploadResult{}, err
	}

	// Validate GLB 2.0 binaries before publishing the file.
	if normalizeMimetype(mimetype) == "model/gltf-binary" {
		raw, err := os.ReadFile(tmpPath)
		if err != nil {
			_ = os.Remove(tmpPath)
			return UploadResult{}, err
		}
		if err := ValidateGLB(raw); err != nil {
			_ = os.Remove(tmpPath)
			return UploadResult{}, err
		}
	}

	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return UploadResult{}, err
	}

	origName := extractOriginalBasename(originalFilename, filename)
	kind := fmtKind(mimetype)
	size := written
	meta := types.AttachmentMetadata{
		StoredFilename:   filename,
		OriginalFilename: origName,
		MediaType:        mimetype,
		Size:             &size,
		Kind:             kind,
	}
	if err := writeAttachmentSidecar(dir, filename, meta); err != nil {
		_ = os.Remove(finalPath)
		return UploadResult{}, err
	}

	return UploadResult{
		Filename:         filename,
		StoredFilename:   filename,
		OriginalFilename: origName,
		MediaType:        mimetype,
		Size:             written,
		Kind:             kind,
	}, nil
}

// GetAttachmentMetadata reads <path>.attachment.json if present and valid,
// otherwise falls back to {StoredFilename: filename, OriginalFilename: filename, Kind: defaultKind}.
func (s *UploadsService) GetAttachmentMetadata(filename, conversationID, defaultKind string) types.AttachmentMetadata {
	if defaultKind == "" {
		defaultKind = "document"
	}
	if p := s.GetPath(filename, conversationID); p != "" {
		if raw, err := os.ReadFile(p + ".attachment.json"); err == nil {
			var meta types.AttachmentMetadata
			if err := json.Unmarshal(raw, &meta); err == nil {
				if meta.StoredFilename == filename && meta.OriginalFilename != "" {
					return meta
				}
			}
		}
	}
	return types.AttachmentMetadata{
		StoredFilename:   filename,
		OriginalFilename: filename,
		Kind:             defaultKind,
	}
}

// ToDataURL encodes an uploaded file as a base64 data:<mime>;base64,<payload> string.
func (s *UploadsService) ToDataURL(filename, conversationID string) (string, error) {
	data, ct, err := s.ReadUpload(filename, conversationID)
	if err != nil {
		return "", err
	}
	meta := s.GetAttachmentMetadata(filename, conversationID, "document")
	if meta.MediaType != "" {
		ct = meta.MediaType
	}
	return "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

// SupportsImageOCR reports whether filename supports OCR/dimension extraction.
func (s *UploadsService) SupportsImageOCR(filename string) bool {
	return SupportsImageOCR(filename)
}

type cachedImageInfo struct {
	ImageInfo
	OCRComplete bool `json:"ocrComplete"`
}

// Publish only complete OCR results. A failed or cancelled reader must not
// replace another reader's completed text. Do not recreate an erased folder.
func cacheImageInfo(metaPath string, info ImageInfo) {
	data, err := json.Marshal(cachedImageInfo{ImageInfo: info, OCRComplete: true})
	if err != nil {
		return
	}
	file, err := os.CreateTemp(filepath.Dir(metaPath), ".ocr-*")
	if err != nil {
		return
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if closeErr := file.Close(); err == nil && closeErr == nil {
		_ = os.Rename(file.Name(), metaPath)
	}
}

// ExtractImageInfo returns cached or freshly extracted dimensions + OCR text for filename.
// Returns (nil, nil) if the file does not exist, does not support OCR, exceeds conversion caps,
// or cannot be decoded/converted. Gracefully degrades when ImageMagick or Tesseract is absent.
func (s *UploadsService) ExtractImageInfo(ctx context.Context, filename, conversationID string) (*ImageInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	p := s.GetPath(filename, conversationID)
	if p == "" {
		return nil, nil
	}
	if !SupportsImageOCR(filename) {
		return nil, nil
	}

	metaPath := p + ".meta.json"
	if raw, err := os.ReadFile(metaPath); err == nil {
		var cached cachedImageInfo
		if err := json.Unmarshal(raw, &cached); err != nil {
			uploadsLogger.Warn("Failed to read cached metadata for " + filename)
		} else if cached.OCRComplete || cached.Text != "" {
			return &cached.ImageInfo, nil
		}
	}

	ocrBuf, fallbackRaw, err := s.prepareImageForOCR(ctx, filename, p)
	if err != nil {
		uploadsLogger.Warn("Failed to convert image for OCR for "+filename, map[string]any{"error": err.Error()})
		return nil, nil
	}
	if len(ocrBuf) == 0 && len(fallbackRaw) == 0 {
		return nil, nil
	}

	// If ImageMagick was unavailable for a convertible format (e.g. WebP) but we have raw bytes,
	// attempt pure-Go dimension extraction so dimensions still work without external tools.
	if len(ocrBuf) == 0 && len(fallbackRaw) > 0 {
		w, h, format, dimErr := ExtractImageDimensions(fallbackRaw)
		if dimErr != nil {
			return nil, nil
		}
		info := &ImageInfo{
			Text:   "",
			Width:  w,
			Height: h,
			Format: format,
		}
		return info, nil
	}

	w, h, format, dimErr := ExtractImageDimensions(ocrBuf)
	if dimErr != nil {
		uploadsLogger.Warn("Failed to extract image info for "+filename, map[string]any{"error": dimErr.Error()})
		return nil, nil
	}

	var ocrText string
	var ocrErr error
	if s.opts.RunTesseractFunc != nil {
		ocrText, ocrErr = s.opts.RunTesseractFunc(ctx, ocrBuf)
	} else {
		ocrText, ocrErr = RunTesseractOCR(ctx, ocrBuf, s.opts.OCRMaxTextBytes, s.opts.OCRExecTimeout)
	}
	if ocrErr != nil {
		if errors.Is(ocrErr, exec.ErrNotFound) {
			uploadsLogger.Warn("tesseract binary not found; degrading to dimension-only image metadata for " + filename)
		} else {
			uploadsLogger.Warn("OCR failed for "+filename+"; keeping image dimensions", map[string]any{"error": ocrErr.Error()})
		}
		ocrText = ""
	}

	info := &ImageInfo{
		Text:   strings.TrimSpace(ocrText),
		Width:  w,
		Height: h,
		Format: format,
	}
	if ocrErr == nil && ctx.Err() == nil {
		cacheImageInfo(metaPath, *info)
	}
	return info, nil
}

func (s *UploadsService) prepareImageForOCR(ctx context.Context, filename, filePath string) (ocrBuf []byte, fallbackRaw []byte, err error) {
	if isNativeOCRImage(filename) {
		raw, readErr := os.ReadFile(filePath)
		if readErr != nil {
			return nil, nil, readErr
		}
		return raw, nil, nil
	}
	if !isConvertibleOCRImage(filename) {
		return nil, nil, nil
	}

	st, statErr := os.Stat(filePath)
	if statErr != nil {
		return nil, nil, statErr
	}
	if st.Size() > s.ocrMaxInputBytes() {
		return nil, nil, nil
	}

	raw, readErr := os.ReadFile(filePath)
	if readErr != nil {
		return nil, nil, readErr
	}

	maxOut := s.ocrMaxOutputBytes()
	var converted []byte
	var convErr error
	if s.opts.ConvertImageFunc != nil {
		converted, convErr = s.opts.ConvertImageFunc(ctx, raw, maxOut)
	} else {
		converted, convErr = ConvertImageToPNG(ctx, raw, maxOut, s.opts.OCRConversionTimeout)
	}
	if convErr != nil {
		if errors.Is(convErr, exec.ErrNotFound) {
			uploadsLogger.Warn("ImageMagick not found; skipping conversion for " + filename)
			return nil, raw, nil
		}
		return nil, nil, convErr
	}
	if int64(len(converted)) > maxOut {
		return nil, nil, ErrOutputLimitExceeded
	}
	return converted, nil, nil
}

// ResolvePromptAttachments builds the exact image, voice, and attachment prompt context blocks
// matching apps/api/src/app/orchestrator/chat-prompt-context.service.ts.
func (s *UploadsService) ResolvePromptAttachments(
	ctx context.Context,
	imageFilenames []string,
	audioFilename string,
	attachmentFilenames []string,
	conversationID string,
) (imageContext, voiceContext, attachmentContext string) {
	imageContext = s.BuildImageContext(ctx, imageFilenames, conversationID)
	voiceContext = s.BuildVoiceContext(audioFilename, conversationID)
	attachmentContext = s.BuildAttachmentContext(ctx, attachmentFilenames, conversationID)
	return imageContext, voiceContext, attachmentContext
}

// BuildImageContext formats attached images with local paths, dimensions, and OCR text.
func (s *UploadsService) BuildImageContext(ctx context.Context, imageFilenames []string, conversationID string) string {
	if len(imageFilenames) == 0 {
		return ""
	}
	var entries []string
	for _, f := range imageFilenames {
		p := s.GetPath(f, conversationID)
		if p == "" {
			continue
		}
		var b strings.Builder
		b.WriteString("- ")
		b.WriteString(p)
		b.WriteByte('\n')

		if !SupportsImageOCR(f) {
			b.WriteString("  OCR: unavailable for this image format; visual reference only.\n")
			entries = append(entries, b.String())
			continue
		}

		info, _ := s.ExtractImageInfo(ctx, f, conversationID)
		if info != nil {
			if meta := formatImageMeta(info); meta != "" {
				b.WriteString("  Metadata: ")
				b.WriteString(meta)
				b.WriteByte('\n')
			}
			if info.Text != "" {
				b.WriteString("  Extracted Text:\n  ---\n  ")
				b.WriteString(strings.ReplaceAll(info.Text, "\n", "\n  "))
				b.WriteString("\n  ---\n")
			}
		} else {
			b.WriteString("  OCR: unavailable; visual reference only.\n")
		}
		entries = append(entries, b.String())
	}
	if len(entries) == 0 {
		return ""
	}
	return fmt.Sprintf(
		"\n\nThe user attached %d image(s). Use these as visual reference material for the request. Full paths and extracted local data:\n%s\n",
		len(entries),
		strings.Join(entries, "\n"),
	)
}

// BuildVoiceContext formats an attached voice recording path.
func (s *UploadsService) BuildVoiceContext(audioFilename, conversationID string) string {
	if audioFilename == "" {
		return ""
	}
	p := s.GetPath(audioFilename, conversationID)
	if p == "" {
		return ""
	}
	return fmt.Sprintf("\n\nThe user attached a voice recording. File path: %s\n\n", p)
}

// BuildAttachmentContext formats attached files (and image visual references) matching chat-prompt-context.service.ts.
func (s *UploadsService) BuildAttachmentContext(ctx context.Context, attachmentFilenames []string, conversationID string) string {
	if len(attachmentFilenames) == 0 {
		return ""
	}
	var entries []string
	for _, filename := range attachmentFilenames {
		p := s.GetPath(filename, conversationID)
		if p == "" {
			continue
		}
		if !IsImageFilename(filename) {
			entries = append(entries, "- "+p)
			continue
		}
		var b strings.Builder
		b.WriteString("- ")
		b.WriteString(p)
		b.WriteString("\n  Type: image visual reference. Inspect this file when visual details matter.")
		if !SupportsImageOCR(filename) {
			b.WriteString("\n  OCR: unavailable for this image format; visual reference only.")
			entries = append(entries, b.String())
			continue
		}
		info, _ := s.ExtractImageInfo(ctx, filename, conversationID)
		if info != nil {
			if meta := formatImageMeta(info); meta != "" {
				b.WriteString("\n  Metadata: ")
				b.WriteString(meta)
			}
			if info.Text != "" {
				b.WriteString("\n  Extracted Text:\n  ---\n  ")
				b.WriteString(strings.ReplaceAll(info.Text, "\n", "\n  "))
				b.WriteString("\n  ---")
			}
		} else {
			b.WriteString("\n  OCR: unavailable; visual reference only.")
		}
		entries = append(entries, b.String())
	}
	if len(entries) == 0 {
		return ""
	}
	return fmt.Sprintf(
		"\n\nThe user attached %d file(s). Use them as request context. Image files are visual references, not missing prompt artefacts. Full paths:\n%s\n\n",
		len(entries),
		strings.Join(entries, "\n"),
	)
}

// ForkUploads copies only upload files (and .attachment.json sidecars) referenced in messages
// from sourceDir/uploads into destDir/uploads (mode 0700), matching fork-uploads.ts.
func ForkUploads(sourceDir, destDir string, messages []types.StoredMessage) error {
	names := make(map[string]struct{})
	for _, row := range messages {
		for _, u := range row.ImageURLs {
			if u != "" {
				names[u] = struct{}{}
			}
		}
		for _, f := range row.AttachmentFilenames {
			if f != "" {
				names[f] = struct{}{}
			}
		}
		for _, att := range row.Attachments {
			if att.StoredFilename != "" {
				names[att.StoredFilename] = struct{}{}
			}
		}
	}
	if len(names) == 0 {
		return nil
	}

	fromDir := filepath.Join(sourceDir, "uploads")
	toDir := filepath.Join(destDir, "uploads")
	st, err := os.Lstat(fromDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !st.IsDir() {
		return nil
	}

	if err := os.MkdirAll(toDir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(toDir, 0o700)

	for name := range names {
		if !IsSafeFilename(name) {
			continue
		}
		for _, file := range []string{name, name + ".attachment.json"} {
			srcPath := filepath.Join(fromDir, file)
			srcStat, err := os.Lstat(srcPath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return err
			}
			if !srcStat.Mode().IsRegular() {
				continue
			}
			if err := copyFileExclusive(srcPath, filepath.Join(toDir, file)); err != nil {
				return err
			}
		}
	}
	return nil
}

// HandleUploadHTTP implements POST /api/uploads?conversationId=<opt>.
func (s *UploadsService) HandleUploadHTTP(w http.ResponseWriter, r *http.Request) {
	conversationID := r.URL.Query().Get("conversationId")
	if conversationID == "" {
		conversationID = DefaultConversationID
	}

	ct := r.Header.Get("Content-Type")
	if !strings.Contains(strings.ToLower(ct), "multipart/form-data") {
		errNoFileUploaded().WriteJSON(w)
		return
	}
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil || !strings.EqualFold(mediaType, "multipart/form-data") || params["boundary"] == "" {
		errNoFileUploaded().WriteJSON(w)
		return
	}

	mr := multipart.NewReader(r.Body, params["boundary"])
	var filePart *multipart.Part
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			errNoFileUploaded().WriteJSON(w)
			return
		}
		if part.FileName() != "" || part.Header.Get("Content-Type") != "" {
			filePart = part
			break
		}
		_ = part.Close()
	}
	if filePart == nil {
		errNoFileUploaded().WriteJSON(w)
		return
	}
	defer func() { _ = filePart.Close() }()

	partMime := normalizeMimetype(filePart.Header.Get("Content-Type"))
	if partMime == "" {
		partMime = "application/octet-stream"
	}

	result, err := s.SaveFileFromReader(filePart, partMime, conversationID, filePart.FileName(), MaxUploadBytes)
	if err != nil {
		var uErr *UploadError
		if errors.As(err, &uErr) {
			uErr.WriteJSON(w)
			return
		}
		(&UploadError{
			StatusCode: http.StatusInternalServerError,
			Message:    "Internal server error",
			ErrorName:  "Internal Server Error",
		}).WriteJSON(w)
		return
	}

	payload, _ := json.Marshal(result)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(payload)
}

// HandleDownloadHTTP implements GET /api/uploads/:filename?conversationId=<opt>.
func (s *UploadsService) HandleDownloadHTTP(w http.ResponseWriter, r *http.Request, filename string) {
	conversationID := r.URL.Query().Get("conversationId")
	if conversationID == "" {
		conversationID = DefaultConversationID
	}

	f, _, contentType, err := s.OpenUpload(filename, conversationID)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer func() { _ = f.Close() }()

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s"`, SafeHeaderFilename(filename)))
	w.WriteHeader(http.StatusOK)
	buf := make([]byte, 32*1024)
	_, _ = io.CopyBuffer(w, f, buf)
}

func formatImageMeta(info *ImageInfo) string {
	var parts []string
	if info.Width > 0 && info.Height > 0 {
		parts = append(parts, fmt.Sprintf("%dx%d pixels", info.Width, info.Height))
	}
	if info.Format != "" {
		parts = append(parts, info.Format)
	}
	return strings.Join(parts, " ")
}

func writeRandomFile(dir, ext string, data []byte) (string, error) {
	filename := fmt.Sprintf("%s.%s", uuid.NewString(), ext)
	if err := os.WriteFile(filepath.Join(dir, filename), data, 0o644); err != nil {
		return "", err
	}
	return filename, nil
}

func writeAttachmentSidecar(dir, filename string, meta types.AttachmentMetadata) error {
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, filename+".attachment.json"), raw, 0o644)
}

func copyFileExclusive(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	buf := make([]byte, 32*1024)
	_, copyErr := io.CopyBuffer(out, in, buf)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(dst)
		return closeErr
	}
	return nil
}
