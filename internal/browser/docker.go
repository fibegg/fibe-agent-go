package browser

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

// Pin the fc9708db-ls71 index. The Host Docker daemon selects its native manifest.
const image = "lscr.io/linuxserver/chromium@sha256:4b5f249b3f48ed0cd1908c97f8005e59cad9486cff28614299d9fb2f139e5cbd"
const ownerLabel = "gg.fibe.agent-browser"

type Options struct {
	ID, Data, Host, Policy, Image      string
	Startup, Handoff, Ticket, Shutdown time.Duration
	CPUs, MemoryMiB                    int
	progress                           func(string)
}

func duration(name string, fallback time.Duration) time.Duration {
	raw := os.Getenv(name)
	if raw == "" {
		raw = os.Getenv(strings.Replace(name, "FIBE_", "AGENT_", 1))
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return fallback
}

// A deployment can lower resource ceilings for a smaller Host.
func budget(key string, ceiling int) int {
	n, err := strconv.Atoi(os.Getenv(key))
	if err != nil || n <= 0 || n > ceiling {
		return ceiling
	}
	return n
}

func FromEnvironment(id, data string) Options {
	policy := os.Getenv("FIBE_BROWSER_POLICY")
	if policy == "" {
		policy = os.Getenv("AGENT_BROWSER_POLICY")
	}
	return Options{ID: id, Data: data, Host: os.Getenv("FIBE_HOST_ID"), Policy: policy,
		CPUs: budget("AGENT_BROWSER_CPUS", 2), MemoryMiB: budget("AGENT_BROWSER_MEMORY_MIB", 2048),
		Image: image, Startup: duration("FIBE_BROWSER_START_TIMEOUT", 5*time.Minute), Handoff: duration("FIBE_BROWSER_HANDOFF_TIMEOUT", 10*time.Minute),
		Ticket: duration("FIBE_BROWSER_TICKET_TTL", time.Minute), Shutdown: duration("FIBE_BROWSER_STOP_TIMEOUT", 15*time.Second)}
}

var numeric = regexp.MustCompile("^[1-9][0-9]*$")

// EnabledForProcess applies the same policy to provider-specific inline MCP launches.
func EnabledForProcess() bool {
	return os.Getenv("AGENT_PASSWORD") != "" && FromEnvironment(os.Getenv("FIBE_AGENT_ID"), os.Getenv("DATA_DIR")).enabled()
}

func (o Options) enabled() bool {
	if !numeric.MatchString(o.ID) || !numeric.MatchString(o.Host) || filepath.Clean(o.Data) != "/app/data" {
		return false
	}
	owner := os.Getenv("FIBE_OWNER_TYPE")
	switch o.Policy {
	case "":
		return owner == "" || owner == "Player" || owner == "Team"
	case "trusted_single_user":
		// Respect an existing explicit restriction when an Agent moves to a Team.
		return owner == "" || owner == "Player"
	default: // disabled or an unrecognized policy
		return false
	}
}

func (o Options) dir() string   { return filepath.Join(o.Data, o.ID, "browser") }
func (o Options) name() string  { return "fibe-agent-" + o.ID + "-browser" }
func (o Options) owner() string { return o.Host + "/" + o.ID }

type instance struct {
	id, dir, master, viewer, controller string
	link                                net.Listener
	parent                              chan net.Conn
	lock                                *os.File
	cdp, web                            *http.Transport
}

// Keep Docker output, credentials and provider environment out of errors.
func docker(ctx context.Context, input io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin = input
	out, err := cmd.Output()
	if err != nil {
		return "", errors.New("Docker " + args[0] + " failed")
	}
	return strings.TrimSpace(string(out)), nil
}

func (o Options) existing(ctx context.Context) (string, error) {
	out, err := docker(ctx, nil, "ps", "-aq", "--no-trunc", "--filter", "name=^/"+o.name()+"$")
	if err != nil || out == "" {
		return "", err
	}
	owner, err := docker(ctx, nil, "inspect", "--type", "container", "--format", `{{index .Config.Labels "gg.fibe.agent-browser"}}`, out)
	if err != nil || owner != o.owner() {
		return "", errors.New("existing browser has a different owner")
	}
	return out, nil
}

func (o Options) reconcile(ctx context.Context) error {
	id, err := o.existing(ctx)
	if err != nil || id == "" {
		return err
	}
	_, err = docker(ctx, nil, "rm", "-f", id)
	return err
}

// Copy only the release executable and a fixed entrypoint. The Agent's
// filesystem, Docker socket and provider environment are never mounted.
func installLink(ctx context.Context, id string) error {
	path, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err := os.Open(path)
	if err != nil {
		return err
	}
	defer exe.Close()
	st, err := exe.Stat()
	if err != nil {
		return err
	}
	r, w := io.Pipe()
	defer r.Close()
	go func() {
		tw := tar.NewWriter(w)
		add := func(name string, size int64, data io.Reader) error {
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: size}); err != nil {
				return err
			}
			_, err := io.Copy(tw, data)
			return err
		}
		err := add("fibe-link-agent", st.Size(), exe)
		launch := "#!/bin/sh\n/fibe-link-agent --browser-link &\nexec /init\n"
		if err == nil {
			err = add("fibe-launch", int64(len(launch)), strings.NewReader(launch))
		}
		if err == nil {
			err = tw.Close()
		}
		w.CloseWithError(err)
	}()
	_, err = docker(ctx, r, "cp", "-", id+":/")
	return err
}

// Lock the directory itself. A replacement Agent must never erase or
// reconcile a browser while another runtime still holds its volume.
func (o Options) lockVolume(ctx context.Context) (*os.File, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return nil, errConflict
	}
	mount, err := docker(ctx, nil, "inspect", "--type", "container", "--format", `{{range .Mounts}}{{if eq .Destination "/app/data"}}{{.Type}} {{.Name}} {{.RW}}{{end}}{{end}}`, hostname)
	if err != nil || mount != "volume agent-"+o.ID+"-data true" {
		return nil, errors.New("Agent data volume unavailable, check the Agent deployment")
	}
	dir := o.Data
	for _, part := range []string{o.ID, "browser"} {
		dir = filepath.Join(dir, part)
		if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
			return nil, errors.New("browser storage unavailable")
		}
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return nil, errors.New("invalid browser storage")
		}
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, errors.New("cannot open browser directory")
	}
	if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		f.Close()
		return nil, errors.New("previous Agent still closing, retry startup")
	}
	return f, nil
}

func (o Options) start(ctx context.Context) (*instance, error) {
	if !o.enabled() {
		return nil, errors.New("browser unavailable")
	}
	lock, err := o.lockVolume(ctx)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			lock.Close()
		}
	}()
	if err := o.reconcile(ctx); err != nil {
		return nil, err
	}
	if _, err := docker(ctx, nil, "image", "inspect", "--format", "{{.Id}}", o.Image); err != nil {
		o.progress("pulling")
		if _, err := docker(ctx, nil, "pull", "--quiet", o.Image); err != nil {
			return nil, errors.New("browser image download failed, retry startup")
		}
	}
	o.progress("launching")
	base := o.dir()
	// A killed Agent can leave the generation's sockets behind.
	entries, _ := os.ReadDir(base)
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "link-") {
			_ = os.RemoveAll(filepath.Join(base, entry.Name()))
		}
	}
	profile := filepath.Join(base, "profile")
	if err := os.Mkdir(profile, 0700); err != nil && !os.IsExist(err) {
		return nil, errors.New("cannot create browser profile")
	}
	if info, err := os.Lstat(profile); err != nil || !info.IsDir() {
		return nil, errors.New("invalid browser profile")
	}
	dir, err := os.MkdirTemp(base, "link-")
	if err != nil {
		return nil, err
	}
	i := &instance{dir: dir, master: uuid.NewString(), viewer: uuid.NewString(), controller: uuid.NewString(), parent: make(chan net.Conn, 1)}
	i.web = &http.Transport{DialContext: socketDial(dir, "viewer")}
	i.cdp = &http.Transport{DialContext: socketDial(dir, "cdp")}
	defer func() {
		if !ok {
			_ = i.stop(o)
		}
	}()
	i.link, err = net.Listen("unix", filepath.Join(dir, "owner"))
	if err != nil {
		return nil, err
	}
	go func() {
		c, e := i.link.Accept()
		if e == nil {
			i.parent <- c
		}
		close(i.parent)
	}()
	mount := func(sub, dest string) string {
		return "type=volume,source=agent-" + o.ID + "-data,target=" + dest + ",volume-subpath=" + o.ID + "/browser/" + sub + ",volume-nocopy"
	}
	mem := strconv.Itoa(o.MemoryMiB) + "m"
	args := []string{"create", "--rm", "--name", o.name(), "--hostname", o.name(), "--label", ownerLabel + "=" + o.owner(),
		"--cpus=" + strconv.Itoa(o.CPUs), "--memory=" + mem, "--memory-swap=" + mem, "--shm-size=" + mem, "--entrypoint", "/fibe-launch",
		"--mount", mount("profile", "/config"), "--mount", mount(filepath.Base(dir), "/fibe-link"),
		"--env-file", "/dev/stdin"}
	for _, v := range []string{"PUID=1000", "PGID=1000", "SELKIES_ADDR=127.0.0.1", "HARDEN_DESKTOP=true", "DISABLE_SUDO=true", "DISABLE_TERMINALS=true",
		"SELKIES_COMMAND_ENABLED=false", "SELKIES_ENABLE_CLIPBOARD=false|locked", "SELKIES_ENABLE_MICROPHONE=false|locked", "SELKIES_ENABLE_AUDIO=false|locked", "SELKIES_FILE_TRANSFERS=",
		"SELKIES_UI_SIDEBAR_SHOW_SHARING=false", "SELKIES_ENABLE_COLLAB=false", "SELKIES_ENABLE_DUAL_MODE=false", "SELKIES_MANUAL_WIDTH=1280", "SELKIES_MANUAL_HEIGHT=800",
		"CHROME_CLI=--remote-debugging-port=9222 --user-data-dir=/config/chromium --no-first-run --no-default-browser-check --hide-crash-restore-bubble --disable-sync --disable-background-networking about:blank"} {
		args = append(args, "-e", v)
	}
	id, err := docker(ctx, strings.NewReader("SELKIES_MASTER_TOKEN="+i.master+"\n"), append(args, o.Image)...)
	if err != nil {
		return nil, errors.New("browser image or volume unavailable, retry startup")
	}
	i.id = id
	if err = installLink(ctx, id); err != nil {
		return nil, errors.New("could not install browser connection")
	}
	if _, err = docker(ctx, nil, "start", id); err != nil {
		return nil, err
	}
	o.progress("connecting")
	if err := i.waitReady(ctx); err != nil {
		return nil, err
	}
	i.lock = lock
	ok = true
	return i, nil
}

var errBrowserExited = errors.New("Browser stopped during startup. Try opening it again.")

func (i *instance) exited(ctx context.Context) bool {
	if _, err := docker(ctx, nil, "wait", i.id); err == nil {
		return true // Even a clean exit before readiness ends this attempt.
	}
	if ctx.Err() != nil {
		return false
	}
	// With --rm a short-lived container can disappear before wait attaches.
	// Only a successful query for this exact generation confirms its absence.
	id, err := docker(ctx, nil, "ps", "-q", "--no-trunc", "--filter", "id="+i.id)
	return err == nil && id == ""
}

func (i *instance) waitReady(ctx context.Context) error {
	// Watch Docker independently so an exit can interrupt a pending HTTP probe.
	ctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if i.exited(ctx) {
			cancel(errBrowserExited)
		}
	}()
	defer func() { cancel(nil); <-done }()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			if errors.Is(context.Cause(ctx), errBrowserExited) {
				return errBrowserExited
			}
			return errors.New("browser startup interrupted, retry")
		case <-tick.C:
			if _, err := i.endpoint(ctx); err != nil || !i.hasPage(ctx) {
				continue
			}
			err := i.provision(ctx)
			if ctx.Err() == nil {
				return err
			}
		}
	}
}

func (i *instance) provision(ctx context.Context) error {
	data, _ := json.Marshal(map[string]any{i.controller: map[string]string{"role": "controller"}, i.viewer: map[string]string{"role": "viewer"}})
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://127.0.0.1:3000/api/tokens", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+i.master)
	req.Header.Set("Content-Type", "application/json")
	r, err := i.web.RoundTrip(req)
	if err != nil {
		return errors.New("browser viewer unavailable")
	}
	defer r.Body.Close()
	if r.StatusCode/100 != 2 {
		return fmt.Errorf("browser role provisioning failed (%d)", r.StatusCode)
	}
	return nil
}

func (i *instance) hasPage(ctx context.Context) bool {
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:9222/json/list", nil)
	res, err := i.cdp.RoundTrip(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	var targets []struct{ Type string }
	if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&targets) != nil {
		return false
	}
	for _, t := range targets {
		if t.Type == "page" {
			return true
		}
	}
	return false
}

func (i *instance) endpoint(ctx context.Context) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:9222/json/version", nil)
	res, err := i.cdp.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var version struct{ WebSocketDebuggerURL string }
	if err := json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&version); err != nil {
		return "", err
	}
	u, err := url.Parse(version.WebSocketDebuggerURL)
	if err != nil || !strings.HasPrefix(u.Path, "/devtools/browser/") {
		return "", errors.New("browser endpoint unavailable")
	}
	return "ws://127.0.0.1:9222" + u.Path, nil
}

func (i *instance) closeChrome(ctx context.Context) {
	endpoint, err := i.endpoint(ctx)
	if err != nil {
		return
	}
	c, _, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{HTTPClient: &http.Client{Transport: i.cdp}})
	if err != nil {
		return
	}
	defer c.CloseNow()
	if c.Write(ctx, websocket.MessageText, []byte(`{"id":1,"method":"Browser.close"}`)) == nil {
		for {
			if _, _, err = c.Read(ctx); err != nil {
				break
			}
		}
	}
}

func (i *instance) stop(o Options) error {
	if i.id != "" {
		ctx, cancel := context.WithTimeout(context.Background(), o.Shutdown)
		i.closeChrome(ctx)
		cancel()
	}
	if i.link != nil {
		i.link.Close()
		if c := <-i.parent; c != nil {
			c.Close()
		}
	}
	i.web.CloseIdleConnections()
	i.cdp.CloseIdleConnections()
	if i.lock != nil {
		defer i.lock.Close()
	}
	defer os.RemoveAll(i.dir)
	if i.id == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), o.Shutdown)
	defer cancel()
	if _, err := docker(ctx, nil, "rm", "-f", i.id); err != nil {
		id, check := o.existing(ctx)
		if check != nil || id != "" {
			return err
		}
	}
	return nil
}
