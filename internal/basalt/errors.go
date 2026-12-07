package basalt

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Sentinel error kinds; test with errors.Is.
var (
	ErrContextOverflow = errors.New("context overflow")
	ErrBusy            = errors.New("server busy")
	ErrStarting        = errors.New("server starting")
	ErrBadRequest      = errors.New("bad request")
	ErrServer          = errors.New("server error")
	ErrUnauthorized    = errors.New("unauthorized")
	ErrStalled         = errors.New("stream stalled")
	ErrNotFound        = errors.New("not found")
	// ErrNoRoom: the engine's KV pool could not back the prompt right now
	// (other conversations hold it). Transient: the conversation is kept and
	// asking again continues it once room returns.
	ErrNoRoom = errors.New("engine KV pool has no room")
)

// APIError is an error reported by the server, classified into a Kind.
type APIError struct {
	Status  int    // HTTP status, 0 for a mid-stream error
	Type    string // error.type
	Code    string // error.code
	Message string
	Kind    error
}

func (e *APIError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("basalt %d: %s", e.Status, e.Message)
	}
	return "basalt: " + e.Message
}

func (e *APIError) Unwrap() error { return e.Kind }

// overflowPrefix is the fixed text Basalt's prompt.py uses for both
// overflow_error and room_error; it is the only machine-readable signal.
const overflowPrefix = "request exceeds the context window"

type errorBody struct {
	Error struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func classify(status int, typ, code, msg string) error {
	switch {
	case strings.HasPrefix(msg, overflowPrefix):
		return ErrContextOverflow
	case strings.Contains(msg, "KV pool") && strings.Contains(msg, "no room"):
		return ErrNoRoom
	case status == 401 || typ == "authentication_error":
		return ErrUnauthorized
	case status == 404:
		return ErrNotFound
	case status == 409 || typ == "model_busy":
		return ErrBusy
	case status == 503:
		return ErrStarting
	case status >= 400 && status < 500:
		return ErrBadRequest
	default:
		return ErrServer
	}
}

func parseAPIError(status int, body []byte) *APIError {
	var b errorBody
	msg := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &b) == nil && b.Error.Message != "" {
		msg = b.Error.Message
	}
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", status)
	}
	return &APIError{Status: status, Type: b.Error.Type, Code: b.Error.Code, Message: msg,
		Kind: classify(status, b.Error.Type, b.Error.Code, msg)}
}
