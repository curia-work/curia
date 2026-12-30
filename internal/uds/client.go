package uds

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"time"
)

var reqCounter uint64

// ErrDial indicates that establishing the UDS connection to the daemon failed
// before any request was transmitted, so callers may safely fall back locally.
var ErrDial = errors.New("uds dial failed")

// Client talks to the Curia UDS Control Server over NDJSON.
type Client struct {
	SocketPath string
}

// NewClient constructs a UDS client targeting sockPath.
func NewClient(sockPath string) *Client {
	return &Client{SocketPath: sockPath}
}

// Call executes a single unary RPC request using the default UnaryReadTimeout.
func (c *Client) Call(method string, params map[string]any, reqCtx *RequestContext) (*Response, error) {
	return c.CallContext(context.Background(), method, params, reqCtx)
}

// CallContext executes a single unary RPC request honoring ctx cancellation and deadline.
// When ctx has no deadline, UnaryReadTimeout is applied as the default deadline.
func (c *Client) CallContext(ctx context.Context, method string, params map[string]any, reqCtx *RequestContext) (*Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: DialTimeout}
	conn, err := dialer.DialContext(ctx, "unix", c.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDial, err)
	}
	defer conn.Close()

	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopCancel()

	ctxDeadline, hasCtxDeadline := ctx.Deadline()
	if hasCtxDeadline {
		_ = conn.SetDeadline(ctxDeadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(UnaryReadTimeout))
	}

	normalizeErr := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if hasCtxDeadline {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return context.DeadlineExceeded
			}
		}
		return err
	}

	id := fmt.Sprintf("req-%d", atomic.AddUint64(&reqCounter, 1))
	req := Request{
		V:      ProtocolVersion,
		ID:     id,
		Method: method,
		Params: params,
		Ctx:    reqCtx,
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return nil, normalizeErr(err)
	}

	reader := bufio.NewReaderSize(conn, 64*1024)
	line, tooLarge, err := readNDJSONLine(reader)
	if err != nil {
		return nil, normalizeErr(err)
	}
	if tooLarge {
		return nil, errors.New("UDS response exceeded 4 MiB limit")
	}
	var resp Response
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// WatchResult holds the terminal outcome of a streaming watch.subscribe call.
type WatchResult struct {
	Reason   string
	Stderr   string
	ExitCode int
}

// WatchSubscribe runs the streaming watch.subscribe + watch.ack flow.
// `onEvent` is called with the formatted event text BEFORE sending `watch.ack`;
// if `onEvent` returns an error (e.g. broken pipe), `watch.ack` is NOT sent so events remain unread.
func (c *Client) WatchSubscribe(params map[string]any, ctx *RequestContext, onEvent func(formatted string) error) (*WatchResult, error) {
	conn, err := net.DialTimeout("unix", c.SocketPath, DialTimeout)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	id := fmt.Sprintf("watch-%d", atomic.AddUint64(&reqCounter, 1))
	req := Request{
		V:      ProtocolVersion,
		ID:     id,
		Method: "watch.subscribe",
		Params: params,
		Ctx:    ctx,
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return nil, err
	}

	reader := bufio.NewReaderSize(conn, 64*1024)
	for {
		line, tooLarge, err := readNDJSONLine(reader)
		if err != nil {
			return nil, err
		}
		if tooLarge {
			return nil, errors.New("UDS watch frame exceeded 4 MiB limit")
		}
		var frame Response
		if err := json.Unmarshal(line, &frame); err != nil {
			return nil, err
		}
		if frame.Error != nil {
			return &WatchResult{Reason: "error", Stderr: frame.Error.Message + "\n", ExitCode: frame.ExitCode}, nil
		}
		switch frame.Stream {
		case "ready":
			continue
		case "event":
			rm, _ := frame.Result.(map[string]any)
			formatted, _ := rm["formatted"].(string)
			ids := extractInt64Slice(rm, "event_ids")
			if err := onEvent(formatted); err != nil {
				// Do NOT send watch.ack so server leaves events as 'new'.
				return &WatchResult{Reason: "broken_pipe", ExitCode: 1}, err
			}
			ack := Request{
				V:      ProtocolVersion,
				ID:     id,
				Method: "watch.ack",
				Params: map[string]any{"event_ids": ids},
			}
			ab, _ := json.Marshal(ack)
			if _, err := conn.Write(append(ab, '\n')); err != nil {
				return nil, err
			}
		case "end":
			rm, _ := frame.Result.(map[string]any)
			reason, _ := rm["reason"].(string)
			return &WatchResult{
				Reason:   reason,
				Stderr:   frame.Stderr,
				ExitCode: frame.ExitCode,
			}, nil
		}
	}
}

// DefaultContext constructs a RequestContext from the current process environment.
func DefaultContext() *RequestContext {
	cwd, _ := os.Getwd()
	convID := os.Getenv("ANTIGRAVITY_CONVERSATION_ID")
	if convID == "" {
		convID = os.Getenv("CURSOR_CONVERSATION_ID")
	}
	_, noColor := os.LookupEnv("NO_COLOR")
	return &RequestContext{
		Cwd:        cwd,
		Worker:     os.Getenv("CURIA_WORKER"),
		Secretary:  os.Getenv("CURIA_SECRETARY") != "",
		ConvID:     convID,
		RootConvID: os.Getenv("ANTIGRAVITY_ROOT_CONVERSATION_ID"),
		TmuxPane:   os.Getenv("TMUX_PANE"),
		NoColor:    noColor,
	}
}
