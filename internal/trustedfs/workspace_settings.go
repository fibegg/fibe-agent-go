package trustedfs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/fibegg/fibe-agent-go/internal/logger"
)

var (
	// DefaultIgnoredNames are always excluded from listings and trustedfs access.
	DefaultIgnoredNames = []string{"node_modules", ".git"}
	// DefaultVisibleHidden are dot-prefixed entries shown even when ShowHidden is false.
	DefaultVisibleHidden = []string{".claude", ".opencode"}

	settingsLog = logger.New("FibeSettings")
)

// FileBrowserSettings models the `fileBrowser` object in `.fibe/settings.json`.
type FileBrowserSettings struct {
	Exclude       []string `json:"exclude,omitempty"`
	ShowHidden    *bool    `json:"showHidden,omitempty"`
	VisibleHidden []string `json:"visibleHidden,omitempty"`
}

// WorkspaceSettingsFile models `.fibe/settings.json`.
type WorkspaceSettingsFile struct {
	FileBrowser *FileBrowserSettings `json:"fileBrowser,omitempty"`
}

// ResolvedWorkspaceSettings contains merged defaults and overrides from `.fibe/settings.json`.
type ResolvedWorkspaceSettings struct {
	IgnoredNames  map[string]bool
	VisibleHidden map[string]bool
	ShowHidden    bool
}

// IgnoredNamesSlice returns the ignored names as a slice suitable for Scope.IgnoredNames.
func (s ResolvedWorkspaceSettings) IgnoredNamesSlice() []string {
	out := make([]string, 0, len(s.IgnoredNames))
	for name := range s.IgnoredNames {
		out = append(out, name)
	}
	return out
}

// IsHidden reports whether a directory entry name should be hidden from file tree listings.
// Note: dotfiles not in IgnoredNames remain directly readable via file read endpoints.
func (s ResolvedWorkspaceSettings) IsHidden(name string) bool {
	return strings.HasPrefix(name, ".") && !s.ShowHidden && !s.VisibleHidden[name]
}

// ShouldSkipEntry reports whether an entry should be omitted from tree/stats/folder listings.
func (s ResolvedWorkspaceSettings) ShouldSkipEntry(name string) bool {
	return s.IsHidden(name) || s.IgnoredNames[name]
}

// LoadWorkspaceSettings loads `<dir>/.fibe/settings.json` using readFn (or os.ReadFile if nil).
// Missing or invalid files fall back cleanly to defaults, matching fibe-settings.ts.
func LoadWorkspaceSettings(dir string, readFn func(path string) (string, error)) ResolvedWorkspaceSettings {
	if readFn == nil {
		readFn = func(path string) (string, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			return string(b), nil
		}
	}

	var parsed WorkspaceSettingsFile
	settingsPath := filepath.Join(dir, ".fibe", "settings.json")
	content, err := readFn(settingsPath)
	if err != nil {
		if !IsNotFound(err) && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ENOTDIR) {
			settingsLog.Warn(fmt.Sprintf("Failed to parse .fibe/settings.json in %s: %s", dir, err.Error()))
		}
	} else {
		if uerr := json.Unmarshal([]byte(content), &parsed); uerr != nil {
			settingsLog.Warn(fmt.Sprintf("Failed to parse .fibe/settings.json in %s: %s", dir, uerr.Error()))
		}
	}

	ignored := make(map[string]bool, len(DefaultIgnoredNames))
	for _, n := range DefaultIgnoredNames {
		ignored[n] = true
	}
	visible := make(map[string]bool, len(DefaultVisibleHidden))
	for _, n := range DefaultVisibleHidden {
		visible[n] = true
	}
	showHidden := false

	if parsed.FileBrowser != nil {
		for _, n := range parsed.FileBrowser.Exclude {
			ignored[n] = true
		}
		for _, n := range parsed.FileBrowser.VisibleHidden {
			visible[n] = true
		}
		if parsed.FileBrowser.ShowHidden != nil {
			showHidden = *parsed.FileBrowser.ShowHidden
		}
	}

	return ResolvedWorkspaceSettings{
		IgnoredNames:  ignored,
		VisibleHidden: visible,
		ShowHidden:    showHidden,
	}
}

// LoadWorkspaceSettingsTrusted reads `<root>/.fibe/settings.json` using the bootstrap
// trustedfs scope `{Root: root, IgnoredNames: [".git", "node_modules"]}`.
func LoadWorkspaceSettingsTrusted(ctx context.Context, root string) ResolvedWorkspaceSettings {
	baseScope := Scope{
		Root:         root,
		IgnoredNames: DefaultIgnoredNames,
	}
	return LoadWorkspaceSettings(root, func(targetPath string) (string, error) {
		rel, err := filepath.Rel(root, targetPath)
		if err != nil {
			return "", err
		}
		b, err := ReadTrustedFile(ctx, baseScope, rel)
		if err != nil {
			return "", err
		}
		return string(b), nil
	})
}
