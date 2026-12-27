package remote

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
)

// RemoteEnv describes detected remote worker execution settings.
type RemoteEnv struct {
	SocketPath string
	Worker     string
	Token      string
	RemoteDir  string
}

// DetectRemoteEnv detects whether the current CLI process is running inside a remote worker
// environment and should route through the single host-wide `curia remote-agent` UDS socket
// with zero Python dependency.
func DetectRemoteEnv() (*RemoteEnv, bool) {
	remoteDir := strings.TrimSpace(os.Getenv("CURIA_REMOTE_DIR"))
	if remoteDir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			remoteDir = filepath.Join(home, DefaultRemoteDirName)
		}
	}

	sock := strings.TrimSpace(os.Getenv("CURIA_REMOTE_SOCK"))
	if sock == "" {
		sock = strings.TrimSpace(os.Getenv("CURIA_BRIDGE_SOCK"))
	}
	worker := strings.TrimSpace(os.Getenv("CURIA_WORKER"))

	if sock == "" && worker != "" && remoteDir != "" {
		cand := filepath.Join(remoteDir, "agent.sock")
		if st, err := os.Stat(cand); err == nil && st.Mode()&os.ModeSocket != 0 {
			// Prefer remote agent when local daemon.sock is not present.
			localSock := config.ControlSocketPath(config.DefaultHome())
			if _, lerr := os.Stat(localSock); lerr != nil {
				sock = cand
			}
		}
	}
	if sock == "" {
		return nil, false
	}

	token := strings.TrimSpace(os.Getenv("CURIA_BRIDGE_TOKEN"))
	if token == "" {
		token = strings.TrimSpace(os.Getenv("CURIA_REMOTE_TOKEN"))
	}
	if token == "" && worker != "" && remoteDir != "" {
		if b, err := os.ReadFile(filepath.Join(remoteDir, "workers", worker, "token")); err == nil {
			token = strings.TrimSpace(string(b))
		}
	}
	if token == "" && worker != "" {
		// Also check next to explicit socket path: <dir>/workers/<worker>/token.
		if b, err := os.ReadFile(filepath.Join(filepath.Dir(sock), "workers", worker, "token")); err == nil {
			token = strings.TrimSpace(string(b))
		}
	}

	return &RemoteEnv{
		SocketPath: sock,
		Worker:     worker,
		Token:      token,
		RemoteDir:  remoteDir,
	}, true
}

// AgentClient is the lightweight UDS client used by remote workers to talk to `curia remote-agent`.
type AgentClient struct {
	SocketPath string
	Worker     string
	Token      string
}

// NewAgentClient constructs a client for `~/.curia-remote/agent.sock`.
func NewAgentClient(sockPath, worker, token string) *AgentClient {
	return &AgentClient{
		SocketPath: sockPath,
		Worker:     worker,
		Token:      token,
	}
}

// DialError wraps a pre-send Unix socket dial failure to `~/.curia-remote/agent.sock`.
// Callers may safely retry operations on DialError because no request bytes were written.
type DialError struct {
	Err error
}

func (e *DialError) Error() string { return e.Err.Error() }
func (e *DialError) Unwrap() error { return e.Err }

// IsDialError reports whether err is a pre-send dial failure (safe to retry).
func IsDialError(err error) bool {
	var de *DialError
	return errors.As(err, &de)
}

// Call executes a single unary RPC over `curia remote-agent` -> SSH Channel 1 -> local daemon.
func (c *AgentClient) Call(method string, params map[string]any) (*MuxFrame, error) {
	conn, err := net.DialTimeout("unix", c.SocketPath, 500*time.Millisecond)
	if err != nil {
		return nil, &DialError{Err: err}
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	req := MuxFrame{
		V:      ProtocolVersion,
		Dir:    "r2l",
		Worker: c.Worker,
		Token:  c.Token,
		Method: method,
		Params: params,
	}
	if err := writeMuxJSON(conn, req); err != nil {
		return nil, err
	}

	reader := bufio.NewReaderSize(conn, 64*1024)
	line, tooLarge, err := readMuxLine(reader)
	if err != nil {
		return nil, err
	}
	if tooLarge {
		return nil, errors.New("remote-agent response exceeded 2 MiB limit")
	}
	var resp MuxFrame
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// WatchOutcome holds the terminal result of a remote WatchSubscribe stream.
type WatchOutcome struct {
	Reason   string
	Stderr   string
	ExitCode int
}

// WatchSubscribe runs streaming `watch.subscribe` + `watch.ack` over `curia remote-agent`.
// `onEvent` is invoked BEFORE sending `watch.ack` to preserve at-least-once delivery semantics.
func (c *AgentClient) WatchSubscribe(params map[string]any, onEvent func(formatted string) error) (*WatchOutcome, error) {
	conn, err := net.DialTimeout("unix", c.SocketPath, 500*time.Millisecond)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	req := MuxFrame{
		V:      ProtocolVersion,
		Dir:    "r2l",
		Worker: c.Worker,
		Token:  c.Token,
		Method: "watch.subscribe",
		Params: params,
	}
	if err := writeMuxJSON(conn, req); err != nil {
		return nil, err
	}

	reader := bufio.NewReaderSize(conn, 64*1024)
	for {
		line, tooLarge, err := readMuxLine(reader)
		if err != nil {
			return nil, err
		}
		if tooLarge {
			return nil, errors.New("remote-agent watch frame exceeded 2 MiB limit")
		}
		var frame MuxFrame
		if err := json.Unmarshal(line, &frame); err != nil {
			return nil, err
		}
		switch frame.Kind {
		case "response":
			if !frame.OK {
				rc := frame.ReturnCode
				if rc == 0 {
					rc = 1
				}
				errMsg := frame.Error
				if errMsg == "" {
					errMsg = frame.Stderr
				}
				return &WatchOutcome{Reason: "error", Stderr: errMsg + "\n", ExitCode: rc}, nil
			}
			return &WatchOutcome{Reason: "done", Stderr: frame.Stderr, ExitCode: frame.ReturnCode}, nil
		case "stream_ready":
			continue
		case "stream_event":
			formatted, _ := frame.Payload["formatted"].(string)
			ids := extractInt64List(frame.Payload, "event_ids")
			if onEvent != nil {
				if err := onEvent(formatted); err != nil {
					return &WatchOutcome{Reason: "broken_pipe", ExitCode: 1}, err
				}
			}
			ack := MuxFrame{
				V:        ProtocolVersion,
				StreamID: frame.StreamID,
				Dir:      "r2l",
				Worker:   c.Worker,
				Token:    c.Token,
				Method:   "watch.ack",
				Params:   map[string]any{"event_ids": ids},
			}
			if err := writeMuxJSON(conn, ack); err != nil {
				return nil, err
			}
		case "stream_end":
			reason, _ := frame.Payload["reason"].(string)
			if !frame.OK && frame.Error != "" {
				rc := frame.ReturnCode
				if rc == 0 {
					rc = 1
				}
				return &WatchOutcome{Reason: "error", Stderr: frame.Error + "\n", ExitCode: rc}, nil
			}
			return &WatchOutcome{
				Reason:   reason,
				Stderr:   frame.Stderr,
				ExitCode: frame.ReturnCode,
			}, nil
		default:
			if !frame.OK && frame.Error != "" {
				return &WatchOutcome{Reason: "error", Stderr: frame.Error + "\n", ExitCode: 1}, nil
			}
		}
	}
}

func extractInt64List(m map[string]any, key string) []int64 {
	if m == nil {
		return nil
	}
	raw, ok := m[key].([]any)
	if !ok {
		return nil
	}
	out := make([]int64, 0, len(raw))
	for _, x := range raw {
		switch v := x.(type) {
		case float64:
			out = append(out, int64(v))
		case int64:
			out = append(out, v)
		case int:
			out = append(out, int64(v))
		}
	}
	return out
}
