package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/slim"
)

const slimUsage = `usage: curia slim [--max-bytes N] [--head N] [--tail N] [--label NAME] [--cmd] [-- CMD [ARGS...]]

Slim noisy command output before it enters secretary context (zero information loss):
  - Pipe mode:  gh api ... | curia slim --label gh
  - Cmd mode:   curia slim --label cargo -- cargo test

When output exceeds --max-bytes (default 3072, or $CURIA_SLIM_MAX_BYTES), the full
original output is atomically saved to $CURIA_HOME/reports/slim-<ts>-<label>.log
and stdout prints head + extracted error/warn/summary/URL lines + tail + file path.
In command mode, the child command's exact exit code is preserved.`

type slimCLIArgs struct {
	help     bool
	maxBytes int
	head     int
	hasHead  bool
	tail     int
	hasTail  bool
	label    string
	hasLabel bool
	cmdMode  bool
	cmdArgs  []string
}

func parseSlimArgs(args []string) (*slimCLIArgs, error) {
	maxBytes := slim.DefaultMaxBytes
	if envRaw := strings.TrimSpace(os.Getenv("CURIA_SLIM_MAX_BYTES")); envRaw != "" {
		if v, err := strconv.Atoi(envRaw); err == nil && v > 0 {
			maxBytes = v
		}
	}
	res := &slimCLIArgs{
		maxBytes: maxBytes,
		head:     slim.DefaultHeadLines,
		tail:     slim.DefaultTailLines,
		label:    "cmd",
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			res.cmdArgs = append(res.cmdArgs, args[i+1:]...)
			break
		}
		if arg == "-h" || arg == "--help" {
			res.help = true
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			// First non-flag token starts command + args so child flags are never consumed by curia slim.
			res.cmdArgs = append(res.cmdArgs, args[i:]...)
			break
		}
		if arg == "--cmd" {
			res.cmdMode = true
			continue
		}
		if strings.HasPrefix(arg, "--") && len(arg) > 2 {
			body := arg[2:]
			name, val, hasEq := strings.Cut(body, "=")
			readVal := func() (string, error) {
				if hasEq {
					return val, nil
				}
				if i+1 >= len(args) {
					return "", fmt.Errorf("flag --%s requires a value", name)
				}
				i++
				return args[i], nil
			}
			switch name {
			case "max-bytes":
				v, err := readVal()
				if err != nil {
					return nil, err
				}
				n, err := strconv.Atoi(strings.TrimSpace(v))
				if err != nil || n <= 0 {
					return nil, fmt.Errorf("invalid --max-bytes %q (expected positive integer)", v)
				}
				res.maxBytes = n
			case "head":
				v, err := readVal()
				if err != nil {
					return nil, err
				}
				n, err := strconv.Atoi(strings.TrimSpace(v))
				if err != nil || n < 0 {
					return nil, fmt.Errorf("invalid --head %q (expected >= 0)", v)
				}
				res.head = n
				res.hasHead = true
			case "tail":
				v, err := readVal()
				if err != nil {
					return nil, err
				}
				n, err := strconv.Atoi(strings.TrimSpace(v))
				if err != nil || n < 0 {
					return nil, fmt.Errorf("invalid --tail %q (expected >= 0)", v)
				}
				res.tail = n
				res.hasTail = true
			case "label":
				v, err := readVal()
				if err != nil {
					return nil, err
				}
				res.label = v
				res.hasLabel = true
			default:
				return nil, fmt.Errorf("unknown flag: --%s", name)
			}
			continue
		}
		return nil, fmt.Errorf("unknown flag: %s", arg)
	}
	if res.cmdMode && len(res.cmdArgs) == 0 {
		return nil, errors.New("--cmd requires a command to execute")
	}
	if !res.hasLabel && len(res.cmdArgs) > 0 {
		res.label = filepath.Base(res.cmdArgs[0])
	}
	return res, nil
}

func runSlim(args []string) int {
	pa, err := parseSlimArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "slim: %v\n", err)
		return 2
	}
	if pa.help {
		fmt.Println(slimUsage)
		return 0
	}

	home := config.DefaultHome()
	cfg := config.Load(home)

	var raw []byte
	exitCode := 0

	if len(pa.cmdArgs) > 0 {
		var combined bytes.Buffer
		cmd := exec.Command(pa.cmdArgs[0], pa.cmdArgs[1:]...)
		cmd.Stdin = os.Stdin
		cmd.Stdout = &combined
		cmd.Stderr = &combined
		runErr := cmd.Run()
		raw = combined.Bytes()
		if runErr != nil {
			var ee *exec.ExitError
			if errors.As(runErr, &ee) {
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					exitCode = 128 + int(ws.Signal())
				} else {
					exitCode = ee.ExitCode()
				}
			} else {
				fmt.Fprintf(os.Stderr, "slim: exec %q: %v\n", pa.cmdArgs[0], runErr)
				return 127
			}
		}
	} else {
		data, rerr := io.ReadAll(os.Stdin)
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "slim: read stdin: %v\n", rerr)
			return 1
		}
		raw = data
	}

	res, err := slim.Process(raw, slim.Options{
		Home:         home,
		MaxBytes:     pa.maxBytes,
		HeadLines:    pa.head,
		HeadLinesSet: pa.hasHead,
		TailLines:    pa.tail,
		TailLinesSet: pa.hasTail,
		Label:        pa.label,
		Zh:           cfg.IsZh(),
	})
	if err != nil {
		// Fail-open: never hide output if dump file cannot be written.
		fmt.Fprintf(os.Stderr, "slim: warning: %v\n", err)
		_, _ = os.Stdout.Write(raw)
		return exitCode
	}
	_, _ = io.WriteString(os.Stdout, res.Output)
	return exitCode
}
