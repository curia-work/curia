package gitsync

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"regexp"
	"strings"
)

// SecretFinding describes one potential credential or private key detected in a file to be pushed.
type SecretFinding struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Rule    string `json:"rule"`
	Preview string `json:"preview"`
	Commit  string `json:"commit,omitempty"`
}

type secretRule struct {
	name     string
	re       *regexp.Regexp
	group    int // submatch index containing the secret token (0 for full match)
	literals [][]byte
}

var secretRules = []secretRule{
	{
		name:     "private-key",
		re:       regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`),
		group:    0,
		literals: [][]byte{[]byte("-----BEGIN ")},
	},
	{
		name:     "github-token",
		re:       regexp.MustCompile(`(?:^|[^A-Za-z0-9_])(gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`),
		group:    1,
		literals: [][]byte{[]byte("ghp_"), []byte("gho_"), []byte("ghu_"), []byte("ghs_"), []byte("ghr_"), []byte("github_pat_")},
	},
	{
		name:     "api-secret-key",
		re:       regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(sk-(?:ant-|proj-)?[A-Za-z0-9_-]{20,})`),
		group:    1,
		literals: [][]byte{[]byte("sk-")},
	},
	{
		name:     "aws-access-key",
		re:       regexp.MustCompile(`(?:^|[^A-Za-z0-9])((?:AKIA|ASIA)[0-9A-Z]{16})(?:[^A-Za-z0-9]|$)`),
		group:    1,
		literals: [][]byte{[]byte("AKIA"), []byte("ASIA")},
	},
	{
		name:     "google-api-key",
		re:       regexp.MustCompile(`(?:^|[^A-Za-z0-9])(AIza[0-9A-Za-z_-]{35})(?:[^A-Za-z0-9_-]|$)`),
		group:    1,
		literals: [][]byte{[]byte("AIza")},
	},
	{
		name:     "slack-token",
		re:       regexp.MustCompile(`(?:^|[^A-Za-z0-9])(xox[baprs]-[0-9A-Za-z-]{10,})`),
		group:    1,
		literals: [][]byte{[]byte("xox")},
	},
	{
		name:     "gitlab-token",
		re:       regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(glpat-[A-Za-z0-9_-]{20,})`),
		group:    1,
		literals: [][]byte{[]byte("glpat-")},
	},
}

// ScanBytes runs lightweight static secret detection over content, returning findings with 1-based line numbers.
// It scans lines of arbitrary length (no bufio.Scanner token cap) and always redacts matched tokens in Preview.
func ScanBytes(relPath string, content []byte) []SecretFinding {
	if len(content) == 0 {
		return nil
	}
	var findings []SecretFinding
	lineNo := 0
	rem := content
	for len(rem) > 0 {
		lineNo++
		var line []byte
		if idx := bytes.IndexByte(rem, '\n'); idx >= 0 {
			line = rem[:idx]
			rem = rem[idx+1:]
		} else {
			line = rem
			rem = nil
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		findings = append(findings, scanLine(relPath, lineNo, line)...)
	}
	return findings
}

// ScanReader runs static secret detection over an arbitrary io.Reader line by line without any
// line-length cap, failing closed on any non-EOF read error.
func ScanReader(relPath string, r io.Reader) ([]SecretFinding, error) {
	if r == nil {
		return nil, nil
	}
	br := bufio.NewReaderSize(r, 64*1024)
	var findings []SecretFinding
	lineNo := 0
	for {
		line, err := br.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if len(line) > 0 {
			lineNo++
			line = bytes.TrimSuffix(line, []byte{'\n'})
			line = bytes.TrimSuffix(line, []byte{'\r'})
			findings = append(findings, scanLine(relPath, lineNo, line)...)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return findings, nil
}

func firstLiteralOffset(line []byte, literals [][]byte) int {
	best := -1
	for _, lit := range literals {
		if idx := bytes.Index(line, lit); idx >= 0 {
			if best < 0 || idx < best {
				best = idx
			}
		}
	}
	return best
}

func scanLine(relPath string, lineNo int, line []byte) []SecretFinding {
	if len(line) == 0 {
		return nil
	}
	var findings []SecretFinding
	for _, rule := range secretRules {
		sub := line
		if len(rule.literals) > 0 {
			off := firstLiteralOffset(line, rule.literals)
			if off < 0 {
				continue
			}
			// Preserve the preceding character (up to 4 bytes for a UTF-8 rune) so boundary
			// checks like `(?:^|[^A-Za-z0-9_])` behave identically to scanning the full line.
			start := off - 1
			for start > 0 && (line[start]&0xc0) == 0x80 {
				start--
			}
			if start > 0 {
				sub = line[start:]
			}
		}
		loc := rule.re.FindSubmatch(sub)
		if len(loc) == 0 {
			continue
		}
		raw := string(loc[0])
		if rule.group > 0 && rule.group < len(loc) {
			raw = string(loc[rule.group])
		}
		findings = append(findings, SecretFinding{
			Path:    relPath,
			Line:    lineNo,
			Rule:    rule.name,
			Preview: redactSecret(rule.name, raw),
		})
	}
	return findings
}

func redactSecret(ruleName, raw string) string {
	s := strings.TrimSpace(raw)
	if ruleName == "private-key" {
		return s
	}
	if len(s) <= 8 {
		return "****"
	}
	prefixLen := 4
	if strings.HasPrefix(s, "github_pat_") {
		prefixLen = 11
	} else if strings.HasPrefix(s, "sk-ant-") {
		prefixLen = 7
	} else if strings.HasPrefix(s, "sk-proj-") {
		prefixLen = 8
	} else if strings.HasPrefix(s, "glpat-") {
		prefixLen = 6
	}
	if prefixLen >= len(s)-2 {
		return s[:4] + "****"
	}
	return s[:prefixLen] + "****" + s[len(s)-2:]
}
