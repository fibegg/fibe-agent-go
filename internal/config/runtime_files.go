package config

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/fibegg/fibe-agent-go/internal/logger"
)

const (
	runtimeFilesEnvKey = "AGENT_RUNTIME_FILES_JSON"
)

var runtimeFilesLog = logger.New("RuntimeFiles")

type runtimeFileEntry struct {
	Path      string
	Format    string
	Operation string
	Mode      any
	Content   any
}

func runtimeDataDir() string {
	if dir, ok := os.LookupEnv("DATA_DIR"); ok {
		return dir
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "data"
	}
	return filepath.Join(cwd, "data")
}

func runtimeSafeRoots() []string {
	cwd, _ := os.Getwd()
	candidates := []string{os.Getenv("HOME"), runtimeDataDir(), cwd}
	roots := make([]string, 0, len(candidates))
	for _, root := range candidates {
		if strings.TrimSpace(root) == "" {
			continue
		}
		if abs, err := filepath.Abs(root); err == nil {
			roots = append(roots, abs)
		} else {
			roots = append(roots, filepath.Clean(root))
		}
	}
	return roots
}

func isPathInside(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != "" && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel)
}

func resolveSafeRuntimePath(rawPath string) (string, bool) {
	if strings.TrimSpace(rawPath) == "" || strings.ContainsRune(rawPath, 0) || !filepath.IsAbs(rawPath) {
		return "", false
	}
	resolved, err := filepath.Abs(rawPath)
	if err != nil {
		resolved = filepath.Clean(rawPath)
	}
	for _, root := range runtimeSafeRoots() {
		if isPathInside(resolved, root) {
			return resolved, true
		}
	}
	return "", false
}

func parseRuntimeMode(raw any, fallback os.FileMode) os.FileMode {
	switch v := raw.(type) {
	case int:
		return os.FileMode(v)
	case int64:
		return os.FileMode(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return os.FileMode(n)
		}
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v {
			return os.FileMode(int64(v))
		}
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			if n, err := strconv.ParseInt(trimmed, 8, 64); err == nil {
				return os.FileMode(n)
			}
		}
	}
	return fallback
}

func readExistingJSONObject(p string) map[string]any {
	data, err := os.ReadFile(p)
	if err != nil {
		return map[string]any{}
	}
	parsed, err := decodeJSONAny(data)
	if err != nil {
		return map[string]any{}
	}
	if obj, ok := parsed.(map[string]any); ok && obj != nil {
		return obj
	}
	return map[string]any{}
}

func writeJSONRuntimeFile(p string, entry runtimeFileEntry) (bool, error) {
	contentObj, ok := entry.Content.(map[string]any)
	if !ok || contentObj == nil {
		runtimeFilesLog.Warn(fmt.Sprintf("Skipping JSON runtime file with non-object content: %s", p))
		return false, nil
	}

	mode := parseRuntimeMode(entry.Mode, 0o600)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return false, err
	}

	out := contentObj
	if entry.Operation != "overwrite" {
		out = deepMergeRecords(readExistingJSONObject(p), contentObj)
	}

	encoded, err := marshalJSONIndent(out)
	if err != nil {
		return false, err
	}
	encoded = append(encoded, '\n')
	if err := os.WriteFile(p, encoded, mode); err != nil {
		return false, err
	}
	if err := os.Chmod(p, mode); err != nil {
		return false, err
	}
	return true, nil
}

func writeTextRuntimeFile(p string, entry runtimeFileEntry) (bool, error) {
	contentStr, ok := entry.Content.(string)
	if !ok {
		runtimeFilesLog.Warn(fmt.Sprintf("Skipping text runtime file with non-string content: %s", p))
		return false, nil
	}

	if entry.Operation == "write_if_missing" {
		if _, err := os.Stat(p); err == nil {
			return false, nil
		}
	}

	mode := parseRuntimeMode(entry.Mode, 0o644)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(p, []byte(contentStr), mode); err != nil {
		return false, err
	}
	if err := os.Chmod(p, mode); err != nil {
		return false, err
	}
	return true, nil
}

func parseRuntimeFilesPayload(raw string) ([]runtimeFileEntry, bool) {
	parsed, err := decodeJSONAny([]byte(raw))
	if err != nil {
		return nil, false
	}
	obj, ok := parsed.(map[string]any)
	if !ok || obj == nil {
		return nil, false
	}
	filesRaw, ok := obj["files"].([]any)
	if !ok {
		return nil, false
	}

	entries := make([]runtimeFileEntry, 0, len(filesRaw))
	for _, item := range filesRaw {
		rec, ok := item.(map[string]any)
		if !ok || rec == nil {
			entries = append(entries, runtimeFileEntry{})
			continue
		}
		var e runtimeFileEntry
		if p, ok := rec["path"].(string); ok {
			e.Path = p
		}
		if f, ok := rec["format"].(string); ok {
			e.Format = f
		}
		if op, ok := rec["operation"].(string); ok {
			e.Operation = op
		}
		e.Mode = rec["mode"]
		e.Content = rec["content"]
		entries = append(entries, e)
	}
	return entries, true
}

// WriteRuntimeFiles decodes AGENT_RUNTIME_FILES_JSON, validates paths and formats,
// writes runtime config files with exact permissions, and returns the count written.
func WriteRuntimeFiles() int {
	raw := os.Getenv(runtimeFilesEnvKey)
	if strings.TrimSpace(raw) == "" {
		return 0
	}

	entries, ok := parseRuntimeFilesPayload(raw)
	if !ok {
		runtimeFilesLog.Warn(fmt.Sprintf("%s could not be parsed", runtimeFilesEnvKey))
		return 0
	}

	written := 0
	for _, entry := range entries {
		safePath, valid := resolveSafeRuntimePath(entry.Path)
		if !valid {
			display := entry.Path
			if display == "" {
				display = "(blank)"
			}
			runtimeFilesLog.Warn(fmt.Sprintf("Skipping unsafe runtime file path: %s", display))
			continue
		}

		format := entry.Format
		if format == "" {
			format = "text"
		}

		var (
			changed bool
			err     error
		)
		if format == "json" {
			changed, err = writeJSONRuntimeFile(safePath, entry)
		} else {
			changed, err = writeTextRuntimeFile(safePath, entry)
		}
		if err != nil {
			runtimeFilesLog.Error(fmt.Sprintf("Failed to write runtime file %s: %v", safePath, err))
			continue
		}
		if changed {
			written++
		}
	}

	return written
}
