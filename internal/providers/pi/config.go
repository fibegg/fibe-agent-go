package pi

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// PiAgentDir resolves the Pi configuration/agent directory matching pi-config.ts.
func PiAgentDir() string {
	dir := os.Getenv("SESSION_DIR")
	if dir == "" {
		dir = os.Getenv("PI_CODING_AGENT_DIR")
	}
	if dir == "" {
		home := os.Getenv("HOME")
		if home == "" {
			home = "/home/node"
		}
		dir = filepath.Join(home, ".pi", "fibe-agent")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	return abs
}

// PiLiteral escapes '$' as '$$' and a leading '!' as '$!' so Pi treats Fibe-supplied values as literals.
func PiLiteral(value string) string {
	escaped := strings.ReplaceAll(value, "$", "$$")
	if strings.HasPrefix(escaped, "!") {
		escaped = "$!" + escaped[1:]
	}
	return escaped
}

// ReadPiConfig reads a JSON object config file, returning an empty map when ENOENT and an error on invalid JSON.
func ReadPiConfig(file string) (map[string]any, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{}, nil
		}
		return nil, errors.New("Invalid Pi configuration")
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, errors.New("Invalid Pi configuration")
	}
	obj, ok := parsed.(map[string]any)
	if !ok || obj == nil {
		return nil, errors.New("Invalid Pi configuration")
	}
	return obj, nil
}

// WritePiFile atomically writes a mode-0600 file inside a mode-0700 parent directory.
func WritePiFile(file, value string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	temp := file + "." + uuid.NewString()
	defer func() { _ = os.Remove(temp) }()

	f, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, wErr := f.WriteString(value)
	cErr := f.Close()
	if wErr != nil {
		return wErr
	}
	if cErr != nil {
		return cErr
	}
	return os.Rename(temp, file)
}
