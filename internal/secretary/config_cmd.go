package secretary

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/util"
)

// ConfigPath returns `<home>/config.json`.
func (c *Controller) ConfigPath() string {
	return filepath.Join(c.Home, "config.json")
}

// GetConfigKey reads a top-level or dot-separated key from `<home>/config.json`.
func (c *Controller) GetConfigKey(key string) (any, bool, error) {
	raw, err := ReadConfigRaw(c.Home)
	if err != nil {
		return nil, false, err
	}
	parts := strings.Split(strings.TrimSpace(key), ".")
	var cur any = raw
	for _, p := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false, nil
		}
		v, exists := m[p]
		if !exists {
			return nil, false, nil
		}
		cur = v
	}
	return cur, true, nil
}

// SetConfigKey atomically sets a top-level or dot-separated key in `<home>/config.json`.
func (c *Controller) SetConfigKey(key string, val any) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return fmt.Errorf("config key must not be empty")
	}
	if key == "secretary_agent" {
		if s, ok := val.(string); ok {
			if _, err := ValidateSecretaryAgent(s); err != nil {
				return err
			}
		}
	}
	raw, err := ReadConfigRaw(c.Home)
	if err != nil {
		return err
	}
	parts := strings.Split(key, ".")
	cur := raw
	for i := 0; i < len(parts)-1; i++ {
		p := parts[i]
		sub, ok := cur[p].(map[string]any)
		if !ok || sub == nil {
			sub = map[string]any{}
			cur[p] = sub
		}
		cur = sub
	}
	cur[parts[len(parts)-1]] = val
	return writeConfigRaw(c.Home, raw)
}

// UnsetConfigKey atomically removes a key from `<home>/config.json`.
func (c *Controller) UnsetConfigKey(key string) (bool, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return false, fmt.Errorf("config key must not be empty")
	}
	raw, err := ReadConfigRaw(c.Home)
	if err != nil {
		return false, err
	}
	parts := strings.Split(key, ".")
	cur := raw
	for i := 0; i < len(parts)-1; i++ {
		sub, ok := cur[parts[i]].(map[string]any)
		if !ok || sub == nil {
			return false, nil
		}
		cur = sub
	}
	leaf := parts[len(parts)-1]
	if _, exists := cur[leaf]; !exists {
		return false, nil
	}
	delete(cur, leaf)
	return true, writeConfigRaw(c.Home, raw)
}

// ValidateConfig checks `<home>/config.json` syntax and core invariants.
func (c *Controller) ValidateConfig() []string {
	var problems []string
	p := c.ConfigPath()
	b, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return []string{fmt.Sprintf("read %s: %v", p, err)}
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return []string{fmt.Sprintf("invalid JSON in %s: %v", p, err)}
	}
	if raw == nil {
		return []string{"config.json root must be a JSON object"}
	}
	cfg := config.Load(c.Home)
	if _, err := ValidateSecretaryAgent(cfg.SecretaryAgent); err != nil {
		problems = append(problems, err.Error())
	}
	if cfg.DaemonPort < 0 || cfg.DaemonPort > 65535 {
		problems = append(problems, fmt.Sprintf("invalid daemon_port %d", cfg.DaemonPort))
	}
	return problems
}

// ParseTypedValue parses a CLI string value into bool/int/float/JSON-array/JSON-object/string.
func ParseTypedValue(raw string) any {
	s := strings.TrimSpace(raw)
	switch s {
	case "true":
		return true
	case "false":
		return false
	case "null":
		return nil
	}
	if (strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]")) ||
		(strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}")) ||
		(strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`)) {
		var parsed any
		if json.Unmarshal([]byte(s), &parsed) == nil {
			return parsed
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && strings.Contains(s, ".") {
		return f
	}
	return raw
}

func writeConfigRaw(home string, raw map[string]any) error {
	b, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	return util.AtomicWriteFile(filepath.Join(home, "config.json"), append(b, '\n'), 0o600, 0o700)
}
