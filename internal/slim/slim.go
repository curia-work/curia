package slim

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/util"
)

const (
	DefaultMaxBytes       = 3072
	DefaultHeadLines      = 20
	DefaultTailLines      = 25
	DefaultMaxSignalLines = 15
	DefaultMaxLineRunes   = 280
)

var (
	safeLabelRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

	// Priority 1: errors, failures, panics, tracebacks, denials.
	signalErrorRe = regexp.MustCompile(`(?i)\b(?:error|err|fail|failed|failure|fatal|panic|exception|traceback|segfault|denied|refused|timed?\s*out)\b|---\s*FAIL:|error\[E\d+\]|^\s*[✗✘✕×]\s`)

	// Priority 2: warnings, test summaries, pass counts, HTTP status/URLs.
	signalInfoRe = regexp.MustCompile(`(?i)\b(?:warn|warning|pass|passed|summary|total|skipped|finished|built|http/[0-9.]+\s+[45]\d\d)\b|https?://\S+|test result:|Ran \d+ tests?`)
)

// Options configures command output slimming.
// Zero-valued HeadLines/TailLines backfill DefaultHeadLines/DefaultTailLines
// unless HeadLinesSet/TailLinesSet is true (to allow an explicit 0-line window).
type Options struct {
	Home           string
	MaxBytes       int
	HeadLines      int
	HeadLinesSet   bool
	TailLines      int
	TailLinesSet   bool
	Label          string
	MaxSignalLines int
	MaxLineRunes   int
	Zh             bool
	Now            func() time.Time
}

// Result describes the outcome of Process.
type Result struct {
	Output       string
	Slimmed      bool
	DumpPath     string
	TotalBytes   int
	TotalLines   int
	OmittedLines int
	SignalLines  int
}

func (o Options) withDefaults() Options {
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMaxBytes
	}
	if o.HeadLines < 0 || (o.HeadLines == 0 && !o.HeadLinesSet) {
		o.HeadLines = DefaultHeadLines
	}
	if o.TailLines < 0 || (o.TailLines == 0 && !o.TailLinesSet) {
		o.TailLines = DefaultTailLines
	}
	if o.MaxSignalLines <= 0 {
		o.MaxSignalLines = DefaultMaxSignalLines
	}
	if o.MaxLineRunes <= 0 {
		o.MaxLineRunes = DefaultMaxLineRunes
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// SanitizeLabel normalizes a dump filename label to safe ASCII tokens.
func SanitizeLabel(label string) string {
	s := strings.Trim(safeLabelRe.ReplaceAllString(strings.TrimSpace(label), "-"), ".-")
	if s == "" {
		return "cmd"
	}
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}

type signalHit struct {
	lineNum  int // 1-based
	priority int // 1 = error/fail, 2 = warn/summary/url
	text     string
}

// Process returns raw verbatim when len(raw) <= MaxBytes.
// When len(raw) > MaxBytes, it atomically writes the 100% raw bytes to
// <Home>/reports/slim-<ts>-<label>.log and returns a compact high-signal view
// containing head lines + extracted error/warning/summary/URL lines + tail lines + absolute path pointer.
func Process(raw []byte, opts Options) (Result, error) {
	opts = opts.withDefaults()
	totalBytes := len(raw)
	rawLines := util.SplitLines(string(raw))
	totalLines := len(rawLines)

	if totalBytes <= opts.MaxBytes {
		return Result{
			Output:     string(raw),
			Slimmed:    false,
			TotalBytes: totalBytes,
			TotalLines: totalLines,
		}, nil
	}

	now := opts.Now()
	label := SanitizeLabel(opts.Label)
	reportsDir := filepath.Join(opts.Home, "reports")
	tsPrefix := fmt.Sprintf("slim-%s-%06d", now.Format("20060102-150405"), now.Nanosecond()/1000)
	dumpPath, err := util.AtomicWriteUniqueFile(reportsDir, func(randHex string) string {
		return fmt.Sprintf("%s-%s-%s.log", tsPrefix, randHex, label)
	}, raw, 0o600, 0o700)
	if err != nil {
		return Result{}, fmt.Errorf("write slim dump in %s: %w", reportsDir, err)
	}

	cleanLines := util.SplitLines(util.StripANSI(string(raw)))
	n := len(cleanLines)
	if totalLines == 0 {
		totalLines = n
	}

	capLine := func(s string) string {
		return util.TruncateEllipsis(strings.TrimRight(s, " \t"), opts.MaxLineRunes)
	}

	var out []string
	omitted := 0
	signalCount := 0

	headN := opts.HeadLines
	tailN := opts.TailLines
	if headN+tailN >= n {
		// Few (or single) very long lines: show line-capped view so huge single-line JSON/logs stay compact.
		for _, l := range cleanLines {
			out = append(out, capLine(l))
		}
	} else {
		// Head section
		for i := 0; i < headN; i++ {
			out = append(out, capLine(cleanLines[i]))
		}

		// Middle section: scan for high-signal lines
		midStart := headN
		midEnd := n - tailN
		omitted = midEnd - midStart

		seen := make(map[string]bool)
		var hits []signalHit
		for i := midStart; i < midEnd; i++ {
			trimmed := strings.TrimSpace(cleanLines[i])
			if trimmed == "" {
				continue
			}
			prio := 0
			if signalErrorRe.MatchString(trimmed) {
				prio = 1
			} else if signalInfoRe.MatchString(trimmed) {
				prio = 2
			}
			if prio == 0 {
				continue
			}
			norm := strings.Join(strings.Fields(trimmed), " ")
			if seen[norm] {
				continue
			}
			seen[norm] = true
			hits = append(hits, signalHit{
				lineNum:  i + 1,
				priority: prio,
				text:     capLine(trimmed),
			})
		}

		if len(hits) > opts.MaxSignalLines {
			// Prioritize errors/failures first, then preserve chronological order.
			sort.SliceStable(hits, func(i, j int) bool {
				if hits[i].priority != hits[j].priority {
					return hits[i].priority < hits[j].priority
				}
				return hits[i].lineNum < hits[j].lineNum
			})
			hits = hits[:opts.MaxSignalLines]
			sort.Slice(hits, func(i, j int) bool {
				return hits[i].lineNum < hits[j].lineNum
			})
		}
		signalCount = len(hits)

		if signalCount > 0 {
			if opts.Zh {
				out = append(out, fmt.Sprintf("… [中间省略 %d 行；关键摘录 %d 行] …", omitted, signalCount))
			} else {
				out = append(out, fmt.Sprintf("... [%d middle lines omitted; %d key lines extracted] ...", omitted, signalCount))
			}
			for _, h := range hits {
				out = append(out, fmt.Sprintf("[L%d] %s", h.lineNum, h.text))
			}
			if opts.Zh {
				out = append(out, "… [以上为中间关键摘录，以下为末尾输出] …")
			} else {
				out = append(out, "... [end of extracted lines; tail follows] ...")
			}
		} else {
			if opts.Zh {
				out = append(out, fmt.Sprintf("… [中间省略 %d 行] …", omitted))
			} else {
				out = append(out, fmt.Sprintf("... [%d middle lines omitted] ...", omitted))
			}
		}

		// Tail section
		for i := midEnd; i < n; i++ {
			out = append(out, capLine(cleanLines[i]))
		}
	}

	kb := float64(totalBytes) / 1024.0
	if opts.Zh {
		out = append(out, fmt.Sprintf("完整输出 (%.1f KB, %d 行): %s", kb, totalLines, dumpPath))
	} else {
		out = append(out, fmt.Sprintf("Full output (%.1f KB, %d lines): %s", kb, totalLines, dumpPath))
	}

	return Result{
		Output:       strings.Join(out, "\n") + "\n",
		Slimmed:      true,
		DumpPath:     dumpPath,
		TotalBytes:   totalBytes,
		TotalLines:   totalLines,
		OmittedLines: omitted,
		SignalLines:  signalCount,
	}, nil
}
