package playgrounds

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	// LocalPlaygroundsDirMissingCode is the structured CLI error code when local playgrounds dir does not exist.
	LocalPlaygroundsDirMissingCode = "LOCAL_PLAYGROUNDS_DIR_MISSING"
)

// BaseLocalPlaygroundsArgs are the leading args passed to the `fibe` CLI.
var BaseLocalPlaygroundsArgs = []string{"--output", "json", "local", "playgrounds"}

// LocalPlaygroundName models entries from `fibe --output json local playgrounds info --view names`.
type LocalPlaygroundName struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
	Spec string `json:"spec,omitempty"`
	Path string `json:"path,omitempty"`
}

// LocalPlaygroundURL models entries from `fibe --output json local playgrounds info --view urls`.
type LocalPlaygroundURL struct {
	Service string `json:"service"`
	URL     string `json:"url"`
}

// LocalPlaygroundRepo models entries from `fibe --output json local playgrounds info --view repos`.
type LocalPlaygroundRepo struct {
	ID         string `json:"id,omitempty"`
	Service    string `json:"service"`
	Repository string `json:"repository,omitempty"`
	Branch     string `json:"branch,omitempty"`
	LinkPath   string `json:"link_path"`
	Target     string `json:"target"`
	RepoRoot   string `json:"repo_root"`
}

// LocalPlaygroundMount models entries from `fibe --output json local playgrounds info --view mounts`.
type LocalPlaygroundMount struct {
	Service string `json:"service,omitempty"`
	Mount   string `json:"mount,omitempty"`
}

// LocalPlaygroundsRunner executes `fibe local playgrounds` CLI commands with exact environment
// overrides and error classification matching local-playgrounds-cli.ts.
type LocalPlaygroundsRunner struct {
	config ConfigProvider
	runner CommandRunner
	binary string
}

// NewLocalPlaygroundsRunner creates a runner backed by config and runner (defaults to ExecCommandRunner).
func NewLocalPlaygroundsRunner(config ConfigProvider, runner CommandRunner) *LocalPlaygroundsRunner {
	if runner == nil {
		runner = ExecCommandRunner{}
	}
	return &LocalPlaygroundsRunner{
		config: config,
		runner: runner,
		binary: "fibe",
	}
}

// SetBinary overrides the executable name (defaults to "fibe").
func (r *LocalPlaygroundsRunner) SetBinary(binary string) {
	if strings.TrimSpace(binary) != "" {
		r.binary = binary
	}
}

// Run invokes `fibe --output json local playgrounds <args...>` with HOST_ROOT and optional HOST_ROOT_DOMAIN.
func (r *LocalPlaygroundsRunner) Run(ctx context.Context, args []string, timeout time.Duration) (string, error) {
	hostRoot := "/opt/fibe"
	var rootDomain string
	if r.config != nil {
		if hr := strings.TrimSpace(r.config.GetHostRoot()); hr != "" {
			hostRoot = hr
		}
		rootDomain = strings.TrimSpace(r.config.GetHostRootDomain())
	}

	absHostRoot, err := filepath.Abs(hostRoot)
	if err != nil {
		absHostRoot = hostRoot
	}
	targetBase := filepath.Join(absHostRoot, "playgrounds")

	env := withEnvOverrides(os.Environ(), map[string]string{
		"HOST_ROOT": targetBase,
	})
	if rootDomain != "" {
		env = withEnvOverrides(env, map[string]string{
			"HOST_ROOT_DOMAIN": rootDomain,
		})
	}

	fullArgs := make([]string, 0, len(BaseLocalPlaygroundsArgs)+len(args))
	fullArgs = append(fullArgs, BaseLocalPlaygroundsArgs...)
	fullArgs = append(fullArgs, args...)

	res, err := r.runner.Run(ctx, r.binary, fullArgs, CommandOptions{
		Env:     env,
		Timeout: timeout,
	})
	if err != nil {
		return "", err
	}
	return res.Stdout, nil
}

// IsLocalPlaygroundsUnavailableError matches local-playgrounds-cli.ts:
// true when the fibe binary is missing (ENOENT / ErrNotFound) or stderr JSON reports LOCAL_PLAYGROUNDS_DIR_MISSING.
func IsLocalPlaygroundsUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) {
		return true
	}
	return cliErrorCode(err) == LocalPlaygroundsDirMissingCode
}

func cliErrorCode(err error) string {
	var cmdErr *CommandError
	if !errors.As(err, &cmdErr) {
		return ""
	}
	stderr := strings.TrimSpace(cmdErr.Stderr)
	if stderr == "" {
		return ""
	}
	var payload struct {
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(stderr), &payload) != nil || payload.Error == nil {
		return ""
	}
	return payload.Error.Code
}

func withEnvOverrides(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, replace := overrides[k]; replace {
				continue
			}
		}
		out = append(out, entry)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}
