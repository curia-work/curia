package uds

import "time"

const (
	ProtocolVersion  = 1
	MaxFrameBytes    = 4 * 1024 * 1024 // 4 MiB
	UnaryReadTimeout = 10 * time.Second
	DialTimeout      = 200 * time.Millisecond
)

// Error codes from docs/contracts/uds-control-rpc-v1.md §3.4.
const (
	ErrInvalidRequest     = "INVALID_REQUEST"
	ErrMethodNotFound     = "METHOD_NOT_FOUND"
	ErrUnauthorized       = "UNAUTHORIZED"
	ErrNotFound           = "NOT_FOUND"
	ErrConflict           = "CONFLICT"
	ErrPreconditionFailed = "PRECONDITION_FAILED"
	ErrPayloadTooLarge    = "PAYLOAD_TOO_LARGE"
	ErrTimeout            = "TIMEOUT"
	ErrInternalError      = "INTERNAL_ERROR"
)

// RequestContext holds optional caller environment metadata.
type RequestContext struct {
	Cwd        string `json:"cwd,omitempty"`
	Worker     string `json:"worker,omitempty"`
	Secretary  bool   `json:"secretary,omitempty"`
	ConvID     string `json:"conv_id,omitempty"`
	RootConvID string `json:"root_conv_id,omitempty"`
	TmuxPane   string `json:"tmux_pane,omitempty"`
	NoColor    bool   `json:"no_color,omitempty"`
}

// Request is the NDJSON request frame (Client -> Daemon).
type Request struct {
	V      int             `json:"v"`
	ID     any             `json:"id"`
	Method string          `json:"method"`
	Params map[string]any  `json:"params,omitempty"`
	Ctx    *RequestContext `json:"ctx,omitempty"`
}

// RPCError is the structured error payload in Response.
type RPCError struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

// Response is a unary or streaming NDJSON frame (Daemon -> Client).
type Response struct {
	V        int       `json:"v"`
	ID       any       `json:"id"`
	Stream   string    `json:"stream,omitempty"`
	OK       *bool     `json:"ok,omitempty"`
	Result   any       `json:"result,omitempty"`
	Error    *RPCError `json:"error,omitempty"`
	Stderr   string    `json:"stderr,omitempty"`
	ExitCode int       `json:"exit_code"`
}

func boolPtr(b bool) *bool { return &b }

func okResponse(id any, result any, exitCode int) Response {
	return Response{
		V:        ProtocolVersion,
		ID:       id,
		OK:       boolPtr(true),
		Result:   result,
		ExitCode: exitCode,
	}
}

func errResponse(id any, code, msg string, exitCode int) Response {
	if exitCode == 0 {
		exitCode = 1
	}
	return Response{
		V:        ProtocolVersion,
		ID:       id,
		OK:       boolPtr(false),
		Error:    &RPCError{Code: code, Message: msg},
		ExitCode: exitCode,
	}
}
