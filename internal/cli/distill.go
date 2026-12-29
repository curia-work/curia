package cli

import (
	"fmt"
	"os"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/distill"
	"github.com/curia-work/curia/internal/secretary"
)

const distillUsageText = `usage: curia distill [--since 7d] [--dump-only] [--output PATH] [--dry-run] [--no-discuss] [--no-inbox]

Extract zero-noise face-to-face secretary dialogs (user prompts + surface secretary replies only)
and spawn a distill-<YYYYMMDD> worker to propose personal handbook (~/.curia/handbook.md) updates.

Options:
  --since DURATION   time window to extract (default: 7d; examples: 24h, 7d, 14d, 30d, 2026-12-22)
  --dump-only        output clean dialog Markdown with compression stats to stdout (or --output) without spawning a worker
  -o, --output PATH  write clean-dialog.md to PATH (with --dump-only or overriding default work path)
  --dry-run          extract stats and print the rendered distill worker brief without writing files or spawning
  --no-discuss       exclude --discuss worker sessions
  --no-inbox         exclude offline inbox user messages
  -h, --help         show this help message and exit
`

// runDistill implements `curia distill`.
func runDistill(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{
			"dump-only":  true,
			"dry-run":    true,
			"no-discuss": true,
			"no-inbox":   true,
		},
		map[string]bool{
			"since":  true,
			"output": true,
		},
		map[string]string{
			"-o": "output",
		},
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "distill: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Print(distillUsageText)
		return 0
	}
	if len(pa.pos) > 0 {
		fmt.Fprintf(os.Stderr, "distill: unexpected positional argument %q (run 'curia distill --help')\n", pa.pos[0])
		return 2
	}

	since := distill.DefaultSince
	if pa.hasVal["since"] {
		since = pa.values["since"]
	}

	ctrl := secretary.NewController(config.DefaultHome())
	_, err = ctrl.RunDistill(secretary.DistillOptions{
		Since:          since,
		DumpOnly:       pa.bools["dump-only"],
		OutputPath:     pa.values["output"],
		DryRun:         pa.bools["dry-run"],
		IncludeDiscuss: !pa.bools["no-discuss"],
		IncludeInbox:   !pa.bools["no-inbox"],
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "distill: %v\n", err)
		return 1
	}
	return 0
}
