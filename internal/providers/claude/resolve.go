package claude

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

var (
	origHome   string
	origNvmDir string

	resolveMu      sync.Mutex
	cachedResolved bool
	cachedPath     string

	nvmSemverRe = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)`)
)

func init() {
	origHome = strings.TrimSpace(os.Getenv("HOME"))
	origNvmDir = strings.TrimSpace(os.Getenv("NVM_DIR"))
	if origNvmDir == "" && origHome != "" {
		origNvmDir = filepath.Join(origHome, ".nvm")
	}
}

func isExecutable(p string) bool {
	if p == "" {
		return false
	}
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return false
	}
	mode := info.Mode().Perm()
	if mode&0o111 == 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return true
	}
	euid := os.Geteuid()
	if euid == 0 {
		return mode&0o111 != 0
	}
	if uint32(euid) == st.Uid {
		return mode&0o100 != 0
	}
	egid := os.Getegid()
	if uint32(egid) == st.Gid {
		return mode&0o010 != 0
	}
	if groups, gErr := os.Getgroups(); gErr == nil {
		for _, g := range groups {
			if uint32(g) == st.Gid {
				return mode&0o010 != 0
			}
		}
	}
	return mode&0o001 != 0
}

func parseNVMSemver(name string) (int, int, int) {
	m := nvmSemverRe.FindStringSubmatch(name)
	if len(m) != 4 {
		return 0, 0, 0
	}
	maj, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	pat, _ := strconv.Atoi(m[3])
	return maj, min, pat
}

func nvmBinDirsFrom(nvmDir string) []string {
	if nvmDir == "" {
		return nil
	}
	versionsDir := filepath.Join(nvmDir, "versions", "node")
	entries, err := os.ReadDir(versionsDir)
	if err != nil {
		return nil
	}
	var versions []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "v") {
			versions = append(versions, entry.Name())
		}
	}
	sort.SliceStable(versions, func(i, j int) bool {
		aMaj, aMin, aPat := parseNVMSemver(versions[i])
		bMaj, bMin, bPat := parseNVMSemver(versions[j])
		if aMaj != bMaj {
			return aMaj > bMaj
		}
		if aMin != bMin {
			return aMin > bMin
		}
		return aPat > bPat
	})
	out := make([]string, 0, len(versions))
	for _, v := range versions {
		out = append(out, filepath.Join(versionsDir, v, "bin"))
	}
	return out
}

func nvmBinDirs() []string {
	return nvmBinDirsFrom(origNvmDir)
}

// ResolveClaude resolves and caches the Claude CLI binary path using a fail-closed
// CLAUDE_PATH override, PATH lookup, newest NVM Node versions, common install
// directories, and finally the bare "claude" command.
func ResolveClaude() (string, error) {
	resolveMu.Lock()
	defer resolveMu.Unlock()

	if cachedResolved {
		if cachedPath == "" {
			return "claude", nil
		}
		return cachedPath, nil
	}

	if override := strings.TrimSpace(os.Getenv("CLAUDE_PATH")); override != "" {
		if isExecutable(override) {
			cachedResolved = true
			cachedPath = override
			return override, nil
		}
		if _, err := os.Stat(override); err == nil {
			return "", fmt.Errorf("CLAUDE_PATH is set but is not executable: %s", override)
		}
		return "", fmt.Errorf("CLAUDE_PATH is set but does not exist: %s", override)
	}

	if found, err := exec.LookPath("claude"); err == nil && found != "" && isExecutable(found) {
		cachedResolved = true
		cachedPath = found
		return found, nil
	}

	var candidates []string
	for _, dir := range nvmBinDirs() {
		candidates = append(candidates, filepath.Join(dir, "claude"))
	}
	if origHome != "" {
		candidates = append(candidates, filepath.Join(origHome, ".npm", "bin", "claude"))
	}
	candidates = append(candidates,
		"/usr/local/bin/claude",
		"/usr/bin/claude",
		"/opt/homebrew/bin/claude",
	)

	for _, candidate := range candidates {
		if isExecutable(candidate) {
			cachedResolved = true
			cachedPath = candidate
			return candidate, nil
		}
	}

	cachedResolved = true
	cachedPath = ""
	return "claude", nil
}

// GetEnrichedPath prepends the CLAUDE_PATH parent directory (if set) and NVM bin
// directories (newest first) not already present in currentPath.
func GetEnrichedPath(currentPath string) string {
	return getEnrichedPathFrom(currentPath, origNvmDir)
}

func getEnrichedPathFrom(currentPath, nvmDir string) string {
	existing := make(map[string]bool)
	for _, part := range strings.Split(currentPath, ":") {
		if part != "" {
			existing[part] = true
		}
	}

	var extra []string
	if override := strings.TrimSpace(os.Getenv("CLAUDE_PATH")); override != "" {
		dir := filepath.Dir(override)
		if !existing[dir] {
			existing[dir] = true
			extra = append(extra, dir)
		}
	}

	for _, dir := range nvmBinDirsFrom(nvmDir) {
		if !existing[dir] {
			existing[dir] = true
			extra = append(extra, dir)
		}
	}

	if len(extra) == 0 {
		return currentPath
	}
	parts := append(extra, currentPath)
	return strings.Join(parts, ":")
}

// ResetResolveClaudeCache clears the cached Claude binary path. Intended for tests
// that mutate CLAUDE_PATH or PATH.
func ResetResolveClaudeCache() {
	resolveMu.Lock()
	cachedResolved = false
	cachedPath = ""
	resolveMu.Unlock()
}

// LaunchCommand returns the executable and argv needed to launch claudePath,
// wrapping JS/TS script entrypoints with "node" just like @anthropic-ai/claude-agent-sdk.
func LaunchCommand(claudePath string, flags []string) (string, []string) {
	switch strings.ToLower(filepath.Ext(claudePath)) {
	case ".js", ".mjs", ".tsx", ".ts", ".jsx":
		args := make([]string, 0, len(flags)+1)
		args = append(args, claudePath)
		args = append(args, flags...)
		return "node", args
	default:
		out := make([]string, len(flags))
		copy(out, flags)
		return claudePath, out
	}
}
