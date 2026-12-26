package security

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// MaxParamLength matches Fastify routerOptions.maxParamLength in http-adapter.ts.
const MaxParamLength = 128

var requestStatePathRe = regexp.MustCompile(`^/api/conversations/([^/?]+)/requests/([^/?]+)/?$`)

// ValidateRawRequestURL checks rawURI's path portion for invalid percent-encoding
// or invalid UTF-8 decoded bytes, matching Fastify's onBadUrl 400 error.
func ValidateRawRequestURL(rawURI string) error {
	pathPart := stripQueryAndFragment(rawURI)
	if err := validatePercentEncodedUTF8(pathPart); err != nil {
		return &HTTPError{
			StatusCode: http.StatusBadRequest,
			Message:    "Invalid URL",
			ErrorName:  "BadRequestException",
		}
	}
	return nil
}

// ValidatePathParam checks that a decoded route parameter does not exceed MaxParamLength (128).
// Returns a 400 BadRequestException error if invalid (NUL byte) or exceeding MaxParamLength.
func ValidatePathParam(val string) error {
	if strings.ContainsRune(val, '\x00') {
		return &HTTPError{
			StatusCode: http.StatusBadRequest,
			Message:    "Invalid URL",
			ErrorName:  "BadRequestException",
		}
	}
	if utf16Len(val) > MaxParamLength {
		return &HTTPError{
			StatusCode: http.StatusBadRequest,
			Message:    "URL parameter too long",
			ErrorName:  "BadRequestException",
		}
	}
	return nil
}

// IsOverlengthRequestStatePath matches http-adapter.ts isOverlengthRequestStatePath:
// returns true when the path is /api/conversations/:convId/requests/:reqId[/] with
// len(decode(convId)) <= 128 and len(decode(reqId)) > 128.
func IsOverlengthRequestStatePath(rawURL string) bool {
	pathPart := stripQueryAndFragment(rawURL)
	m := requestStatePathRe.FindStringSubmatch(pathPart)
	if m == nil {
		return false
	}
	convID, ok1 := decodeURIComponentStrict(m[1])
	reqID, ok2 := decodeURIComponentStrict(m[2])
	if !ok1 || !ok2 {
		return false
	}
	return utf16Len(convID) <= MaxParamLength && utf16Len(reqID) > MaxParamLength
}

// ValidateRequestURL runs full pre-routing URL validation matching http-adapter.ts:
//  1. Malformed percent-encoding / invalid UTF-8 -> 400 "Invalid URL" (BadRequestException)
//  2. GET /api/conversations/:c/requests/:r with len(c) <= 128 && len(r) > 128 -> 400 "Invalid requestId" (BadRequestException)
//  3. Any /api/* path segment whose decoded length > 128 -> 414 "URL parameter too long" (BadRequestException)
func ValidateRequestURL(method, rawURI string) error {
	if err := ValidateRawRequestURL(rawURI); err != nil {
		return err
	}
	pathPart := stripQueryAndFragment(rawURI)
	if method == http.MethodGet && IsOverlengthRequestStatePath(pathPart) {
		return &HTTPError{
			StatusCode: http.StatusBadRequest,
			Message:    "Invalid requestId",
			ErrorName:  "BadRequestException",
		}
	}
	if strings.HasPrefix(pathPart, "/api/") {
		for _, seg := range strings.Split(strings.TrimPrefix(pathPart, "/api/"), "/") {
			if seg == "" {
				continue
			}
			decoded, ok := decodeURIComponentStrict(seg)
			if !ok {
				return &HTTPError{
					StatusCode: http.StatusBadRequest,
					Message:    "Invalid URL",
					ErrorName:  "BadRequestException",
				}
			}
			if utf16Len(decoded) > MaxParamLength {
				return &HTTPError{
					StatusCode: http.StatusRequestURITooLong,
					Message:    "URL parameter too long",
					ErrorName:  "BadRequestException",
				}
			}
		}
	}
	return nil
}

// URLValidationMiddleware validates raw request URLs and API parameter lengths before routing.
func URLValidationMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawURI := r.RequestURI
		if r.URL != nil && (rawURI == "" || (r.URL.IsAbs() && !strings.HasPrefix(rawURI, "/"))) {
			rawURI = r.URL.RequestURI()
		}
		if err := ValidateRequestURL(r.Method, rawURI); err != nil {
			WriteError(w, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func stripQueryAndFragment(rawURI string) string {
	s := rawURI
	if idx := strings.IndexByte(s, '#'); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, '?'); idx >= 0 {
		s = s[:idx]
	}
	return s
}

func validatePercentEncodedUTF8(s string) error {
	for i := 0; i < len(s); i++ {
		if s[i] == '%' {
			if i+2 >= len(s) || !isHex(s[i+1]) || !isHex(s[i+2]) {
				return url.EscapeError(s[i:])
			}
			i += 2
		}
	}
	decoded, err := url.PathUnescape(s)
	if err != nil {
		return err
	}
	if !utf8.ValidString(decoded) {
		return url.EscapeError("invalid utf-8")
	}
	return nil
}

func decodeURIComponentStrict(s string) (string, bool) {
	if err := validatePercentEncodedUTF8(s); err != nil {
		return "", false
	}
	decoded, err := url.PathUnescape(s)
	if err != nil || !utf8.ValidString(decoded) {
		return "", false
	}
	return decoded, true
}

func isHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func utf16Len(s string) int {
	// Fast path for ASCII.
	isASCII := true
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			isASCII = false
			break
		}
	}
	if isASCII {
		return len(s)
	}
	return len(utf16.Encode([]rune(s)))
}
