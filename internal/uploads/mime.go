package uploads

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/fibegg/fibe-agent-go/internal/types"
)

const (
	rasterImageSuffix = `(avif|bmp|gif|heic|heif|jpe?g|png|tiff?|webp)`

	// MaxUploadBytes matches Fastify multipart fileSize limit (20 MiB).
	MaxUploadBytes int64 = 20 * 1024 * 1024

	// DefaultConversationID matches ConversationManagerService's default conversation identifier.
	DefaultConversationID = "default"
)

// UploadError carries an HTTP status code and NestJS exception envelope metadata.
type UploadError struct {
	StatusCode int
	Message    string
	ErrorName  string
}

func (e *UploadError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// WriteError writes an UploadError as the exact NestJS GlobalHttpExceptionFilter JSON envelope.
func (e *UploadError) WriteJSON(w http.ResponseWriter) {
	status := e.StatusCode
	if status == 0 {
		status = http.StatusBadRequest
	}
	errName := e.ErrorName
	if errName == "" {
		switch status {
		case http.StatusBadRequest:
			errName = "BadRequestException"
		case http.StatusRequestEntityTooLarge:
			errName = "PayloadTooLargeException"
		case http.StatusNotFound:
			errName = "NotFoundException"
		default:
			errName = http.StatusText(status)
		}
	}
	payload, _ := json.Marshal(struct {
		StatusCode int    `json:"statusCode"`
		Message    string `json:"message"`
		Error      string `json:"error"`
	}{
		StatusCode: status,
		Message:    e.Message,
		Error:      errName,
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

var (
	audioMimes = map[string]struct{}{
		"audio/webm":             {},
		"audio/ogg":              {},
		"audio/mp4":              {},
		"audio/webm;codecs=opus": {},
		"audio/ogg;codecs=opus":  {},
	}

	allowedMimePrefixes = []string{
		"image/",
		"audio/",
		"text/",
		"model/gltf-binary",
		"application/pdf",
		"application/zip",
		"application/x-zip-compressed",
		"application/json",
		"application/vnd.ms-excel",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.",
		"application/msword",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.",
		"application/rtf",
	}

	blockedMimeSubstrings = []string{
		"application/x-msdownload",
		"application/x-msi",
		"application/x-executable",
		"application/x-sh",
		"application/x-shellscript",
		"application/javascript",
		"text/javascript",
		"application/x-bat",
		"application/x-csh",
		"application/vnd.microsoft.portable-executable",
		"text/html",
		"image/svg+xml",
		"application/xhtml+xml",
	}

	mimeToExt = map[string]string{
		"audio/webm":                   "webm",
		"audio/ogg":                    "ogg",
		"audio/mp4":                    "m4a",
		"audio/mpeg":                   "mp3",
		"audio/wav":                    "wav",
		"model/gltf-binary":            "glb",
		"application/pdf":              "pdf",
		"application/zip":              "zip",
		"application/x-zip-compressed": "zip",
		"application/json":             "json",
		"text/plain":                   "txt",
		"text/csv":                     "csv",
		"text/tab-separated-values":    "tsv",
		"text/rtf":                     "rtf",
		"text/markdown":                "md",
		"text/html":                    "html",
		"application/rtf":              "rtf",
		"application/msword":           "doc",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document": "docx",
		"application/vnd.ms-excel": "xls",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": "xlsx",
	}

	extToMime = map[string]string{
		"png":  "image/png",
		"jpg":  "image/jpeg",
		"jpeg": "image/jpeg",
		"gif":  "image/gif",
		"webp": "image/webp",
		"avif": "image/avif",
		"bmp":  "image/bmp",
		"heic": "image/heic",
		"heif": "image/heif",
		"tif":  "image/tiff",
		"tiff": "image/tiff",
		"webm": "audio/webm",
		"ogg":  "audio/ogg",
		"m4a":  "audio/mp4",
		"mp3":  "audio/mpeg",
		"wav":  "audio/wav",
		"glb":  "model/gltf-binary",
		"pdf":  "application/pdf",
		"zip":  "application/zip",
		"json": "application/json",
		"txt":  "text/plain",
		"csv":  "text/csv",
		"tsv":  "text/tab-separated-values",
		"md":   "text/markdown",
		"html": "text/html",
		"rtf":  "application/rtf",
		"doc":  "application/msword",
		"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"xls":  "application/vnd.ms-excel",
		"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	}

	imageSubtypeRE        = regexp.MustCompile(`^image/` + rasterImageSuffix + `$`)
	safeHeaderFilenameRe  = regexp.MustCompile(`[^\w.-]`)
	imageDataURLRe        = regexp.MustCompile(`^data:image/[A-Za-z0-9][A-Za-z0-9.+-]*;base64,([A-Za-z0-9+/]+={0,2})$`)
	genericDataURLRe      = regexp.MustCompile(`^data:([^;]+);base64,(.+)$`)
	ocrNativeImageRe      = regexp.MustCompile(`(?i)\.(jpe?g|png)$`)
	ocrConvertibleImageRe = regexp.MustCompile(`(?i)\.(avif|bmp|heic|heif|tiff?|webp)$`)
	promptImageFilenameRe = regexp.MustCompile(`(?i)\.` + rasterImageSuffix + `$`)
)

func normalizeMimetype(mimetype string) string {
	base := mimetype
	if idx := strings.IndexByte(base, ';'); idx >= 0 {
		base = base[:idx]
	}
	return strings.ToLower(strings.TrimSpace(base))
}

// IsActiveContentMimetype reports whether mimetype is HTML, XHTML, or SVG active web content.
func IsActiveContentMimetype(mimetype string) bool {
	norm := normalizeMimetype(mimetype)
	return norm == "text/html" || norm == "image/svg+xml" || norm == "application/xhtml+xml"
}

// IsAllowedMimetype reports whether mimetype passes the upload allowlist/blocklist.
func IsAllowedMimetype(mimetype string) bool {
	if strings.TrimSpace(mimetype) == "" {
		return false
	}
	normalized := normalizeMimetype(mimetype)
	for _, blocked := range blockedMimeSubstrings {
		if strings.Contains(normalized, blocked) {
			return false
		}
	}
	if _, ok := audioMimes[mimetype]; ok || strings.HasPrefix(normalized, "audio/") {
		return true
	}
	if strings.HasPrefix(normalized, "image/") {
		return imageSubtypeRE.MatchString(normalized)
	}
	if strings.HasPrefix(normalized, "text/") {
		return true
	}
	for _, prefix := range allowedMimePrefixes {
		if normalized == prefix || strings.HasPrefix(normalized, prefix) {
			return true
		}
	}
	return false
}

// ValidateUploadMimetype returns a 400 UploadError if mimetype is empty, blocked, or unsupported.
func ValidateUploadMimetype(mimetype string) error {
	if !IsAllowedMimetype(mimetype) {
		return &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "Unsupported or blocked file type",
			ErrorName:  "BadRequestException",
		}
	}
	return nil
}

// ValidateReplyAttachmentMimetype validates a reply attachment MIME type matching reply-files.ts.
func ValidateReplyAttachmentMimetype(mediaType string) error {
	if IsActiveContentMimetype(mediaType) {
		return &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "Active content is not supported",
			ErrorName:  "BadRequestException",
		}
	}
	return ValidateUploadMimetype(mediaType)
}

// ValidateGLB validates a self-contained GLB 2.0 binary using types.CheckGLB.
func ValidateGLB(data []byte) error {
	if err := types.CheckGLB(data); err != nil {
		return &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    err.Error(),
			ErrorName:  "BadRequestException",
		}
	}
	return nil
}

// ValidateUploadContent validates payload constraints for specific MIME types (such as GLB 2.0).
func ValidateUploadContent(mimetype string, data []byte) error {
	if normalizeMimetype(mimetype) == "model/gltf-binary" {
		return ValidateGLB(data)
	}
	return nil
}

// ValidateReplyFile checks filename-derived MIME type, active-content rejection,
// non-empty <= 20 MiB size cap, and GLB binary validation matching reply-files.ts.
func ValidateReplyFile(filename string, data []byte) (string, error) {
	mediaType := ContentTypeFromFilename(filename)
	if err := ValidateReplyAttachmentMimetype(mediaType); err != nil {
		return "", err
	}
	if len(data) == 0 || int64(len(data)) > MaxUploadBytes {
		return "", &UploadError{
			StatusCode: http.StatusBadRequest,
			Message:    "Expected a nonempty file up to 20 MiB",
			ErrorName:  "BadRequestException",
		}
	}
	if err := ValidateUploadContent(mediaType, data); err != nil {
		return "", err
	}
	return mediaType, nil
}

// ExtFromMimetype maps a MIME type to its stored file extension matching uploads-handler.ts.
func ExtFromMimetype(mimetype string) string {
	normalized := normalizeMimetype(mimetype)
	if exact, ok := mimeToExt[normalized]; ok {
		return exact
	}
	if strings.HasPrefix(normalized, "image/") {
		sub := strings.TrimPrefix(normalized, "image/")
		if sub == "jpeg" {
			return "jpg"
		}
		if imageSubtypeRE.MatchString(normalized) || sub == "svg+xml" {
			return sub
		}
		return "bin"
	}
	if strings.HasPrefix(normalized, "audio/") {
		return audioExtFromMime(normalized)
	}
	return "bin"
}

func audioExtFromMime(mime string) string {
	lower := normalizeMimetype(mime)
	if ext, ok := mimeToExt[lower]; ok && strings.HasPrefix(lower, "audio/") {
		return ext
	}
	if strings.Contains(lower, "webm") {
		return "webm"
	}
	if strings.Contains(lower, "ogg") {
		return "ogg"
	}
	if strings.Contains(lower, "mp4") {
		return "m4a"
	}
	return "webm"
}

// ContentTypeFromFilename maps a filename's lowercase extension to its HTTP Content-Type.
func ContentTypeFromFilename(filename string) string {
	lower := strings.ToLower(filename)
	idx := strings.LastIndexByte(lower, '.')
	var ext string
	if idx >= 0 && idx+1 < len(lower) {
		ext = lower[idx+1:]
	} else if idx < 0 {
		ext = lower
	}
	if mime, ok := extToMime[ext]; ok {
		return mime
	}
	return "application/octet-stream"
}

// SafeHeaderFilename sanitizes filename for Content-Disposition header parameters.
func SafeHeaderFilename(filename string) string {
	return safeHeaderFilenameRe.ReplaceAllString(filename, "_")
}

// IsSafeFilename reports whether filename is a single non-empty path segment without traversal.
func IsSafeFilename(filename string) bool {
	return len(filename) > 0 &&
		!strings.Contains(filename, "..") &&
		!strings.ContainsRune(filename, '/') &&
		!strings.ContainsRune(filename, '\\') &&
		!strings.ContainsRune(filename, '\x00')
}

// IsImageDataURL accepts a supported raster image with a nonempty base64 payload.
func IsImageDataURL(value string) bool {
	m := imageDataURLRe.FindStringSubmatch(value)
	if m == nil || !imageSubtypeRE.MatchString(normalizeMimetype(value[len("data:"):])) {
		return false
	}
	payload := m[1]
	if len(payload)%4 == 1 {
		return false
	}
	if strings.HasSuffix(payload, "=") && len(payload)%4 != 0 {
		return false
	}
	var decoded []byte
	var err error
	if len(payload)%4 == 0 {
		decoded, err = base64.StdEncoding.DecodeString(payload)
	} else {
		decoded, err = base64.RawStdEncoding.DecodeString(payload)
	}
	return err == nil && len(decoded) > 0
}

// SupportsImageOCR reports whether filename is a native or convertible OCR image format.
func SupportsImageOCR(filename string) bool {
	return ocrNativeImageRe.MatchString(filename) || ocrConvertibleImageRe.MatchString(filename)
}

// IsImageFilename reports whether filename is recognized as an image visual reference for prompts.
func IsImageFilename(filename string) bool {
	return promptImageFilenameRe.MatchString(filename)
}

func isNativeOCRImage(filename string) bool {
	return ocrNativeImageRe.MatchString(filename)
}

func isConvertibleOCRImage(filename string) bool {
	return ocrConvertibleImageRe.MatchString(filename)
}

func extractOriginalBasename(raw, fallback string) string {
	if raw == "" {
		return fallback
	}
	// Match JS: originalFilename?.split(/[\\/]/).pop() || filename
	lastSlash := strings.LastIndexAny(raw, `/\`)
	base := raw
	if lastSlash >= 0 {
		base = raw[lastSlash+1:]
	}
	if base == "" {
		return fallback
	}
	return base
}

func errTooLarge() *UploadError {
	return &UploadError{
		StatusCode: http.StatusRequestEntityTooLarge,
		Message:    "FST_REQ_FILE_TOO_LARGE",
		ErrorName:  "PayloadTooLargeException",
	}
}

func errNoFileUploaded() *UploadError {
	return &UploadError{
		StatusCode: http.StatusBadRequest,
		Message:    "No file uploaded",
		ErrorName:  "BadRequestException",
	}
}

func fmtKind(mimetype string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(mimetype)), "image/") {
		return "image"
	}
	return "document"
}

func decodeBase64Flexible(s string) ([]byte, error) {
	cleaned := strings.TrimSpace(s)
	if data, err := base64.StdEncoding.DecodeString(cleaned); err == nil {
		return data, nil
	}
	if data, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(cleaned, "=")); err == nil {
		return data, nil
	}
	return nil, fmt.Errorf("invalid base64 payload")
}
