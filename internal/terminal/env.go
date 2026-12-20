package terminal

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	// DefaultCols and DefaultRows match attach-websocket-server.ts initial PTY size.
	DefaultCols = 80
	DefaultRows = 24

	// MinCols and MinRows match terminal.service.ts safe lower bounds.
	MinCols = 10
	MinRows = 5

	// MaxCols and MaxRows prevent uint16 overflow or abusive winsize ioctls.
	MaxCols = 1000
	MaxRows = 500

	// DefaultDataDir matches terminal.service.ts DEFAULT_DATA_DIR.
	DefaultDataDir = "/app/data"
	// RuntimeFibeBinRelativeDir matches terminal.service.ts RUNTIME_FIBE_BIN_RELATIVE_DIR.
	RuntimeFibeBinRelativeDir = ".fibe/bin"
	// GhWrapperDirEnv matches github-git-credentials.ts GH_WRAPPER_DIR_ENV.
	GhWrapperDirEnv = "FIBE_GH_WRAPPER_DIR"
)

// ClampDimensions clamps cols and rows to safe PTY bounds [MinCols..MaxCols] x [MinRows..MaxRows].
func ClampDimensions(cols, rows int) (int, int) {
	if cols < MinCols {
		cols = MinCols
	} else if cols > MaxCols {
		cols = MaxCols
	}
	if rows < MinRows {
		rows = MinRows
	} else if rows > MaxRows {
		rows = MaxRows
	}
	return cols, rows
}

// ResolveShell discovers the shell binary: $SHELL -> platform candidates -> "sh".
func ResolveShell() string {
	return ResolveShellFromEnv(os.Getenv("SHELL"))
}

// ResolveShellFromEnv resolves the shell using the provided SHELL value before checking standard paths.
func ResolveShellFromEnv(configuredShell string) string {
	if s := strings.TrimSpace(configuredShell); s != "" {
		return s
	}
	if runtime.GOOS == "windows" {
		return "powershell.exe"
	}
	for _, candidate := range []string{
		"/bin/bash",
		"/usr/bin/bash",
		"/bin/zsh",
		"/usr/bin/zsh",
		"/bin/sh",
		"/usr/bin/sh",
	} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return "sh"
}

// ResolveCwd returns the preferred working directory (cwd -> $PLAYGROUNDS_DIR -> <processCwd>/playground),
// creating it if missing and falling back to os.Getwd() on failure.
func ResolveCwd(cwd string) string {
	procCwd, _ := os.Getwd()
	preferred := strings.TrimSpace(cwd)
	if preferred == "" {
		preferred = strings.TrimSpace(os.Getenv("PLAYGROUNDS_DIR"))
	}
	if preferred == "" && procCwd != "" {
		preferred = filepath.Join(procCwd, "playground")
	}
	if preferred != "" {
		if err := os.MkdirAll(preferred, 0o755); err == nil {
			if st, statErr := os.Stat(preferred); statErr == nil && st.IsDir() {
				return preferred
			}
		}
	}
	if procCwd != "" {
		return procCwd
	}
	return os.TempDir()
}

// WithGhWrapper places ghWrapperDir at the very front of pathVal (deduplicated) when set,
// matching github-git-credentials.ts withGhWrapper.
func WithGhWrapper(pathVal, ghWrapperDir string) string {
	dir := strings.TrimSpace(ghWrapperDir)
	if dir == "" {
		return pathVal
	}
	sep := string(os.PathListSeparator)
	parts := strings.Split(pathVal, sep)
	out := make([]string, 0, len(parts)+1)
	out = append(out, dir)
	for _, entry := range parts {
		if entry != "" && entry != dir {
			out = append(out, entry)
		}
	}
	return strings.Join(out, sep)
}

// BuildEnv constructs the PTY child environment matching terminal.service.ts:
// inherits baseEnv (or os.Environ() if nil), prepends <DATA_DIR>/.fibe/bin and /usr/local/bin
// (plus FIBE_GH_WRAPPER_DIR via WithGhWrapper) to PATH, and sets TERM/COLORTERM.
func BuildEnv(baseEnv []string) []string {
	if baseEnv == nil {
		baseEnv = os.Environ()
	}

	envMap := make(map[string]string, len(baseEnv)+4)
	order := make([]string, 0, len(baseEnv)+4)
	setKey := func(k, v string) {
		if _, exists := envMap[k]; !exists {
			order = append(order, k)
		}
		envMap[k] = v
	}

	for _, kv := range baseEnv {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			setKey(kv[:idx], kv[idx+1:])
		}
	}

	dataDir := envMap["DATA_DIR"]
	if dataDir == "" {
		dataDir = DefaultDataDir
	}
	runtimeFibeBinDir := dataDir + "/" + RuntimeFibeBinRelativeDir

	sep := string(os.PathListSeparator)
	var pathParts []string
	pathParts = append(pathParts, runtimeFibeBinDir, "/usr/local/bin")
	if existingPath := envMap["PATH"]; existingPath != "" {
		pathParts = append(pathParts, existingPath)
	}
	finalPath := WithGhWrapper(strings.Join(pathParts, sep), envMap[GhWrapperDirEnv])

	setKey("PATH", finalPath)
	setKey("TERM", "xterm-256color")
	setKey("COLORTERM", "truecolor")

	result := make([]string, 0, len(order))
	for _, k := range order {
		result = append(result, k+"="+envMap[k])
	}
	return result
}
