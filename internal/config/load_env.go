package config

import (
	"os"
	"path/filepath"
	"strings"
)

// LoadDevEnv loads <cwd>/.env into unset environment variables when NODE_ENV != "production".
// Missing or unreadable .env files are silently ignored.
func LoadDevEnv() {
	if os.Getenv("NODE_ENV") == "production" {
		return
	}
	cwd, err := os.Getwd()
	if err != nil {
		return
	}
	data, err := os.ReadFile(filepath.Join(cwd, ".env"))
	if err != nil {
		return
	}
	for k, v := range parseDotEnv(string(data)) {
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
}

// parseDotEnv parses dotenv-formatted text matching Node's dotenv package semantics.
func parseDotEnv(src string) map[string]string {
	out := make(map[string]string)
	src = strings.TrimPrefix(src, "\uFEFF")
	src = strings.ReplaceAll(src, "\r\n", "\n")
	src = strings.ReplaceAll(src, "\r", "\n")

	i := 0
	n := len(src)
	for i < n {
		// Skip leading spaces/tabs/empty lines.
		for i < n && (src[i] == ' ' || src[i] == '\t' || src[i] == '\n') {
			i++
		}
		if i >= n {
			break
		}
		// Comment line.
		if src[i] == '#' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}

		// Optional "export " prefix.
		if strings.HasPrefix(src[i:], "export") && i+6 < n && (src[i+6] == ' ' || src[i+6] == '\t') {
			i += 6
			for i < n && (src[i] == ' ' || src[i] == '\t') {
				i++
			}
		}

		// Read key until '=', ':', or '\n'.
		keyStart := i
		for i < n && src[i] != '=' && src[i] != '\n' {
			i++
		}
		if i >= n || src[i] != '=' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		key := strings.TrimSpace(src[keyStart:i])
		i++ // skip '='
		if key == "" {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}

		// Skip horizontal whitespace before value.
		for i < n && (src[i] == ' ' || src[i] == '\t') {
			i++
		}
		if i >= n || src[i] == '\n' {
			out[key] = ""
			continue
		}

		var val string
		quote := src[i]
		if quote == '"' || quote == '\'' || quote == '`' {
			i++
			var sb strings.Builder
			for i < n {
				ch := src[i]
				if ch == quote {
					i++
					break
				}
				if quote == '"' && ch == '\\' && i+1 < n {
					next := src[i+1]
					switch next {
					case 'n':
						sb.WriteByte('\n')
						i += 2
						continue
					case 'r':
						sb.WriteByte('\r')
						i += 2
						continue
					case 't':
						sb.WriteByte('\t')
						i += 2
						continue
					case '"', '\\':
						sb.WriteByte(next)
						i += 2
						continue
					}
				}
				sb.WriteByte(ch)
				i++
			}
			val = sb.String()
			// Skip remainder of line after closing quote.
			for i < n && src[i] != '\n' {
				i++
			}
		} else {
			valStart := i
			for i < n && src[i] != '\n' && src[i] != '#' {
				i++
			}
			val = strings.TrimSpace(src[valStart:i])
			for i < n && src[i] != '\n' {
				i++
			}
		}

		out[key] = val
	}
	return out
}

// LoadFibeEnv applies unified settings, exports PLAYGROUNDS_DIR, and propagates local
// path env vars into fibe MCP entries inside MCP_CONFIG_JSON.
func LoadFibeEnv() error {
	if err := ApplyFibeSettings(); err != nil {
		return err
	}
	cfg, err := NewConfigService()
	if err != nil {
		return err
	}
	_ = os.Setenv("PLAYGROUNDS_DIR", cfg.GetPlaygroundsDir())
	ShareLocalMcpEnvironment()
	return nil
}

// ShareLocalMcpEnvironment copies non-empty PLAYGROUNDS_DIR, HOST_ROOT, HOST_ROOT_DOMAIN,
// and HOST_URL_SCHEME from process env into matching fibe / fibe.exe "mcp serve" entries
// in MCP_CONFIG_JSON when missing or blank.
func ShareLocalMcpEnvironment() {
	raw := os.Getenv("MCP_CONFIG_JSON")
	if raw == "" {
		return
	}
	parsed, err := decodeJSONAny([]byte(raw))
	if err != nil {
		return
	}
	manifest, ok := parsed.(map[string]any)
	if !ok || manifest == nil {
		return
	}

	servers := manifest
	if nested, ok := manifest["mcpServers"].(map[string]any); ok && nested != nil {
		servers = nested
	}

	sharedKeys := []string{
		"PLAYGROUNDS_DIR",
		"HOST_ROOT",
		"HOST_ROOT_DOMAIN",
		"HOST_URL_SCHEME",
	}

	changed := false
	for _, entryVal := range servers {
		entry, ok := entryVal.(map[string]any)
		if !ok || entry == nil {
			continue
		}
		cmd, ok := entry["command"].(string)
		if !ok {
			continue
		}
		base := filepath.Base(cmd)
		if base != "fibe" && base != "fibe.exe" {
			continue
		}
		argsRaw, ok := entry["args"].([]any)
		if !ok || !hasMcpServeArgs(argsRaw) {
			continue
		}

		var envMap map[string]any
		if rawEnv, hasEnv := entry["env"]; hasEnv {
			typed, isObj := rawEnv.(map[string]any)
			if !isObj || typed == nil {
				continue
			}
			envMap = make(map[string]any, len(typed)+len(sharedKeys))
			for k, v := range typed {
				envMap[k] = v
			}
		} else {
			envMap = make(map[string]any, len(sharedKeys))
		}

		for _, key := range sharedKeys {
			value := os.Getenv(key)
			if strings.TrimSpace(value) == "" {
				continue
			}
			explicit, isStr := envMap[key].(string)
			if isStr && strings.TrimSpace(explicit) != "" {
				continue
			}
			envMap[key] = value
			changed = true
		}
		entry["env"] = envMap
	}

	if changed {
		if b, err := marshalJSON(manifest); err == nil {
			_ = os.Setenv("MCP_CONFIG_JSON", string(b))
		}
	}
}

func hasMcpServeArgs(args []any) bool {
	for i := 0; i+1 < len(args); i++ {
		a, okA := args[i].(string)
		b, okB := args[i+1].(string)
		if okA && okB && a == "mcp" && b == "serve" {
			return true
		}
	}
	return false
}
