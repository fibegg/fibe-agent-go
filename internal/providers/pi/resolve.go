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

	"golang.org/x/sys/unix"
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

// publishPi only receives a validated staging directory. Another Agent can
// share this cache, so re-check under a short publication lock before moving a
// broken version aside. Never displace a working copy or run npm under the lock.
func publishPi(root, staging, target, version string) error {
	if err := os.Rename(staging, target); err == nil {
		return nil
	}
	dir, err := os.Open(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	if installedPi(target, version) != "" {
		return nil
	}
	backup, err := os.MkdirTemp(root, ".repair-")
	if err != nil {
		return err
	}
	previous := filepath.Join(backup, "previous")
	if err := os.Rename(target, previous); err != nil {
		_ = os.Remove(backup)
		return err
	}
	if err := os.Rename(staging, target); err != nil && installedPi(target, version) == "" {
		// If the rename back also fails, leave the prior directory recoverable.
		_ = os.Rename(previous, target)
		_ = os.Remove(backup)
		return err
	}
	_ = os.RemoveAll(backup)
	return nil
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
			runErr = publishPi(root, staging, target, version)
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
	// npm runs inside the staging directory. Resolve its prefix from the
	// Agent's working directory before starting the shared install.
	root, err := filepath.Abs(filepath.Join(cacheHome, "fibe", "pi", nodePlatformArch()))
	if err != nil {
		return "", errors.New("Requested Pi version is unavailable")
	}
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
			installsMu.Lock()
			delete(installs, target)
			close(task.done)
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
