package gitsync

import (
	"bufio"
	"bytes"
	"regexp"
	"strings"
)

// SecretFinding describes one potential credential or private key detected in a file to be pushed.
type SecretFinding struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Rule    string `json:"rule"`
	Preview string `json:"preview"`
}

type secretRule struct {
	name  string
	re    *regexp.Regexp
	group int // submatch index containing the secret token (0 for full match)
}

var secretRules = []secretRule{
	{
		name:  "private-key",
		re:    regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`),
		group: 0,
	},
	{
		name:  "github-token",
		re:    regexp.MustCompile(`(?:^|[^A-Za-z0-9_])(gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`),
		group: 1,
	},
	{
		name:  "api-secret-key",
		re:    regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(sk-(?:ant-|proj-)?[A-Za-z0-9_-]{20,})`),
		group: 1,
	},
	{
		name:  "aws-access-key",
		re:    regexp.MustCompile(`(?:^|[^A-Za-z0-9])((?:AKIA|ASIA)[0-9A-Z]{16})(?:[^A-Za-z0-9]|$)`),
		group: 1,
	},
	{
		name:  "google-api-key",
		re:    regexp.MustCompile(`(?:^|[^A-Za-z0-9])(AIza[0-9A-Za-z_-]{35})(?:[^A-Za-z0-9_-]|$)`),
		group: 1,
	},
	{
		name:  "slack-token",
		re:    regexp.MustCompile(`(?:^|[^A-Za-z0-9])(xox[baprs]-[0-9A-Za-z-]{10,})`),
		group: 1,
	},
	{
		name:  "gitlab-token",
		re:    regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])(glpat-[A-Za-z0-9_-]{20,})`),
		group: 1,
	},
}

// ScanBytes runs lightweight static secret detection over content, returning findings with 1-based line numbers.
// Matched tokens are always redacted in Preview so raw secrets are never echoed into logs.
func ScanBytes(relPath string, content []byte) []SecretFinding {
	if len(content) == 0 {
		return nil
	}
	sc := bufio.NewScanner(bytes.NewReader(content))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var findings []SecretFinding
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := sc.Text()
		for _, rule := range secretRules {
			loc := rule.re.FindStringSubmatch(line)
			if len(loc) == 0 {
				continue
			}
			raw := loc[0]
			if rule.group > 0 && rule.group < len(loc) {
				raw = loc[rule.group]
			}
			findings = append(findings, SecretFinding{
				Path:    relPath,
				Line:    lineNo,
				Rule:    rule.name,
				Preview: redactSecret(rule.name, raw),
			})
		}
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
