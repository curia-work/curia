package remote

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultSSHPort           = 22
	DefaultConnectTimeout    = 15 * time.Second
	DefaultKeepaliveInterval = 15 * time.Second
	DefaultKeepaliveCountMax = 3
	maxIncludeDepth          = 4
)

// JumpHop represents one hop in an OpenSSH ProxyJump chain (`[user@]host[:port]`).
type JumpHop struct {
	Raw  string
	User string
	Host string
	Port int
}

// ResolvedSSHConfig holds the effective OpenSSH parameters resolved for a target.
type ResolvedSSHConfig struct {
	Alias                 string
	HostName              string
	User                  string
	Port                  int
	IdentityFiles         []string
	ProxyJump             []JumpHop
	ConnectTimeout        time.Duration
	ServerAliveInterval   time.Duration
	ServerAliveCountMax   int
	StrictHostKeyChecking string // "yes", "no", "accept-new"
	UserKnownHostsFiles   []string
	ForwardAgent          bool
}

// Address returns host:port formatted for net.Dial (IPv6-safe).
func (c ResolvedSSHConfig) Address() string {
	host := c.HostName
	if host == "" {
		host = c.Alias
	}
	port := c.Port
	if port <= 0 {
		port = DefaultSSHPort
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return fmt.Sprintf("[%s]:%d", host, port)
	}
	return fmt.Sprintf("%s:%d", host, port)
}

// CanonicalHostKey returns the canonical host identity key per docs/contracts/remote-host-mux-v1.md §1.
func (c ResolvedSSHConfig) CanonicalHostKey() string {
	jumps := make([]string, len(c.ProxyJump))
	for i, j := range c.ProxyJump {
		jumps[i] = j.Raw
	}
	ids := append([]string(nil), c.IdentityFiles...)
	sort.Strings(ids)
	return fmt.Sprintf("%s@%s:%d|id=%s|jump=%s",
		c.User, strings.ToLower(c.HostName), c.Port,
		strings.Join(ids, ","), strings.Join(jumps, ","))
}

// ValidateSSHTarget rejects option-injection targets (leading '-', whitespace, or control chars).
func ValidateSSHTarget(target string) error {
	if target == "" {
		return fmt.Errorf("ssh target must not be empty")
	}
	if strings.HasPrefix(target, "-") {
		return fmt.Errorf("invalid ssh target %q: must not start with '-'", target)
	}
	for _, r := range target {
		if r <= 0x20 || r == 0x7f {
			return fmt.Errorf("invalid ssh target %q: contains whitespace or control character", target)
		}
	}
	return nil
}

// ParseTargetSpec splits `[user@]host[:port]` into its parts.
func ParseTargetSpec(spec string) (usr, host string, port int, err error) {
	if err := ValidateSSHTarget(spec); err != nil {
		return "", "", 0, err
	}
	rest := spec
	if idx := strings.LastIndexByte(rest, '@'); idx >= 0 {
		usr = rest[:idx]
		rest = rest[idx+1:]
	}
	if rest == "" {
		return "", "", 0, fmt.Errorf("invalid ssh target %q: empty host", spec)
	}
	if strings.HasPrefix(rest, "[") {
		closeIdx := strings.IndexByte(rest, ']')
		if closeIdx < 0 {
			return "", "", 0, fmt.Errorf("invalid ssh target %q: unclosed bracket", spec)
		}
		host = rest[1:closeIdx]
		after := rest[closeIdx+1:]
		if strings.HasPrefix(after, ":") {
			p, perr := strconv.Atoi(after[1:])
			if perr != nil || p <= 0 || p > 65535 {
				return "", "", 0, fmt.Errorf("invalid ssh target %q: bad port", spec)
			}
			port = p
		}
		return usr, host, port, nil
	}
	if idx := strings.LastIndexByte(rest, ':'); idx >= 0 && strings.IndexByte(rest, ':') == idx {
		p, perr := strconv.Atoi(rest[idx+1:])
		if perr == nil && p > 0 && p <= 65535 {
			host = rest[:idx]
			port = p
			return usr, host, port, nil
		}
	}
	return usr, rest, 0, nil
}

// ParseProxyJump parses an OpenSSH ProxyJump directive (`hop1,hop2` or `none`).
func ParseProxyJump(raw string) []JumpHop {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "none") {
		return nil
	}
	parts := strings.Split(trimmed, ",")
	out := make([]JumpHop, 0, len(parts))
	for _, seg := range parts {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		u, h, p, err := ParseTargetSpec(seg)
		if err != nil {
			continue
		}
		out = append(out, JumpHop{Raw: seg, User: u, Host: h, Port: p})
	}
	return out
}

// ExpandTilde expands a leading `~` or `~/` using homeDir.
func ExpandTilde(p, homeDir string) string {
	if p == "" {
		return p
	}
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	if p == "~" {
		return homeDir
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(homeDir, p[2:])
	}
	return p
}

type rawHostBlock struct {
	patterns   []string
	directives map[string][]string
}

// SSHConfig represents a parsed OpenSSH config file (with Include expansion).
type SSHConfig struct {
	blocks  []rawHostBlock
	homeDir string
}

// LoadDefaultSSHConfig loads ~/.ssh/config if present (returns empty config if absent).
func LoadDefaultSSHConfig() *SSHConfig {
	home, _ := os.UserHomeDir()
	return LoadSSHConfigFile(filepath.Join(home, ".ssh", "config"), home)
}

// LoadSSHConfigFile loads an OpenSSH config file from configPath.
func LoadSSHConfigFile(configPath, homeDir string) *SSHConfig {
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return &SSHConfig{homeDir: homeDir}
	}
	return ParseSSHConfig(string(data), filepath.Dir(configPath), homeDir)
}

// ParseSSHConfig parses OpenSSH config text with Include expansion relative to baseDir.
func ParseSSHConfig(content, baseDir, homeDir string) *SSHConfig {
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	if baseDir == "" {
		baseDir = filepath.Join(homeDir, ".ssh")
	}
	return &SSHConfig{
		blocks:  parseRawBlocks(content, baseDir, homeDir, 0),
		homeDir: homeDir,
	}
}

// ConcreteAliases returns all concrete (non-wildcard, non-negated) Host aliases
// declared in the config (including Included files) in first-seen order.
func (c *SSHConfig) ConcreteAliases() []string {
	if c == nil {
		return nil
	}
	var aliases []string
	seen := map[string]bool{}
	for _, blk := range c.blocks {
		for _, tok := range blk.patterns {
			if tok != "" && !strings.HasPrefix(tok, "!") && !strings.ContainsAny(tok, "*?") && !seen[tok] {
				seen[tok] = true
				aliases = append(aliases, tok)
			}
		}
	}
	return aliases
}

// Resolve resolves effective SSH settings for target (supporting `[user@]alias[:port]`).
// OpenSSH semantics: first-match-wins for scalar options; IdentityFile accumulates.
func (c *SSHConfig) Resolve(target string) (ResolvedSSHConfig, error) {
	explicitUser, alias, explicitPort, err := ParseTargetSpec(target)
	if err != nil {
		return ResolvedSSHConfig{}, err
	}

	res := ResolvedSSHConfig{
		Alias:                 alias,
		Port:                  DefaultSSHPort,
		ConnectTimeout:        DefaultConnectTimeout,
		ServerAliveInterval:   DefaultKeepaliveInterval,
		ServerAliveCountMax:   DefaultKeepaliveCountMax,
		StrictHostKeyChecking: "yes",
	}

	var (
		hasHostName       bool
		hasUser           bool
		hasPort           bool
		hasProxyJump      bool
		hasConnectTimeout bool
		hasAliveInterval  bool
		hasAliveCountMax  bool
		hasStrictHostKey  bool
		hasForwardAgent   bool
		seenIDs           = map[string]bool{}
		seenKnownHosts    = map[string]bool{}
	)

	if c != nil {
		for _, blk := range c.blocks {
			if !matchHostPatterns(alias, blk.patterns) {
				continue
			}
			d := blk.directives
			if !hasHostName && len(d["hostname"]) > 0 {
				res.HostName = strings.ReplaceAll(d["hostname"][0], "%h", alias)
				hasHostName = true
			}
			if !hasUser && len(d["user"]) > 0 {
				res.User = d["user"][0]
				hasUser = true
			}
			if !hasPort && len(d["port"]) > 0 {
				if p, err := strconv.Atoi(d["port"][0]); err == nil && p > 0 && p <= 65535 {
					res.Port = p
					hasPort = true
				}
			}
			if !hasProxyJump && len(d["proxyjump"]) > 0 {
				res.ProxyJump = ParseProxyJump(d["proxyjump"][0])
				hasProxyJump = true
			}
			if !hasConnectTimeout && len(d["connecttimeout"]) > 0 {
				if sec, err := strconv.Atoi(d["connecttimeout"][0]); err == nil && sec > 0 {
					res.ConnectTimeout = time.Duration(sec) * time.Second
					hasConnectTimeout = true
				}
			}
			if !hasAliveInterval && len(d["serveraliveinterval"]) > 0 {
				if sec, err := strconv.Atoi(d["serveraliveinterval"][0]); err == nil && sec >= 0 {
					res.ServerAliveInterval = time.Duration(sec) * time.Second
					hasAliveInterval = true
				}
			}
			if !hasAliveCountMax && len(d["serveralivecountmax"]) > 0 {
				if n, err := strconv.Atoi(d["serveralivecountmax"][0]); err == nil && n > 0 {
					res.ServerAliveCountMax = n
					hasAliveCountMax = true
				}
			}
			if !hasStrictHostKey && len(d["stricthostkeychecking"]) > 0 {
				val := strings.ToLower(strings.TrimSpace(d["stricthostkeychecking"][0]))
				switch val {
				case "yes", "no", "accept-new", "ask":
					res.StrictHostKeyChecking = val
					hasStrictHostKey = true
				}
			}
			if !hasForwardAgent && len(d["forwardagent"]) > 0 {
				res.ForwardAgent = strings.EqualFold(d["forwardagent"][0], "yes")
				hasForwardAgent = true
			}
			for _, idf := range d["identityfile"] {
				exp := ExpandTilde(idf, c.homeDir)
				if exp != "" && !seenIDs[exp] {
					seenIDs[exp] = true
					res.IdentityFiles = append(res.IdentityFiles, exp)
				}
			}
			for _, kh := range d["userknownhostsfile"] {
				for _, tok := range tokenizePatterns(kh) {
					if strings.EqualFold(tok, "none") {
						continue
					}
					exp := ExpandTilde(tok, c.homeDir)
					if exp != "" && !seenKnownHosts[exp] {
						seenKnownHosts[exp] = true
						res.UserKnownHostsFiles = append(res.UserKnownHostsFiles, exp)
					}
				}
			}
		}
	}

	if res.HostName == "" {
		res.HostName = alias
	}
	if explicitUser != "" {
		res.User = explicitUser
	}
	if res.User == "" {
		if u, err := user.Current(); err == nil && u.Username != "" {
			res.User = u.Username
		} else {
			res.User = os.Getenv("USER")
		}
	}
	if explicitPort > 0 {
		res.Port = explicitPort
	}
	homeDir := ""
	if c != nil {
		homeDir = c.homeDir
	}
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	if len(res.UserKnownHostsFiles) == 0 && homeDir != "" {
		res.UserKnownHostsFiles = []string{filepath.Join(homeDir, ".ssh", "known_hosts")}
	}
	return res, nil
}

func wildcardMatch(pattern, s string) bool {
	var b strings.Builder
	b.WriteString("(?i)^")
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		switch ch {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteByte('.')
		default:
			b.WriteString(regexp.QuoteMeta(string(ch)))
		}
	}
	b.WriteByte('$')
	re, err := regexp.Compile(b.String())
	if err != nil {
		return false
	}
	return re.MatchString(s)
}

func matchHostPatterns(alias string, patterns []string) bool {
	matchedPositive := false
	for _, raw := range patterns {
		if raw == "" {
			continue
		}
		if strings.HasPrefix(raw, "!") {
			neg := raw[1:]
			if neg != "" && wildcardMatch(neg, alias) {
				return false
			}
		} else if wildcardMatch(raw, alias) {
			matchedPositive = true
		}
	}
	return matchedPositive
}

func stripInlineComment(line string) string {
	inQuotes := false
	var quoteChar byte
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if (ch == '"' || ch == '\'') && (!inQuotes || quoteChar == ch) {
			inQuotes = !inQuotes
			if inQuotes {
				quoteChar = ch
			} else {
				quoteChar = 0
			}
			continue
		}
		if ch == '#' && !inQuotes {
			return line[:i]
		}
	}
	return line
}

var directiveRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9_-]*)\s*(?:=|\s+)\s*(.+)$`)

func splitDirective(line string) (string, string, bool) {
	trimmed := strings.TrimSpace(stripInlineComment(line))
	if trimmed == "" {
		return "", "", false
	}
	m := directiveRe.FindStringSubmatch(trimmed)
	if len(m) != 3 {
		return "", "", false
	}
	key := strings.ToLower(m[1])
	val := strings.TrimSpace(m[2])
	if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
		val = val[1 : len(val)-1]
	}
	return key, val, true
}

func tokenizePatterns(raw string) []string {
	var tokens []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				cur.WriteByte(ch)
			}
			continue
		}
		switch ch {
		case '"', '\'':
			quote = ch
		case ' ', '\t':
			if cur.Len() > 0 {
				tokens = append(tokens, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

func resolveIncludePaths(includeSpec, baseDir, homeDir string) []string {
	var resolved []string
	for _, tok := range tokenizePatterns(includeSpec) {
		exp := ExpandTilde(tok, homeDir)
		full := exp
		if !filepath.IsAbs(full) {
			full = filepath.Join(baseDir, full)
		}
		if strings.ContainsAny(full, "*?") {
			matches, err := filepath.Glob(full)
			if err != nil {
				continue
			}
			sort.Strings(matches)
			for _, m := range matches {
				if st, err := os.Stat(m); err == nil && !st.IsDir() {
					resolved = append(resolved, m)
				}
			}
		} else {
			if st, err := os.Stat(full); err == nil && !st.IsDir() {
				resolved = append(resolved, full)
			}
		}
	}
	return resolved
}

func parseRawBlocks(content, baseDir, homeDir string, depth int) []rawHostBlock {
	var blocks []rawHostBlock
	var current *rawHostBlock
	insideMatch := false

	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		key, val, ok := splitDirective(rawLine)
		if !ok {
			continue
		}
		if key == "include" && depth < maxIncludeDepth && baseDir != "" {
			for _, file := range resolveIncludePaths(val, baseDir, homeDir) {
				if incData, err := os.ReadFile(file); err == nil {
					blocks = append(blocks, parseRawBlocks(string(incData), filepath.Dir(file), homeDir, depth+1)...)
				}
			}
			continue
		}
		if key == "host" {
			insideMatch = false
			blocks = append(blocks, rawHostBlock{
				patterns:   tokenizePatterns(val),
				directives: map[string][]string{},
			})
			current = &blocks[len(blocks)-1]
			continue
		}
		if key == "match" {
			insideMatch = true
			current = nil
			continue
		}
		if insideMatch {
			continue
		}
		if current == nil {
			blocks = append(blocks, rawHostBlock{
				patterns:   []string{"*"},
				directives: map[string][]string{},
			})
			current = &blocks[len(blocks)-1]
		}
		current.directives[key] = append(current.directives[key], val)
	}
	return blocks
}
