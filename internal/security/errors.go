package security

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/fibegg/fibe-agent-go/internal/logger"
)

var exceptionLogger = logger.New("HttpExceptionFilter")

// ErrorPayload matches NestJS GlobalHttpExceptionFilter's JSON response shape.
type ErrorPayload struct {
	StatusCode int    `json:"statusCode"`
	Message    string `json:"message"`
	Error      string `json:"error,omitempty"`
}

// HTTPError represents a structured HTTP exception matching NestJS HttpException semantics.
type HTTPError struct {
	StatusCode int
	Message    string
	ErrorName  string
	RawBody    any
}

func (e *HTTPError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.ErrorName != "" {
		return e.ErrorName
	}
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

// NewHTTPError constructs an HTTPError with the default NestJS exception class name for status.
func NewHTTPError(status int, message string) *HTTPError {
	return &HTTPError{
		StatusCode: status,
		Message:    message,
		ErrorName:  DefaultErrorName(status),
	}
}

// DefaultErrorName returns the exact NestJS exception class name produced by GlobalHttpExceptionFilter.
func DefaultErrorName(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "BadRequestException"
	case http.StatusUnauthorized:
		return "UnauthorizedException"
	case http.StatusForbidden:
		return "ForbiddenException"
	case http.StatusNotFound:
		return "NotFoundException"
	case http.StatusConflict:
		return "ConflictException"
	case http.StatusRequestEntityTooLarge:
		return "PayloadTooLargeException"
	case http.StatusRequestURITooLong:
		return "BadRequestException"
	case http.StatusTooManyRequests:
		return "ThrottlerException"
	case http.StatusInternalServerError:
		return "InternalServerErrorException"
	case http.StatusBadGateway:
		return "BadGatewayException"
	case http.StatusServiceUnavailable:
		return "ServiceUnavailableException"
	case http.StatusGatewayTimeout:
		return "GatewayTimeoutException"
	default:
		if txt := http.StatusText(status); txt != "" {
			return txt
		}
		return "HttpException"
	}
}

// IsOpaqueConflictCode reports whether code is one of the delivery conflict codes
// that GlobalHttpExceptionFilter masks to {"statusCode":409,"message":"Unknown error","error":"ConflictException"}.
func IsOpaqueConflictCode(code string) bool {
	switch code {
	case "STORE_GENERATION_CHANGED", "REQUEST_ID_CONFLICT", "REQUEST_OUTCOME_UNKNOWN":
		return true
	default:
		return false
	}
}

// ErrorNameOverride may be passed in WriteHTTPError details to override the "error" field.
type ErrorNameOverride string

// WriteHTTPError writes a JSON error response matching NestJS GlobalHttpExceptionFilter,
// including special 409 conflict envelopes (stale_prompt and opaque delivery conflict codes).
func WriteHTTPError(w http.ResponseWriter, status int, errCodeOrMsg string, details ...any) {
	if status == http.StatusConflict && errCodeOrMsg == "stale_prompt" {
		writeJSON(w, status, map[string]string{"error": "stale_prompt"})
		return
	}
	if status == http.StatusConflict && IsOpaqueConflictCode(errCodeOrMsg) {
		writeJSON(w, status, ErrorPayload{
			StatusCode: http.StatusConflict,
			Message:    "Unknown error",
			Error:      "ConflictException",
		})
		return
	}

	msg := errCodeOrMsg
	errName := DefaultErrorName(status)

	for _, d := range details {
		switch v := d.(type) {
		case ErrorNameOverride:
			errName = string(v)
		case []string:
			if msg == "" {
				if len(v) > 0 && v[0] != "" {
					msg = v[0]
				} else {
					msg = "Unknown error"
				}
			}
		case string:
			if msg == "" && v != "" {
				msg = v
			}
		}
	}

	if msg == "" {
		if status == http.StatusTooManyRequests {
			msg = "ThrottlerException: Too Many Requests"
		} else {
			msg = "Unknown error"
		}
	}

	writeJSON(w, status, ErrorPayload{
		StatusCode: status,
		Message:    msg,
		Error:      errName,
	})
}

// WriteUnhandledError logs an unexpected internal error and writes the exact 500 fallback envelope.
func WriteUnhandledError(w http.ResponseWriter, err error) {
	if err != nil {
		exceptionLogger.Error(err.Error())
	} else {
		exceptionLogger.Error("Internal server error")
	}
	writeJSON(w, http.StatusInternalServerError, ErrorPayload{
		StatusCode: http.StatusInternalServerError,
		Message:    "Internal server error",
		Error:      "Internal Server Error",
	})
}

// WriteError writes an *HTTPError directly or delegates non-HTTP errors to WriteUnhandledError.
func WriteError(w http.ResponseWriter, err error) {
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr != nil {
		if httpErr.RawBody != nil {
			writeJSON(w, httpErr.StatusCode, httpErr.RawBody)
			return
		}
		if httpErr.ErrorName != "" {
			WriteHTTPError(w, httpErr.StatusCode, httpErr.Message, ErrorNameOverride(httpErr.ErrorName))
			return
		}
		WriteHTTPError(w, httpErr.StatusCode, httpErr.Message)
		return
	}
	WriteUnhandledError(w, err)
}

// WriteNotFound writes the standard NestJS 404 envelope for unmapped routes.
func WriteNotFound(w http.ResponseWriter, method, rawPath string) {
	WriteHTTPError(w, http.StatusNotFound, fmt.Sprintf("Cannot %s %s", method, rawPath))
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"statusCode":500,"message":"Internal server error","error":"Internal Server Error"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
