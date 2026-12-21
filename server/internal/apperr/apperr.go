// Package apperr defines the unified API error shape.
package apperr

import "fmt"

// Error is an application error rendered by the HTTP layer using the unified
// error envelope and the request locale.
type Error struct {
	Status     int
	Code       string
	MessageKey string
	Params     map[string]any
	Details    any
	Message    string
}

func (e *Error) Error() string {
	if e.MessageKey != "" {
		return fmt.Sprintf("%s: %s", e.Code, e.MessageKey)
	}
	return e.Code
}

// New creates an application error.
func New(status int, code, messageKey string, params map[string]any) *Error {
	if params == nil && messageKey != "" {
		params = map[string]any{}
	}
	return &Error{Status: status, Code: code, MessageKey: messageKey, Params: params}
}

// BadRequest mirrors BadRequestException.
func BadRequest(messageKey string, params map[string]any) *Error {
	return New(400, "BAD_REQUEST", messageKey, params)
}

// Unauthorized mirrors UnauthorizedException.
func Unauthorized(messageKey string, params map[string]any) *Error {
	return New(401, "UNAUTHORIZED", messageKey, params)
}

// Forbidden mirrors ForbiddenException.
func Forbidden(messageKey string, params map[string]any) *Error {
	return New(403, "FORBIDDEN", messageKey, params)
}

// NotFound mirrors NotFoundException.
func NotFound(messageKey string, params map[string]any) *Error {
	return New(404, "RESOURCE_NOT_FOUND", messageKey, params)
}

// Conflict mirrors ConflictException.
func Conflict(messageKey string, params map[string]any) *Error {
	return New(409, "CONFLICT", messageKey, params)
}
