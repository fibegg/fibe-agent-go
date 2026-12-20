package playgrounds

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/fibegg/fibe-agent-go/internal/trustedfs"
)

// HTTPError carries an exact HTTP status code and NestJS-compatible error class name.
type HTTPError struct {
	StatusCode int
	ErrName    string
	Message    string
	Err        error
}

func (e *HTTPError) Error() string {
	return e.Message
}

func (e *HTTPError) Unwrap() error {
	return e.Err
}

// NewBadRequestError returns a 400 BadRequestException error.
func NewBadRequestError(message string) *HTTPError {
	return &HTTPError{
		StatusCode: http.StatusBadRequest,
		ErrName:    "BadRequestException",
		Message:    message,
	}
}

// NewUnauthorizedError returns a 401 UnauthorizedException error.
func NewUnauthorizedError(message string) *HTTPError {
	return &HTTPError{
		StatusCode: http.StatusUnauthorized,
		ErrName:    "UnauthorizedException",
		Message:    message,
	}
}

// NewForbiddenError returns a 403 ForbiddenException error.
func NewForbiddenError(message string) *HTTPError {
	return &HTTPError{
		StatusCode: http.StatusForbidden,
		ErrName:    "ForbiddenException",
		Message:    message,
	}
}

// NewNotFoundError returns a 404 NotFoundException error.
func NewNotFoundError(message string) *HTTPError {
	return &HTTPError{
		StatusCode: http.StatusNotFound,
		ErrName:    "NotFoundException",
		Message:    message,
	}
}

// NewConflictError returns a 409 ConflictException error.
func NewConflictError(message string) *HTTPError {
	return &HTTPError{
		StatusCode: http.StatusConflict,
		ErrName:    "ConflictException",
		Message:    message,
	}
}

// NewPayloadTooLargeError returns a 413 PayloadTooLargeException error.
func NewPayloadTooLargeError(message string) *HTTPError {
	return &HTTPError{
		StatusCode: http.StatusRequestEntityTooLarge,
		ErrName:    "PayloadTooLargeException",
		Message:    message,
	}
}

// NewServiceUnavailableError returns a 503 ServiceUnavailableException error.
func NewServiceUnavailableError(message string) *HTTPError {
	return &HTTPError{
		StatusCode: http.StatusServiceUnavailable,
		ErrName:    "ServiceUnavailableException",
		Message:    message,
	}
}

// ErrorEnvelope matches GlobalHttpExceptionFilter JSON output.
type ErrorEnvelope struct {
	StatusCode int    `json:"statusCode"`
	Message    string `json:"message"`
	Error      string `json:"error,omitempty"`
}

// StatusCodeOf extracts HTTP status code, NestJS error class name, and message from err.
func StatusCodeOf(err error) (statusCode int, errName string, message string, matched bool) {
	if err == nil {
		return http.StatusOK, "", "", false
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode, httpErr.ErrName, httpErr.Message, true
	}
	var tErr *trustedfs.Error
	if errors.As(err, &tErr) {
		return tErr.StatusCode, tErr.ErrName, tErr.Message, true
	}
	return http.StatusInternalServerError, "Internal Server Error", "Internal server error", false
}

// WriteErrorJSON writes err using the GlobalHttpExceptionFilter JSON envelope.
func WriteErrorJSON(w http.ResponseWriter, err error) {
	status, errName, msg, _ := StatusCodeOf(err)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(ErrorEnvelope{
		StatusCode: status,
		Message:    msg,
		Error:      errName,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
