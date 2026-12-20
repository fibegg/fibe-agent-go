package config

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/fibegg/fibe-agent-go/internal/logger"
)

const base64CredentialPrefix = "__fibe_base64__:"

var credentialsLog = logger.New("Credentials")

// LoadInjectedCredentials writes stored-agent credential files from AGENT_CREDENTIALS_JSON
// into SESSION_DIR with mode 0600, returning true if at least one file was injected.
func LoadInjectedCredentials() bool {
	raw := os.Getenv("AGENT_CREDENTIALS_JSON")
	if strings.TrimSpace(raw) == "" {
		return false
	}

	sessionDir := os.Getenv("SESSION_DIR")
	if sessionDir == "" {
		credentialsLog.Warn("AGENT_CREDENTIALS_JSON is set but SESSION_DIR is not. Skipping injection.")
		return false
	}

	parsed, err := decodeJSONAny([]byte(raw))
	if err != nil {
		credentialsLog.Error(fmt.Sprintf("Failed to parse AGENT_CREDENTIALS_JSON: %v", err))
		return false
	}

	credentialFiles, ok := parsed.(map[string]any)
	if !ok || credentialFiles == nil {
		credentialsLog.Error("AGENT_CREDENTIALS_JSON must be a JSON object { filename: content }")
		return false
	}

	if len(credentialFiles) == 0 {
		credentialsLog.Warn("AGENT_CREDENTIALS_JSON is empty object. Skipping.")
		return false
	}

	if _, err := os.Stat(sessionDir); os.IsNotExist(err) {
		if mkErr := os.MkdirAll(sessionDir, 0o755); mkErr != nil {
			credentialsLog.Error(fmt.Sprintf("Failed to create session directory %s: %v", sessionDir, mkErr))
			return false
		}
		credentialsLog.Log(fmt.Sprintf("Created session directory: %s", sessionDir))
	}

	keys := make([]string, 0, len(credentialFiles))
	for k := range credentialFiles {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	injectedCount := 0
	for _, filename := range keys {
		content := credentialFiles[filename]
		targetPath, ok := resolveCredentialPath(sessionDir, filename)
		if !ok {
			credentialsLog.Warn(fmt.Sprintf("Skipping suspicious filename: %s", filename))
			continue
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			credentialsLog.Error(fmt.Sprintf("Failed to write %s: %v", targetPath, err))
			continue
		}
		data := credentialContentBytes(content)
		if err := os.WriteFile(targetPath, data, 0o600); err != nil {
			credentialsLog.Error(fmt.Sprintf("Failed to write %s: %v", targetPath, err))
			continue
		}
		if err := os.Chmod(targetPath, 0o600); err != nil {
			credentialsLog.Error(fmt.Sprintf("Failed to write %s: %v", targetPath, err))
			continue
		}
		injectedCount++
	}

	if injectedCount > 0 {
		credentialsLog.Log(fmt.Sprintf("Injected %d credential file(s) from stored Agent.", injectedCount))
	}
	return injectedCount > 0
}

func credentialContentBytes(content any) []byte {
	var val string
	if content != nil {
		if s, ok := formatScalarValue(content); ok {
			val = s
		} else {
			val = fmt.Sprint(content)
		}
	}
	if !strings.HasPrefix(val, base64CredentialPrefix) {
		return []byte(val)
	}
	encoded := strings.TrimPrefix(val, base64CredentialPrefix)
	if decoded, err := base64.StdEncoding.DecodeString(encoded); err == nil {
		return decoded
	}
	// Fallback for unpadded base64 strings (matching Node Buffer.from(..., 'base64')).
	cleaned := strings.TrimRight(strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, encoded), "=")
	if decoded, err := base64.RawStdEncoding.DecodeString(cleaned); err == nil {
		return decoded
	}
	return []byte{}
}

func resolveCredentialPath(sessionDir, filename string) (string, bool) {
	normalizedName := strings.ReplaceAll(filename, "\\", "/")
	if normalizedName == "" || strings.HasPrefix(normalizedName, "/") || filepath.IsAbs(normalizedName) {
		return "", false
	}

	rootPath, err := filepath.Abs(sessionDir)
	if err != nil {
		rootPath = filepath.Clean(sessionDir)
	}
	targetPath := filepath.Clean(filepath.Join(rootPath, normalizedName))
	if targetPath == rootPath {
		return "", false
	}
	if !strings.HasPrefix(targetPath, rootPath+string(filepath.Separator)) {
		return "", false
	}
	return targetPath, true
}
