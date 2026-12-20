package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/fibegg/fibe-agent-go/internal/logger"
)

// FileBrowserConfig mirrors the fileBrowser section of <dir>/.fibe/settings.json.
type FileBrowserConfig struct {
	Exclude       []string `json:"exclude,omitempty"`
	ShowHidden    *bool    `json:"showHidden,omitempty"`
	VisibleHidden []string `json:"visibleHidden,omitempty"`
}

// DirectoryFibeSettings mirrors <dir>/.fibe/settings.json.
type DirectoryFibeSettings struct {
	FileBrowser *FileBrowserConfig `json:"fileBrowser,omitempty"`
}

// ResolvedFileBrowserSettings holds the merged file browser visibility and ignore sets.
type ResolvedFileBrowserSettings struct {
	IgnoredNames  map[string]bool
	VisibleHidden map[string]bool
	ShowHidden    bool
}

var (
	defaultIgnoredNames  = []string{"node_modules", ".git"}
	defaultVisibleHidden = []string{".claude", ".opencode"}
	fileBrowserLog       = logger.New("FibeSettings")
)

// LoadFileBrowserSettings reads <dir>/.fibe/settings.json and merges it with defaults.
// Missing files (ENOENT/ENOTDIR) return defaults silently; parse/read errors log a warning and return defaults.
func LoadFileBrowserSettings(dir string, readFn ...func(string) (string, error)) ResolvedFileBrowserSettings {
	reader := func(p string) (string, error) {
		b, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	if len(readFn) > 0 && readFn[0] != nil {
		reader = readFn[0]
	}

	var settings DirectoryFibeSettings
	settingsPath := filepath.Join(dir, ".fibe", "settings.json")
	content, err := reader(settingsPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			fileBrowserLog.Warn(fmt.Sprintf("Failed to parse .fibe/settings.json in %s: %v", dir, err))
		}
	} else {
		if err := json.Unmarshal([]byte(content), &settings); err != nil {
			fileBrowserLog.Warn(fmt.Sprintf("Failed to parse .fibe/settings.json in %s: %v", dir, err))
		}
	}

	ignored := make(map[string]bool, len(defaultIgnoredNames))
	for _, n := range defaultIgnoredNames {
		ignored[n] = true
	}
	visible := make(map[string]bool, len(defaultVisibleHidden))
	for _, n := range defaultVisibleHidden {
		visible[n] = true
	}
	showHidden := false

	if settings.FileBrowser != nil {
		for _, n := range settings.FileBrowser.Exclude {
			ignored[n] = true
		}
		for _, n := range settings.FileBrowser.VisibleHidden {
			visible[n] = true
		}
		if settings.FileBrowser.ShowHidden != nil {
			showHidden = *settings.FileBrowser.ShowHidden
		}
	}

	return ResolvedFileBrowserSettings{
		IgnoredNames:  ignored,
		VisibleHidden: visible,
		ShowHidden:    showHidden,
	}
}
