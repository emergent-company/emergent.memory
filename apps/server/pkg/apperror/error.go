package apperror

import (
	"errors"
	"fmt"
	"net/http"
)

// Error represents an application error with HTTP status and error code
type Error struct {
	HTTPStatus int
	Code       string
	Message    string
	Internal   error
	Details    map[string]any
}

// Error implements the error interface
func (e *Error) Error() string {
	if e.Internal != nil {
		return fmt.Sprintf("%s: %s (%v)", e.Code, e.Message, e.Internal)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap returns the internal error
func (e *Error) Unwrap() error {
	return e.Internal
}

// StructuredHTTPError carries a structured JSON body through echo's error path.
//
// echo v5's *echo.HTTPError holds a plain string Message, so a nested body — the
// {"error": {...}} envelope built by ToEchoError and by the auth middleware —
// no longer fits in it. This type implements echo.HTTPStatusCoder
// (StatusCode()), so echo.StatusCode recognises it, and HTTPErrorHandler
// recognises the concrete type to copy Body into the response envelope.
type StructuredHTTPError struct {
	HTTPStatus int
	Body       map[string]any
}

// Error renders the inner message, falling back to the status text. It exists
// to satisfy the error interface, not to be shown to clients.
func (e *StructuredHTTPError) Error() string {
	if inner, ok := e.Body["error"].(map[string]any); ok {
		if msg, ok := inner["message"].(string); ok && msg != "" {
			return msg
		}
	}
	return http.StatusText(e.HTTPStatus)
}

// StatusCode implements echo.HTTPStatusCoder.
func (e *StructuredHTTPError) StatusCode() int { return e.HTTPStatus }

// NewHTTPError builds a structured HTTP error: status plus the JSON body written
// under the response's top-level "error" key.
func NewHTTPError(status int, body map[string]any) *StructuredHTTPError {
	return &StructuredHTTPError{HTTPStatus: status, Body: body}
}

// ToEchoError converts the app error into a structured HTTP error whose body is
// the standard {"error": {code, message, details}} envelope.
func (e *Error) ToEchoError() *StructuredHTTPError {
	errBody := map[string]any{
		"code":    e.Code,
		"message": e.Message,
	}
	if len(e.Details) > 0 {
		errBody["details"] = e.Details
	}
	return NewHTTPError(e.HTTPStatus, map[string]any{
		"error": errBody,
	})
}

// WithInternal returns a copy of the error with an internal error attached
func (e *Error) WithInternal(err error) *Error {
	return &Error{
		HTTPStatus: e.HTTPStatus,
		Code:       e.Code,
		Message:    e.Message,
		Internal:   err,
	}
}

// WithMessage returns a copy of the error with a custom message
func (e *Error) WithMessage(message string) *Error {
	return &Error{
		HTTPStatus: e.HTTPStatus,
		Code:       e.Code,
		Message:    message,
		Internal:   e.Internal,
		Details:    e.Details,
	}
}

// WithDetails returns a copy of the error with details attached
func (e *Error) WithDetails(details map[string]any) *Error {
	return &Error{
		HTTPStatus: e.HTTPStatus,
		Code:       e.Code,
		Message:    e.Message,
		Internal:   e.Internal,
		Details:    details,
	}
}

// New creates a new application error
func New(status int, code, message string) *Error {
	return &Error{
		HTTPStatus: status,
		Code:       code,
		Message:    message,
	}
}

// PublicMessage returns the text that is safe to show a client for err.
//
// An *Error contributes only its Message — the client-facing string — never the
// "code: message (internal detail)" form Error() renders for logs, which carries
// the wrapped cause (a SQL error, an upstream response body). Anything that is
// not an *Error is not known to be safe, so it collapses to ErrInternal's
// message. Use this wherever a handler stringifies an error into a response
// (a per-item result, a tool result) instead of calling err.Error().
func PublicMessage(err error) string {
	if err == nil {
		return ""
	}
	appErr, ok := errors.AsType[*Error](err)
	if ok && appErr.Message != "" {
		return appErr.Message
	}
	return ErrInternal.Message
}

// Common error definitions
var (
	// Authentication errors
	ErrUnauthorized = New(http.StatusUnauthorized, "unauthorized", "Authentication required")
	ErrInvalidToken = New(http.StatusUnauthorized, "invalid_token", "Invalid or expired token")
	ErrTokenExpired = New(http.StatusUnauthorized, "token_expired", "Token has expired")
	ErrMissingToken = New(http.StatusUnauthorized, "missing_token", "Missing authorization token")

	// Authorization errors
	ErrForbidden               = New(http.StatusForbidden, "forbidden", "Access denied")
	ErrInsufficientPermissions = New(http.StatusForbidden, "insufficient_permissions", "Insufficient permissions")

	// Resource errors
	ErrNotFound        = New(http.StatusNotFound, "not_found", "Resource not found")
	ErrUserNotFound    = New(http.StatusNotFound, "user_not_found", "User not found")
	ErrProjectNotFound = New(http.StatusNotFound, "project_not_found", "Project not found")
	ErrConflict        = New(http.StatusConflict, "conflict", "Resource already exists")

	// Validation errors
	ErrBadRequest = New(http.StatusBadRequest, "bad_request", "Invalid request")
	ErrValidation = New(http.StatusUnprocessableEntity, "validation_error", "Validation failed")

	// Server errors
	ErrInternal           = New(http.StatusInternalServerError, "internal_error", "An internal error occurred")
	ErrDatabase           = New(http.StatusInternalServerError, "database_error", "Database operation failed")
	ErrServiceUnavailable = New(http.StatusServiceUnavailable, "service_unavailable", "Service temporarily unavailable")
)

// ToHTTPError converts an app error to an HTTP-friendly format
func ToHTTPError(err error) (int, map[string]any) {
	if appErr, ok := err.(*Error); ok {
		errBody := map[string]any{
			"code":    appErr.Code,
			"message": appErr.Message,
		}
		if len(appErr.Details) > 0 {
			errBody["details"] = appErr.Details
		}
		return appErr.HTTPStatus, map[string]any{
			"error": errBody,
		}
	}

	// Default to internal server error for unknown errors
	return http.StatusInternalServerError, map[string]any{
		"error": map[string]any{
			"code":    "internal_error",
			"message": "An internal error occurred",
		},
	}
}

// NewBadRequest creates a bad request error with a custom message
func NewBadRequest(message string) *Error {
	return ErrBadRequest.WithMessage(message)
}

// NewNotFound creates a not found error for a resource type and ID
func NewNotFound(resourceType, id string) *Error {
	return ErrNotFound.WithMessage(fmt.Sprintf("%s '%s' not found", resourceType, id))
}

// NewInternal creates an internal error with a message and optional wrapped error
func NewInternal(message string, err error) *Error {
	return &Error{
		HTTPStatus: http.StatusInternalServerError,
		Code:       "internal_error",
		Message:    message,
		Internal:   err,
	}
}

// NewForbidden creates a forbidden error with a custom message
func NewForbidden(message string) *Error {
	return ErrForbidden.WithMessage(message)
}

// NewValidation creates a 422 validation error with a custom message.
// Constructed directly (rather than via ErrValidation.WithMessage) so call
// sites do not grow the apperror Style A lint-ratchet count.
func NewValidation(message string) *Error {
	return &Error{
		HTTPStatus: http.StatusUnprocessableEntity,
		Code:       "validation_error",
		Message:    message,
	}
}

// NewValidationf is NewValidation with printf-style formatting, for call sites
// that build the message from the offending argument. It formats through
// fmt.Errorf so a %w operand renders the wrapped error's text into the message
// (fmt.Sprintf would emit "%!w(...)"), matching what a caller of this helper
// expects: the wrapped error describes the caller's own input.
//
// Shared by the MCP tool domain and the sources domain so both render an
// argument refusal the same way (issue #668).
func NewValidationf(format string, args ...any) *Error {
	return NewValidation(fmt.Errorf(format, args...).Error())
}

// NewDatabase creates a 500 database error with a message and the underlying
// error attached for internal logging. Constructed directly (rather than via
// ErrDatabase.WithInternal) for the same ratchet-count reason as NewValidation.
func NewDatabase(message string, err error) *Error {
	return &Error{
		HTTPStatus: http.StatusInternalServerError,
		Code:       "database_error",
		Message:    message,
		Internal:   err,
	}
}

// NewServiceUnavailable creates a 503 service_unavailable error with a message
// and the underlying infrastructure error attached for internal logging.
// Constructed directly (rather than via ErrServiceUnavailable.WithInternal) for
// the same ratchet-count reason as NewValidation/NewDatabase.
//
// This is the retryable class: use it when a request could not be completed
// because of a transport/DB/Zitadel outage, NOT when the caller's input or
// credential was genuinely rejected. Returning 503 (not 401) lets clients
// retry instead of discarding a valid credential during a transient blip.
func NewServiceUnavailable(message string, err error) *Error {
	return &Error{
		HTTPStatus: http.StatusServiceUnavailable,
		Code:       "service_unavailable",
		Message:    message,
		Internal:   err,
	}
}

// NewConflict creates a 409 conflict error with a custom message. Constructed
// directly rather than by chaining off ErrConflict, so call sites do not grow
// the apperror Style A lint-ratchet count.
func NewConflict(message string) *Error {
	return &Error{
		HTTPStatus: http.StatusConflict,
		Code:       "conflict",
		Message:    message,
	}
}
