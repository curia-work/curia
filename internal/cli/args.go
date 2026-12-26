package cli

import (
	"fmt"
	"strings"
)

type parsedArgs struct {
	bools  map[string]bool
	values map[string]string
	multi  map[string][]string
	hasVal map[string]bool
	pos    []string
}

func isNegativeNumberArg(arg string) bool {
	if len(arg) < 2 || arg[0] != '-' {
		return false
	}
	for i := 1; i < len(arg); i++ {
		if arg[i] < '0' || arg[i] > '9' {
			return false
		}
	}
	return true
}

// parseFlexArgs parses flags regardless of whether they appear before or after positional args
// (matching Python argparse behavior). `shortAliases` maps short flags like "-a" to long names like "all".
func parseFlexArgs(args []string, boolFlags, valueFlags map[string]bool, shortAliases map[string]string) (*parsedArgs, error) {
	p := &parsedArgs{
		bools:  map[string]bool{},
		values: map[string]string{},
		multi:  map[string][]string{},
		hasVal: map[string]bool{},
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			p.pos = append(p.pos, args[i+1:]...)
			break
		}
		if arg == "-h" || arg == "--help" {
			p.bools["help"] = true
			continue
		}
		if strings.HasPrefix(arg, "--") && len(arg) > 2 {
			body := arg[2:]
			name, val, hasEq := strings.Cut(body, "=")
			if boolFlags[name] {
				if hasEq {
					p.bools[name] = val != "false" && val != "0"
				} else {
					p.bools[name] = true
				}
				continue
			}
			if valueFlags[name] {
				if hasEq {
					p.values[name] = val
					p.multi[name] = append(p.multi[name], val)
					p.hasVal[name] = true
				} else {
					if i+1 >= len(args) {
						return nil, fmt.Errorf("flag --%s requires a value", name)
					}
					i++
					p.values[name] = args[i]
					p.multi[name] = append(p.multi[name], args[i])
					p.hasVal[name] = true
				}
				continue
			}
			return nil, fmt.Errorf("unknown flag: --%s", name)
		}
		if strings.HasPrefix(arg, "-") && len(arg) == 2 {
			if target, ok := shortAliases[arg]; ok {
				if boolFlags[target] {
					p.bools[target] = true
					continue
				}
				if valueFlags[target] {
					if i+1 >= len(args) {
						return nil, fmt.Errorf("flag %s requires a value", arg)
					}
					i++
					p.values[target] = args[i]
					p.multi[target] = append(p.multi[target], args[i])
					p.hasVal[target] = true
					continue
				}
			}
			if isNegativeNumberArg(arg) {
				p.pos = append(p.pos, arg)
				continue
			}
			return nil, fmt.Errorf("unknown flag: %s", arg)
		}
		p.pos = append(p.pos, arg)
	}
	return p, nil
}
