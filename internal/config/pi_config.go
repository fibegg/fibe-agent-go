package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// PiAgentDir resolves the Pi agent configuration directory from SESSION_DIR,
// PI_CODING_AGENT_DIR, or <HOME>/.pi/fibe-agent.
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
		return filepath.Clean(dir)
	}
	return abs
}

// PiLiteral escapes Fibe-supplied literal values so Pi does not evaluate
// $VAR interpolations or leading !command expressions.
func PiLiteral(value string) string {
	escaped := strings.ReplaceAll(value, "$", "$$")
	if strings.HasPrefix(escaped, "!") {
		escaped = "$!" + escaped[1:]
	}
	return escaped
}

// ReadPiConfig loads a JSON object from file. Missing files return an empty map;
// invalid JSON or non-object content returns an error ("Invalid Pi configuration").
func ReadPiConfig(file string) (map[string]any, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{}, nil
		}
		return nil, errors.New("Invalid Pi configuration")
	}
	parsed, err := decodeJSONAny(data)
	if err != nil {
		return nil, errors.New("Invalid Pi configuration")
	}
	obj, ok := parsed.(map[string]any)
	if !ok || obj == nil {
		return nil, errors.New("Invalid Pi configuration")
	}
	return obj, nil
}

// WritePiFile atomically writes value to file using a 0700 parent directory
// and an exclusive 0600 temporary file renamed into place.
func WritePiFile(file string, value string) error {
	return writePrivateConfig(file, value)
}

func writePrivateConfig(file string, value string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	temp := file + "." + uuid.NewString()
	defer func() {
		_ = os.Remove(temp)
	}()

	f, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(value); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(temp, 0o600); err != nil {
		return err
	}
	return os.Rename(temp, file)
}
