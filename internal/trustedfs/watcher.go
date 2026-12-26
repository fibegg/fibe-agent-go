package trustedfs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fsnotify/fsnotify"
)

const (
	// WorkspaceRefreshInterval is the 2-second leading-window coalescing interval.
	WorkspaceRefreshInterval = 2 * time.Second
	// DefaultWorkspaceWatchMaxPaths is the default per-watcher directory watch budget.
	DefaultWorkspaceWatchMaxPaths = 20_000
	// WorkspaceWatchMaxPathsEnv overrides DefaultWorkspaceWatchMaxPaths when set to a positive integer.
	WorkspaceWatchMaxPathsEnv = "FIBE_WATCH_MAX_PATHS"

	budgetReclaimInterval = 30 * time.Second
	budgetInFlightWindow  = 10 * time.Second
	maxCachedDirectories  = 50_000
)

var (
	positiveIntRe = regexp.MustCompile(`^[1-9]\d*$`)
	watcherLog    = logger.New("WorkspaceWatcher")
)

// WorkspaceWatchMaxPaths reads FIBE_WATCH_MAX_PATHS via getenv (defaults to os.Getenv).
func WorkspaceWatchMaxPaths(getenv func(string) string) int {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv(WorkspaceWatchMaxPathsEnv))
	if !positiveIntRe.MatchString(raw) {
		return DefaultWorkspaceWatchMaxPaths
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed <= 0 {
		return DefaultWorkspaceWatchMaxPaths
	}
	return parsed
}

func isWithin(targetPath, dir string) bool {
	if targetPath == dir {
		return true
	}
	if strings.HasSuffix(dir, string(os.PathSeparator)) {
		return strings.HasPrefix(targetPath, dir)
	}
	return strings.HasPrefix(targetPath, dir+string(os.PathSeparator))
}

func realDirectory(p string) string {
	info, err := os.Stat(p)
	if err != nil || !info.IsDir() {
		return ""
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return ""
	}
	return filepath.Clean(real)
}

type directoryState struct {
	pruned bool
	filter GitignoreFilter
}

var prunedDirState = directoryState{pruned: true}

// WorkspacePruner mirrors file-tree pruning rules synchronously before opening OS watches:
// generated workspace names, `.fibe/settings.json` fileBrowser.exclude names, and nested
// `.gitignore` rules from root down to each entry's parent directory.
// Dot-entries such as `.gitignore` and `.fibe` are not pruned so config updates are observed.
type WorkspacePruner struct {
	root   string
	readFn func(path string) (string, error)

	mu         sync.Mutex
	gitignores map[string]GitignoreFilter // nil value means no .gitignore in dir
	states     map[string]directoryState
	excluded   map[string]bool // nil means not yet loaded
}

// NewWorkspacePruner creates a pruner rooted at root. If readFn is nil, os.ReadFile is used.
func NewWorkspacePruner(root string, readFn func(path string) (string, error)) *WorkspacePruner {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		absRoot = root
	}
	if readFn == nil {
		readFn = func(path string) (string, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			return string(b), nil
		}
	}
	return &WorkspacePruner{
		root:       filepath.Clean(absRoot),
		readFn:     readFn,
		gitignores: make(map[string]GitignoreFilter),
		states:     make(map[string]directoryState),
	}
}

// Root returns the normalized root directory of the pruner.
func (p *WorkspacePruner) Root() string {
	return p.root
}

// Prunes reports whether targetPath should be excluded from watching.
func (p *WorkspacePruner) Prunes(targetPath string) bool {
	info, err := os.Lstat(targetPath)
	return p.prunesEntry(targetPath, err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0)
}

func (p *WorkspacePruner) prunesEntry(targetPath string, directory bool) bool {
	targetPath = filepath.Clean(targetPath)
	if targetPath == p.root || !isWithin(targetPath, p.root) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	parent := p.stateLocked(filepath.Dir(targetPath))
	return parent.pruned || p.hidesLocked(filepath.Base(targetPath), parent.filter, directory)
}

// Invalidate clears cached `.gitignore` rules for dir and resets directory states.
func (p *WorkspacePruner) Invalidate(dir string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.gitignores, filepath.Clean(dir))
	p.states = make(map[string]directoryState)
}

func (p *WorkspacePruner) invalidateSubtree(dir string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// A previously excluded subtree may have changed without generating any
	// events. Refresh rules below the directory whose visibility changed.
	for cached := range p.gitignores {
		if isWithin(cached, dir) {
			delete(p.gitignores, cached)
		}
	}
	p.states = make(map[string]directoryState)
}

// InvalidateSettings clears cached `.fibe/settings.json` exclusions and resets directory states.
func (p *WorkspacePruner) InvalidateSettings() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.excluded = nil
	clear(p.gitignores)
	p.states = make(map[string]directoryState)
}

func (p *WorkspacePruner) stateLocked(dir string) directoryState {
	if st, ok := p.states[dir]; ok {
		return st
	}
	var st directoryState
	if dir == p.root || !isWithin(dir, p.root) {
		st = directoryState{pruned: false, filter: p.withGitignoreLocked(nil, dir)}
	} else {
		parent := p.stateLocked(filepath.Dir(dir))
		if parent.pruned || p.hidesLocked(filepath.Base(dir), parent.filter, true) {
			st = prunedDirState
		} else {
			st = directoryState{pruned: false, filter: p.withGitignoreLocked(parent.filter, dir)}
		}
	}
	if len(p.states) >= maxCachedDirectories {
		p.states = make(map[string]directoryState)
	}
	p.states[dir] = st
	return st
}

func (p *WorkspacePruner) hidesLocked(name string, filter GitignoreFilter, directory bool) bool {
	if IsGeneratedWorkspaceName(name) {
		return true
	}
	if p.excludedNamesLocked()[name] {
		return true
	}
	return IgnoresEntry(filter, name, directory)
}

func (p *WorkspacePruner) withGitignoreLocked(filter GitignoreFilter, dir string) GitignoreFilter {
	own, ok := p.gitignores[dir]
	if !ok {
		content, err := p.readFn(filepath.Join(dir, ".gitignore"))
		if err == nil {
			own = ParseGitignore(content)
		} else {
			own = nil
		}
		if len(p.gitignores) >= maxCachedDirectories {
			p.gitignores = make(map[string]GitignoreFilter)
		}
		p.gitignores[dir] = own
	}
	return directoryGitignore(dir, filter, own)
}

func (p *WorkspacePruner) excludedNamesLocked() map[string]bool {
	if p.excluded != nil {
		return p.excluded
	}
	ex := make(map[string]bool)
	content, err := p.readFn(filepath.Join(p.root, ".fibe", "settings.json"))
	if err == nil {
		var raw struct {
			FileBrowser *struct {
				Exclude []any `json:"exclude"`
			} `json:"fileBrowser"`
		}
		if json.Unmarshal([]byte(content), &raw) == nil && raw.FileBrowser != nil {
			for _, item := range raw.FileBrowser.Exclude {
				if name, ok := item.(string); ok {
					ex[name] = true
				}
			}
		}
	}
	p.excluded = ex
	return p.excluded
}

// watchBudget caps the number of directory paths one watcher admits, reclaiming stale
// entries at most once every 30s and warning at most once per watcher lifetime.
type watchBudget struct {
	limit       int
	admitted    map[string]time.Time
	reclaimedAt time.Time
	exhausted   bool
	onExhausted func()
}

func newWatchBudget(limit int, onExhausted func()) *watchBudget {
	if limit < 1 {
		limit = 1
	}
	return &watchBudget{
		limit:       limit,
		admitted:    make(map[string]time.Time),
		onExhausted: onExhausted,
	}
}

func (b *watchBudget) admit(path string, watched func() map[string]struct{}) (admitted bool, shouldWarn bool) {
	if _, exists := b.admitted[path]; exists {
		return true, false
	}
	if len(b.admitted) >= b.limit && !b.reclaim(watched) {
		if !b.exhausted {
			b.exhausted = true
			return false, true
		}
		return false, false
	}
	b.admitted[path] = time.Now()
	return true, false
}

func (b *watchBudget) reclaim(watched func() map[string]struct{}) bool {
	now := time.Now()
	if !b.reclaimedAt.IsZero() && now.Sub(b.reclaimedAt) < budgetReclaimInterval {
		return false
	}
	b.reclaimedAt = now
	active := watched()
	for p, admittedAt := range b.admitted {
		if now.Sub(admittedAt) > budgetInFlightWindow {
			if _, ok := active[p]; !ok {
				delete(b.admitted, p)
			}
		}
	}
	return len(b.admitted) < b.limit
}

// Process-wide real-directory claim registry shared by all WorkspaceWatcher instances.
// Lock order invariant: claimsMu may never be acquired while holding any WorkspaceWatcher.mu.
type watchClaim struct {
	real      string
	path      string
	owner     *WorkspaceWatcher
	followers map[*watchFollower]struct{}
}

type watchFollower struct {
	watcher   *WorkspaceWatcher
	claim     *watchClaim
	path      string
	real      string
	ownerPath string
}

var (
	claimsMu sync.Mutex
	claims   = make(map[string]*watchClaim)
)

func coveringClaimLocked(real string) *watchClaim {
	for dir := real; ; dir = filepath.Dir(dir) {
		if c, ok := claims[dir]; ok {
			return c
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
	}
}

// WorkspaceWatcherOptions configures a WorkspaceWatcher.
type WorkspaceWatcherOptions struct {
	// MaxPaths caps watched directories; defaults to FIBE_WATCH_MAX_PATHS or 20,000.
	MaxPaths int
	// RefreshInterval sets the coalescing window; defaults to WorkspaceRefreshInterval (2s).
	RefreshInterval time.Duration
	// Warn receives the one-time budget exhaustion warning; defaults to WorkspaceWatcher logger.
	Warn func(message string)
	// OnEvent is an optional hook invoked for raw fsnotify events (primarily for tests).
	OnEvent func(op fsnotify.Op, path string)
}

// WorkspaceWatcher provides memory-bounded, pruned, symlink-deduplicated directory watching
// with leading-window coalesced change notifications.
type WorkspaceWatcher struct {
	root            string
	onChange        func()
	warn            func(message string)
	onEvent         func(op fsnotify.Op, path string)
	refreshInterval time.Duration

	pruner    *WorkspacePruner
	fsWatcher *fsnotify.Watcher

	// mu protects timer, closed, watched, and budget. Never hold mu while acquiring claimsMu.
	mu      sync.Mutex
	timer   *time.Timer
	closed  bool
	watched map[string]struct{}
	budget  *watchBudget

	// owned and following are protected exclusively by claimsMu.
	owned     map[*watchClaim]struct{}
	following map[string]*watchFollower

	done chan struct{}
}

// NewWorkspaceWatcher starts watching root and calls onChange (coalesced over 2s windows)
// whenever non-pruned workspace files or linked repositories change.
func NewWorkspaceWatcher(root string, onChange func(), opts ...WorkspaceWatcherOptions) (*WorkspaceWatcher, error) {
	var opt WorkspaceWatcherOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	absRoot = filepath.Clean(absRoot)

	if onChange == nil {
		onChange = func() {}
	}
	maxPaths := opt.MaxPaths
	if maxPaths <= 0 {
		maxPaths = WorkspaceWatchMaxPaths(nil)
	}
	refreshInterval := opt.RefreshInterval
	if refreshInterval <= 0 {
		refreshInterval = WorkspaceRefreshInterval
	}
	warn := opt.Warn
	if warn == nil {
		warn = func(message string) { watcherLog.Warn(message) }
	}

	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}

	w := &WorkspaceWatcher{
		root:            absRoot,
		onChange:        onChange,
		warn:            warn,
		onEvent:         opt.OnEvent,
		refreshInterval: refreshInterval,
		pruner:          NewWorkspacePruner(absRoot, nil),
		fsWatcher:       fsw,
		watched:         make(map[string]struct{}),
		owned:           make(map[*watchClaim]struct{}),
		following:       make(map[string]*watchFollower),
		done:            make(chan struct{}),
	}
	w.budget = newWatchBudget(maxPaths, func() {
		warn(fmt.Sprintf(
			"File watching reached its limit of %d paths under %s; "+
				"further changes there refresh the file tree only partially. "+
				"Set %s to raise the limit.",
			maxPaths,
			w.root,
			WorkspaceWatchMaxPathsEnv,
		))
	})

	// Claim or follow root before initial scan.
	followingRoot := false
	if real := realDirectory(w.root); real != "" {
		followingRoot = w.enter(w.root, real)
	}
	if !followingRoot {
		w.scanAndWatch(w.root)
	}

	go w.loop()
	return w, nil
}

// Root returns the normalized root directory being watched.
func (w *WorkspaceWatcher) Root() string {
	return w.root
}

// WatchedDirs returns a sorted snapshot of directories currently registered with fsnotify.
func (w *WorkspaceWatcher) WatchedDirs() []string {
	w.mu.Lock()
	dirs := make([]string, 0, len(w.watched))
	for d := range w.watched {
		dirs = append(dirs, d)
	}
	w.mu.Unlock()
	sort.Strings(dirs)
	return dirs
}

// Close stops watching, cancels pending debounced callbacks, releases all owned claims,
// and hands off any orphaned followers to take over watching.
func (w *WorkspaceWatcher) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.mu.Unlock()

	err := w.fsWatcher.Close()
	<-w.done

	claimsMu.Lock()
	for p := range w.following {
		w.unfollowLocked(p)
	}
	ownedList := make([]*watchClaim, 0, len(w.owned))
	for c := range w.owned {
		ownedList = append(ownedList, c)
	}
	orphans := w.releaseLocked(ownedList)
	claimsMu.Unlock()

	for _, f := range orphans {
		f.watcher.adopt(f)
	}
	return err
}

func (w *WorkspaceWatcher) isClosed() bool {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	return closed
}

func (w *WorkspaceWatcher) loop() {
	defer close(w.done)
	for {
		select {
		case ev, ok := <-w.fsWatcher.Events:
			if !ok {
				return
			}
			w.handleEvent(ev)
		case _, ok := <-w.fsWatcher.Errors:
			if !ok {
				return
			}
			// Best-effort file explorer updates.
		}
	}
}

func (w *WorkspaceWatcher) handleEvent(ev fsnotify.Event) {
	if w.isClosed() {
		return
	}
	eventPath := filepath.Clean(ev.Name)
	if w.onEvent != nil {
		w.onEvent(ev.Op, eventPath)
	}

	w.observe(ev.Op, eventPath)

	if eventPath != w.root && w.pruner.Prunes(eventPath) {
		return
	}

	if ev.Op.Has(fsnotify.Create) {
		if info, err := os.Lstat(eventPath); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				if targetReal := realDirectory(eventPath); targetReal != "" {
					if !w.enter(eventPath, targetReal) {
						w.scanAndWatch(eventPath)
					}
				}
			} else if info.IsDir() {
				if !w.followsElsewherePlainDir(eventPath) {
					w.scanAndWatch(eventPath)
				}
			}
		}
	}

	w.deliver(eventPath)
}

func (w *WorkspaceWatcher) observe(op fsnotify.Op, eventPath string) {
	var visibilityRoot string
	if filepath.Base(eventPath) == ".gitignore" {
		visibilityRoot = filepath.Dir(eventPath)
		w.pruner.invalidateSubtree(visibilityRoot)
	} else if op.Has(fsnotify.Create) || op.Has(fsnotify.Remove) || op.Has(fsnotify.Rename) {
		// Invalidate if directory added or removed.
		wasWatched := w.isWatchedDir(eventPath)
		if wasWatched {
			w.pruner.Invalidate(eventPath)
		} else if info, err := os.Stat(eventPath); err == nil && info.IsDir() {
			w.pruner.Invalidate(eventPath)
		}
	}

	if eventPath == filepath.Join(w.root, ".fibe", "settings.json") || eventPath == filepath.Join(w.root, ".fibe") {
		w.pruner.InvalidateSettings()
		visibilityRoot = w.root
	}

	if op.Has(fsnotify.Remove) || op.Has(fsnotify.Rename) {
		w.removeWatchedUnder(eventPath)
		claimsMu.Lock()
		w.unfollowUnderLocked(eventPath)
		orphans := w.releasePathUnderLocked(eventPath)
		claimsMu.Unlock()
		for _, f := range orphans {
			f.watcher.adopt(f)
		}
	}
	if visibilityRoot != "" && (op.Has(fsnotify.Write) || op.Has(fsnotify.Create) || op.Has(fsnotify.Rename) || op.Has(fsnotify.Remove)) {
		w.reconcileVisibility(visibilityRoot)
	}
}

// A changed filter can reveal existing directories without a Create event.
// Retire excluded paths first so the same bounded budget admits their replacements.
func (w *WorkspaceWatcher) reconcileVisibility(root string) {
	hidden := func(dir string) bool { return dir != w.root && isWithin(dir, root) && w.pruner.prunesEntry(dir, true) }
	for _, dir := range w.WatchedDirs() {
		if !hidden(dir) {
			continue
		}
		w.mu.Lock()
		delete(w.watched, dir)
		delete(w.budget.admitted, dir)
		w.mu.Unlock()
		_ = w.fsWatcher.Remove(dir)
	}
	// A path may be shared by multiple workspaces. Relinquish only claims
	// whose paths are hidden in this workspace and hand off their followers.
	claimsMu.Lock()
	for dir := range w.following {
		if hidden(dir) {
			w.unfollowLocked(dir)
		}
	}
	var released []*watchClaim
	var orphans []*watchFollower
	for c := range w.owned {
		if hidden(c.path) {
			released = append(released, c)
			continue
		}
		for f := range c.followers {
			if hidden(f.ownerPath) {
				delete(c.followers, f)
				orphans = append(orphans, f)
			}
		}
	}
	orphans = append(orphans, w.releaseLocked(released)...)
	claimsMu.Unlock()
	for _, f := range orphans {
		f.watcher.adopt(f)
	}
	w.scanAndWatch(root)
}

func (w *WorkspaceWatcher) isWatchedDir(dir string) bool {
	w.mu.Lock()
	_, ok := w.watched[dir]
	w.mu.Unlock()
	return ok
}

func (w *WorkspaceWatcher) removeWatchedUnder(prefix string) {
	w.mu.Lock()
	var toRemove []string
	for d := range w.watched {
		if isWithin(d, prefix) {
			toRemove = append(toRemove, d)
			delete(w.watched, d)
		}
	}
	closed := w.closed
	w.mu.Unlock()

	if closed {
		return
	}
	for _, d := range toRemove {
		_ = w.fsWatcher.Remove(d)
	}
}

// scanAndWatch iteratively registers fsnotify watches for startDir and its non-pruned,
// non-followed subdirectories up to the watch budget.
func (w *WorkspaceWatcher) scanAndWatch(startDir string) {
	queue := []string{filepath.Clean(startDir)}
	visited := make(map[string]struct{})

	for len(queue) > 0 {
		if w.isClosed() {
			return
		}
		dir := queue[0]
		queue = queue[1:]

		if _, seen := visited[dir]; seen {
			continue
		}
		visited[dir] = struct{}{}

		if dir != w.root && w.pruner.prunesEntry(dir, true) {
			continue
		}

		if !w.admitAndWatchDir(dir) {
			continue
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if w.isClosed() {
				return
			}
			childPath := filepath.Join(dir, entry.Name())
			if w.pruner.prunesEntry(childPath, entry.IsDir() || entry.Type()&os.ModeSymlink != 0) {
				continue
			}

			if entry.Type()&os.ModeSymlink != 0 {
				targetReal := realDirectory(childPath)
				if targetReal == "" {
					continue
				}
				if w.enter(childPath, targetReal) {
					continue
				}
				queue = append(queue, childPath)
				continue
			}

			if entry.IsDir() {
				if w.followsElsewherePlainDir(childPath) {
					continue
				}
				queue = append(queue, childPath)
			}
		}
	}
}

func (w *WorkspaceWatcher) admitAndWatchDir(dir string) bool {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return false
	}
	if _, already := w.watched[dir]; already {
		w.mu.Unlock()
		return true
	}
	admitted, shouldWarn := w.budget.admit(dir, func() map[string]struct{} {
		snap := make(map[string]struct{}, len(w.watched))
		for d := range w.watched {
			snap[d] = struct{}{}
		}
		return snap
	})
	if !admitted {
		onExhausted := w.budget.onExhausted
		w.mu.Unlock()
		if shouldWarn && onExhausted != nil {
			onExhausted()
		}
		return false
	}
	w.mu.Unlock()

	if err := w.fsWatcher.Add(dir); err != nil {
		return false
	}

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		_ = w.fsWatcher.Remove(dir)
		return false
	}
	w.watched[dir] = struct{}{}
	w.mu.Unlock()
	return true
}

func (w *WorkspaceWatcher) enter(path, real string) bool {
	claimsMu.Lock()
	defer claimsMu.Unlock()
	return w.enterLocked(path, real)
}

func (w *WorkspaceWatcher) enterLocked(path, real string) bool {
	c := coveringClaimLocked(real)
	if c != nil && c.owner == w && c.path == path {
		return false
	}
	if c != nil {
		if ownerPath, ok := c.owner.pathForLocked(c, real); ok {
			w.followLocked(c, path, real, ownerPath)
			return true
		}
	}
	w.unfollowLocked(path)
	w.claimLocked(real, path)
	return false
}

func (w *WorkspaceWatcher) followsElsewherePlainDir(path string) bool {
	claimsMu.Lock()
	defer claimsMu.Unlock()
	real := w.realOfLocked(path)
	if real == "" {
		return false
	}
	c, ok := claims[real]
	if !ok || c.owner == w {
		return false
	}
	ownerPath, ok := c.owner.pathForLocked(c, real)
	if !ok {
		return false
	}
	w.followLocked(c, path, real, ownerPath)
	return true
}

func (w *WorkspaceWatcher) pathForLocked(c *watchClaim, real string) (string, bool) {
	if w.isClosed() {
		return "", false
	}
	var p string
	if real == c.real {
		p = c.path
	} else {
		rel, err := filepath.Rel(c.real, real)
		if err != nil {
			return "", false
		}
		p = filepath.Join(c.path, rel)
	}
	if real != c.real && w.pruner.prunesEntry(p, true) {
		return "", false
	}
	for followed := range w.following {
		if isWithin(p, followed) {
			return "", false
		}
	}
	return p, true
}

func (w *WorkspaceWatcher) realOfLocked(path string) string {
	var best *watchClaim
	for c := range w.owned {
		if isWithin(path, c.path) && (best == nil || len(c.path) > len(best.path)) {
			best = c
		}
	}
	if best == nil {
		return ""
	}
	rel, err := filepath.Rel(best.path, path)
	if err != nil {
		return ""
	}
	return filepath.Clean(filepath.Join(best.real, rel))
}

func (w *WorkspaceWatcher) claimLocked(real, path string) {
	// Release any previous claim held by w at the exact same path (discarding orphans here
	// is fine because this path is immediately re-claimed).
	var prev []*watchClaim
	for c := range w.owned {
		if c.path == path {
			prev = append(prev, c)
		}
	}
	if len(prev) > 0 {
		for _, c := range prev {
			if claims[c.real] == c {
				delete(claims, c.real)
			}
			delete(w.owned, c)
		}
	}
	c := &watchClaim{
		real:      real,
		path:      path,
		owner:     w,
		followers: make(map[*watchFollower]struct{}),
	}
	claims[real] = c
	w.owned[c] = struct{}{}
}

func (w *WorkspaceWatcher) releasePathUnderLocked(prefix string) []*watchFollower {
	var released []*watchClaim
	for c := range w.owned {
		if isWithin(c.path, prefix) {
			released = append(released, c)
		}
	}
	if len(released) == 0 {
		return nil
	}
	return w.releaseLocked(released)
}

func (w *WorkspaceWatcher) releaseLocked(released []*watchClaim) []*watchFollower {
	var orphans []*watchFollower
	for _, c := range released {
		if claims[c.real] == c {
			delete(claims, c.real)
		}
		delete(w.owned, c)
		for f := range c.followers {
			orphans = append(orphans, f)
		}
		clear(c.followers)
	}
	return orphans
}

func (w *WorkspaceWatcher) followLocked(c *watchClaim, path, real, ownerPath string) {
	if cur, ok := w.following[path]; ok {
		if cur.claim == c && cur.real == real && cur.ownerPath == ownerPath {
			return
		}
	}
	w.unfollowLocked(path)
	f := &watchFollower{
		watcher:   w,
		claim:     c,
		path:      path,
		real:      real,
		ownerPath: ownerPath,
	}
	c.followers[f] = struct{}{}
	w.following[path] = f
}

func (w *WorkspaceWatcher) unfollowLocked(path string) {
	f, ok := w.following[path]
	if !ok {
		return
	}
	delete(f.claim.followers, f)
	delete(w.following, path)
}

func (w *WorkspaceWatcher) unfollowUnderLocked(prefix string) {
	for p := range w.following {
		if isWithin(p, prefix) {
			w.unfollowLocked(p)
		}
	}
}

// adopt takes over watching a previously followed directory after its owner closed or unlinked it.
func (w *WorkspaceWatcher) adopt(f *watchFollower) {
	if w.isClosed() {
		return
	}
	actualReal := realDirectory(f.path)

	claimsMu.Lock()
	if w.following[f.path] != f {
		claimsMu.Unlock()
		return
	}
	if actualReal != f.real {
		delete(w.following, f.path)
		claimsMu.Unlock()
		return
	}
	// Decide while still in w.following so w's own claims do not count as covering.
	c := coveringClaimLocked(f.real)
	var ownerPath string
	var hasOwner bool
	if c != nil {
		ownerPath, hasOwner = c.owner.pathForLocked(c, f.real)
	}
	delete(w.following, f.path)
	if c != nil && hasOwner {
		w.followLocked(c, f.path, f.real, ownerPath)
		claimsMu.Unlock()
		return
	}
	w.claimLocked(f.real, f.path)
	claimsMu.Unlock()

	w.scanAndWatch(f.path)
	w.schedule() // Changes during handover were not observed.
}

func (w *WorkspaceWatcher) deliver(eventPath string) {
	// Collect all watchers to notify transitively under claimsMu, then schedule outside the lock.
	targets := make(map[*WorkspaceWatcher]struct{})
	seen := make(map[*watchFollower]struct{})

	type deliveryItem struct {
		watcher *WorkspaceWatcher
		path    string
	}
	queue := []deliveryItem{{watcher: w, path: eventPath}}

	claimsMu.Lock()
	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]
		targets[item.watcher] = struct{}{}

		for c := range item.watcher.owned {
			for f := range c.followers {
				if _, visited := seen[f]; visited {
					continue
				}
				if !isWithin(item.path, f.ownerPath) {
					continue
				}
				seen[f] = struct{}{}
				rel, err := filepath.Rel(f.ownerPath, item.path)
				if err != nil {
					continue
				}
				forwarded := filepath.Join(f.path, rel)
				queue = append(queue, deliveryItem{watcher: f.watcher, path: forwarded})
			}
		}
	}
	claimsMu.Unlock()

	for target := range targets {
		target.schedule()
	}
}

func (w *WorkspaceWatcher) schedule() {
	w.mu.Lock()
	if w.closed || w.timer != nil {
		w.mu.Unlock()
		return
	}
	w.timer = time.AfterFunc(w.refreshInterval, func() {
		w.mu.Lock()
		if w.closed {
			w.mu.Unlock()
			return
		}
		w.timer = nil
		cb := w.onChange
		w.mu.Unlock()
		cb()
	})
	w.mu.Unlock()
}
