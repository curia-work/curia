package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/hooks"
	"github.com/curia-work/curia/internal/remote"
)

// runHook executes `curia hook EVENT [NAME]` natively in pure Go with zero Python fallback.
func runHook(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Println("usage: curia hook EVENT [NAME]")
		if len(args) > 0 {
			return 0
		}
		return 2
	}
	event := args[0]
	name := ""
	if len(args) > 1 {
		name = args[1]
	}

	// Remote worker mode: route directly to single host-wide `curia remote-agent` (zero Python).
	if _, isRemote := remote.DetectRemoteEnv(); isRemote {
		rawStdin, _ := io.ReadAll(io.LimitReader(os.Stdin, 2<<20))
		code, _ := tryRemoteHook(event, name, rawStdin)
		return code
	}

	home := config.DefaultHome()
	eng := hooks.NewEngine(home)
	res := eng.Invoke(event, name, func() []byte {
		b, _ := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
		return b
	})
	if res.Stdout != "" {
		fmt.Print(res.Stdout)
	}
	if res.Stderr != "" {
		fmt.Fprint(os.Stderr, res.Stderr)
	}
	return res.ExitCode
}
