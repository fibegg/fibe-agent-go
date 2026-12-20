package pi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

const piPackageName = "@earendil-works/pi-coding-agent"

var (
	stableSemverRe = regexp.MustCompile(`^(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)$`)

	installsMu sync.Mutex
	installs   = make(map[string]*installTask)
)

type installTask struct {
	done chan struct{}
	path string
	err  error
}

func nodePlatformArch() string {
	plat := runtime.GOOS
	if plat == "windows" {
		plat = "win32"
	}
	arch := runtime.GOARCH
	switch arch {
	case "amd64":
		arch = "x64"
	case "386":
		arch = "ia32"
	}
	return plat + "-" + arch
}

func installedPi(prefix, version string) string {
	modules := filepath.Join(prefix, "node_modules")
	raw, err := os.ReadFile(filepath.Join(modules, piPackageName, "package.json"))
	if err != nil {
		return ""
	}
	var manifest struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &manifest) != nil {
		return ""
	}
	if manifest.Name != piPackageName || manifest.Version != version {
		return ""
	}
	bin := filepath.Join(modules, ".bin", "pi")
	info, err := os.Stat(bin)
	if err != nil || info.IsDir() {
		return ""
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return ""
	}
	return bin
}

func installPi(root, target, version string) (string, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("Could not install requested Pi version %s", version)
	}
	staging, err := os.MkdirTemp(root, ".install-")
	if err != nil {
		return "", fmt.Errorf("Could not install requested Pi version %s", version)
	}
	defer func() { _ = os.RemoveAll(staging) }()

	installCtx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	cmd := exec.CommandContext(
		installCtx,
		"npm",
		"install",
		"--prefix", staging,
		"--no-save",
		"--package-lock=false",
		"--ignore-scripts",
		"--no-audit",
		"--no-fund",
		"--fetch-retries=1",
		piPackageName+"@"+version,
	)
	cmd.Dir = staging

	runErr := cmd.Run()
	if runErr == nil {
		if installedPi(staging, version) == "" {
			runErr = errors.New("Invalid Pi package")
		} else {
			runErr = os.Rename(staging, target)
		}
	}
	if runErr != nil {
		// Another process may have published the same directory first.
		if bin := installedPi(target, version); bin != "" {
			return bin, nil
		}
		return "", fmt.Errorf("Could not install requested Pi version %s", version)
	}

	bin := installedPi(target, version)
	if bin == "" {
		return "", errors.New("Requested Pi version is unavailable")
	}
	return bin, nil
}

// ResolvePi returns "pi" when PI_VERSION is unset, or resolves/installs the exact stable version into cache.
func ResolvePi(ctx context.Context) (string, error) {
	version := strings.TrimSpace(os.Getenv("PI_VERSION"))
	if version == "" {
		return "pi", nil
	}
	if !stableSemverRe.MatchString(version) {
		return "", errors.New("PI_VERSION must be an exact stable version")
	}

	cacheHome := os.Getenv("XDG_CACHE_HOME")
	if cacheHome == "" {
		home, _ := os.UserHomeDir()
		if home == "" {
			home = os.Getenv("HOME")
		}
		cacheHome = filepath.Join(home, ".cache")
	}
	root := filepath.Join(cacheHome, "fibe", "pi", nodePlatformArch())
	target := filepath.Join(root, version)
	if existing := installedPi(target, version); existing != "" {
		return existing, nil
	}

	installsMu.Lock()
	task, exists := installs[target]
	if !exists {
		task = &installTask{done: make(chan struct{})}
		installs[target] = task
		go func() {
			p, err := installPi(root, target, version)
			task.path = p
			task.err = err
			close(task.done)
			installsMu.Lock()
			delete(installs, target)
			installsMu.Unlock()
		}()
	}
	installsMu.Unlock()

	if ctx == nil {
		<-task.done
		return task.path, task.err
	}
	select {
	case <-task.done:
		return task.path, task.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
