package playgrounds

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// BrowseEntry represents a top-level linkable local playground returned by GET /api/playgrounds/browse.
type BrowseEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"` // "file" | "directory" | "symlink"
}

// LinkResult is returned by POST /api/playgrounds/link.
type LinkResult struct {
	LinkedPath string `json:"linkedPath"`
}

type currentPlaygroundState struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name,omitempty"`
	DirName string `json:"dir_name,omitempty"`
	Spec    string `json:"spec,omitempty"`
}

// PlaygroundBrowserService lists, links, unlinks, and identifies the current local playground,
// matching playground-browser.service.ts.
type PlaygroundBrowserService struct {
	config ConfigProvider
	cli    *LocalPlaygroundsRunner
	guard  MutationGuard
}

// NewPlaygroundBrowserService constructs a PlaygroundBrowserService.
// If cli is nil, a default LocalPlaygroundsRunner is created from config.
func NewPlaygroundBrowserService(config ConfigProvider, cli *LocalPlaygroundsRunner) *PlaygroundBrowserService {
	if cli == nil {
		cli = NewLocalPlaygroundsRunner(config, nil)
	}
	return &PlaygroundBrowserService{
		config: config,
		cli:    cli,
	}
}

// SetMutationGuard installs an optional checkpoint MutationGuard for Link/Unlink mutations.
func (s *PlaygroundBrowserService) SetMutationGuard(guard MutationGuard) {
	s.guard = guard
}

func (s *PlaygroundBrowserService) mutate(ctx context.Context, fn func(context.Context) error) error {
	if s.guard != nil {
		return s.guard.Mutation(ctx, fn)
	}
	return fn(ctx)
}

// Browse lists available local playgrounds through the Fibe CLI.
// When relPath is non-empty, returns an empty slice (flattened UI workflow).
func (s *PlaygroundBrowserService) Browse(ctx context.Context, relPath string) ([]BrowseEntry, error) {
	if relPath != "" {
		return []BrowseEntry{}, nil
	}

	stdout, err := s.cli.Run(ctx, []string{"info", "--view", "names"}, 0)
	if err != nil {
		return nil, NewNotFoundError("Cannot execute Fibe local playgrounds command.")
	}

	var items []LocalPlaygroundName
	if err := json.Unmarshal([]byte(stdout), &items); err != nil {
		return nil, NewNotFoundError("Cannot execute Fibe local playgrounds command.")
	}

	seen := make(map[string]bool, len(items))
	entries := make([]BrowseEntry, 0, len(items))
	for _, item := range items {
		name := strings.TrimSpace(item.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		entries = append(entries, BrowseEntry{
			Name: name,
			Path: name,
			Type: "directory",
		})
	}
	return entries, nil
}

// Link links the selected playground into the configured shared playgrounds directory via the Fibe CLI.
func (s *PlaygroundBrowserService) Link(ctx context.Context, relPath string) (LinkResult, error) {
	return s.LinkPlayground(ctx, relPath)
}

// LinkPlayground matches PlaygroundBrowserService.linkPlayground.
func (s *PlaygroundBrowserService) LinkPlayground(ctx context.Context, relPath string) (LinkResult, error) {
	var res LinkResult
	err := s.mutate(ctx, func(mctx context.Context) error {
		if strings.TrimSpace(relPath) == "" {
			return NewBadRequestError("Path is required")
		}
		linkDir, err := filepath.Abs(s.config.GetPlaygroundsDir())
		if err != nil {
			return NewBadRequestError("Failed to link playground via Fibe CLI: " + err.Error())
		}
		if _, err := s.cli.Run(mctx, []string{"link", relPath, "--link-dir", linkDir}, 0); err != nil {
			return NewBadRequestError("Failed to link playground via Fibe CLI: " + err.Error())
		}
		res = LinkResult{LinkedPath: relPath}
		return nil
	})
	return res, err
}

// linkOwnerFilename marks a directory the CLI may link into although it holds files.
const linkOwnerFilename = ".fibe-playground-links"

// Unlink removes the links and link state from the playgrounds directory. Files
// and folders put there, symlink targets and the directory itself stay.
func (s *PlaygroundBrowserService) Unlink(ctx context.Context, confirm bool) error {
	return s.UnlinkPlayground(ctx, confirm)
}

// UnlinkPlayground matches PlaygroundBrowserService.unlinkPlayground.
func (s *PlaygroundBrowserService) UnlinkPlayground(ctx context.Context, confirm bool) error {
	return s.mutate(ctx, func(_ context.Context) error {
		if !confirm {
			return NewBadRequestError("unlink requires confirm=true")
		}
		playgroundDir, err := filepath.Abs(s.config.GetPlaygroundsDir())
		if err != nil {
			return NewBadRequestError("Failed to unlink playground: " + err.Error())
		}
		info, err := os.Lstat(playgroundDir)
		if err != nil {
			return NewBadRequestError("Failed to unlink playground: " + err.Error())
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return NewBadRequestError(fmt.Sprintf("Failed to unlink playground: %s is not a directory", playgroundDir))
		}
		entries, err := os.ReadDir(playgroundDir)
		if err != nil {
			return NewBadRequestError("Failed to unlink playground: " + err.Error())
		}
		linked, kept, marked := false, false, false
		for _, entry := range entries {
			switch {
			case entry.Name() == linkOwnerFilename:
				marked = true
			case entry.Type()&os.ModeSymlink != 0 || entry.Name() == ".current_playground.json":
				linked = true
				if err := os.Remove(filepath.Join(playgroundDir, entry.Name())); err != nil {
					return NewBadRequestError("Failed to unlink playground: " + err.Error())
				}
			default:
				kept = true
			}
		}
		// Without the marker the CLI would refuse to link into the files that stayed.
		if linked && kept && !marked {
			marker := []byte("managed by fibe local playground linking\n")
			if err := os.WriteFile(filepath.Join(playgroundDir, linkOwnerFilename), marker, 0o600); err != nil {
				return NewBadRequestError("Failed to unlink playground: " + err.Error())
			}
		}
		return nil
	})
}

// Current returns the currently linked playground identifier (or nil when none is active).
func (s *PlaygroundBrowserService) Current(ctx context.Context) (*string, error) {
	link, ok := s.GetCurrentLink(ctx)
	if !ok {
		return nil, nil
	}
	return &link, nil
}

// GetCurrentLink resolves the active playground from `.current_playground.json`, falling back
// to mounted target inference against `fibe local playgrounds info --view mounts`.
func (s *PlaygroundBrowserService) GetCurrentLink(ctx context.Context) (string, bool) {
	playgroundDir, err := filepath.Abs(s.config.GetPlaygroundsDir())
	if err != nil {
		return "", false
	}
	stateFile := filepath.Join(playgroundDir, ".current_playground.json")
	if content, err := os.ReadFile(stateFile); err == nil {
		var state currentPlaygroundState
		if json.Unmarshal(content, &state) == nil {
			for _, candidate := range []string{state.Name, state.DirName, state.ID, state.Spec} {
				if candidate != "" {
					return candidate, true
				}
			}
			return "", false
		}
	}
	return s.inferCurrentLinkFromMountedTargets(ctx, playgroundDir)
}

func (s *PlaygroundBrowserService) inferCurrentLinkFromMountedTargets(ctx context.Context, playgroundDir string) (string, bool) {
	mountedTargets := realMountedTargets(playgroundDir)
	if len(mountedTargets) == 0 {
		return "", false
	}

	stdout, err := s.cli.Run(ctx, []string{"info", "--view", "names"}, 0)
	if err != nil {
		return "", false
	}
	var playgrounds []LocalPlaygroundName
	if json.Unmarshal([]byte(stdout), &playgrounds) != nil {
		return "", false
	}

	var matches []string
	for _, pg := range playgrounds {
		name := strings.TrimSpace(pg.Name)
		if name == "" {
			continue
		}
		mountOut, err := s.cli.Run(ctx, []string{"info", "--view", "mounts", "--playground", name}, 0)
		if err != nil {
			continue
		}
		var mounts []LocalPlaygroundMount
		if json.Unmarshal([]byte(mountOut), &mounts) != nil {
			continue
		}
		mountTargets := realMountTargets(mounts)
		if allMountedTargetsBelongToPlayground(mountedTargets, mountTargets) {
			matches = append(matches, name)
		}
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	return "", false
}

func realMountedTargets(playgroundDir string) map[string]bool {
	targets := make(map[string]bool)
	entries, err := os.ReadDir(playgroundDir)
	if err != nil {
		return targets
	}
	for _, entry := range entries {
		if entry.Name() == ".current_playground.json" {
			continue
		}
		if !entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		if real, err := filepath.EvalSymlinks(filepath.Join(playgroundDir, entry.Name())); err == nil {
			targets[filepath.Clean(real)] = true
		}
	}
	return targets
}

func realMountTargets(mounts []LocalPlaygroundMount) map[string]bool {
	targets := make(map[string]bool)
	for _, m := range mounts {
		raw := strings.TrimSpace(m.Mount)
		if raw == "" {
			continue
		}
		if real, err := filepath.EvalSymlinks(raw); err == nil {
			targets[filepath.Clean(real)] = true
		} else if abs, err := filepath.Abs(raw); err == nil {
			targets[filepath.Clean(abs)] = true
		} else {
			targets[filepath.Clean(raw)] = true
		}
	}
	return targets
}

func allMountedTargetsBelongToPlayground(mountedTargets, mountTargets map[string]bool) bool {
	if len(mountedTargets) == 0 || len(mountTargets) == 0 {
		return false
	}
	for target := range mountedTargets {
		if !mountTargets[target] {
			return false
		}
	}
	return true
}

// MountInfoEntry represents one parsed line from `/proc/self/mountinfo`.
type MountInfoEntry struct {
	Root        string
	MountPoint  string
	FSType      string
	MountSource string
}

// MountTable inspects process mount points and bind-mount identities from `/proc/self/mountinfo`.
type MountTable struct {
	Entries []MountInfoEntry
	points  map[string]bool
	mounted map[string]bool
}

var mountInfoOctalRe = regexp.MustCompile(`\\([0-7]{3})`)

func unescapeMountInfoField(field string) string {
	return mountInfoOctalRe.ReplaceAllStringFunc(field, func(seq string) string {
		v, err := strconv.ParseInt(seq[1:], 8, 32)
		if err != nil {
			return seq
		}
		return string(rune(v))
	})
}

func pathDevInoIdentity(p string) string {
	info, err := os.Stat(p)
	if err != nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return ""
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}

// ParseMountInfo parses Linux `/proc/self/mountinfo` text into a MountTable.
func ParseMountInfo(text string) *MountTable {
	mt := &MountTable{
		points:  make(map[string]bool),
		mounted: make(map[string]bool),
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, " ")
		if len(fields) < 5 {
			continue
		}
		root := unescapeMountInfoField(fields[3])
		mountPoint := unescapeMountInfoField(fields[4])

		var fsType, mountSource string
		for i := 5; i < len(fields); i++ {
			if fields[i] == "-" {
				if i+1 < len(fields) {
					fsType = unescapeMountInfoField(fields[i+1])
				}
				if i+2 < len(fields) {
					mountSource = unescapeMountInfoField(fields[i+2])
				}
				break
			}
		}

		mt.Entries = append(mt.Entries, MountInfoEntry{
			Root:        root,
			MountPoint:  mountPoint,
			FSType:      fsType,
			MountSource: mountSource,
		})
		mt.points[mountPoint] = true
		if id := pathDevInoIdentity(mountPoint); id != "" {
			mt.mounted[id] = true
		}
	}
	return mt
}

// ReadMountTable reads `/proc/self/mountinfo` (returns an empty table on systems without `/proc`, e.g. macOS).
func ReadMountTable() *MountTable {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ParseMountInfo("")
	}
	return ParseMountInfo(string(b))
}

// IsMountPoint reports whether a mount is attached at the exact path.
func (m *MountTable) IsMountPoint(p string) bool {
	if m == nil {
		return false
	}
	return m.points[filepath.Clean(p)]
}

// IsMounted reports whether the file/directory inode at p is mounted anywhere in this mount table.
func (m *MountTable) IsMounted(p string) bool {
	if m == nil {
		return false
	}
	id := pathDevInoIdentity(p)
	return id != "" && m.mounted[id]
}

// InferHostPath maps a container path back to its host path using mountinfo bind-mount roots
// (longest matching mountpoint with non-"/" root), falling back to environment overrides
// (HOST_ROOT / HOST_PLAYGROUNDS_DIR) when `/proc/self/mountinfo` has no bind-mount match.
func (m *MountTable) InferHostPath(containerPath string, env map[string]string) string {
	clean := filepath.Clean(containerPath)
	if m != nil {
		var best *MountInfoEntry
		for i := range m.Entries {
			e := &m.Entries[i]
			mp := filepath.Clean(e.MountPoint)
			if e.Root == "" || e.Root == "/" {
				continue
			}
			if clean == mp || strings.HasPrefix(clean, mp+"/") {
				if best == nil || len(mp) > len(filepath.Clean(best.MountPoint)) {
					best = e
				}
			}
		}
		if best != nil {
			mp := filepath.Clean(best.MountPoint)
			rel, err := filepath.Rel(mp, clean)
			if err == nil {
				if rel == "." {
					return filepath.Clean(best.Root)
				}
				return filepath.Clean(filepath.Join(best.Root, rel))
			}
		}
	}

	if env != nil {
		containerRoot := strings.TrimSpace(env["CONTAINER_HOST_ROOT"])
		hostRoot := strings.TrimSpace(env["HOST_ROOT"])
		if containerRoot != "" && hostRoot != "" {
			cr := filepath.Clean(containerRoot)
			if clean == cr || strings.HasPrefix(clean, cr+"/") {
				if rel, err := filepath.Rel(cr, clean); err == nil {
					if rel == "." {
						return filepath.Clean(hostRoot)
					}
					return filepath.Clean(filepath.Join(hostRoot, rel))
				}
			}
		}
	}
	return clean
}

var (
	sanitizeConvNonAlnumRe = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
	sanitizeConvMultiUndRe = regexp.MustCompile(`_+`)
)

// SanitizeConversationID mirrors ConfigService.sanitizeConversationId.
func SanitizeConversationID(id string) string {
	s := sanitizeConvNonAlnumRe.ReplaceAllString(id, "_")
	s = sanitizeConvMultiUndRe.ReplaceAllString(s, "_")
	s = strings.Trim(s, "_")
	if s == "" {
		return "default"
	}
	return s
}

// ResolvePlaygroundsDir mirrors ConfigService.getPlaygroundsDir and playground-link-path.fixture.ts:
// uses trimmed PLAYGROUNDS_DIR if non-empty, else `<dataDir>/<sanitizedAgentOrConvId>/playground`,
// resolved to an absolute path.
func ResolvePlaygroundsDir(configuredPlaygroundsDir, dataDir, fibeAgentID, conversationID string) string {
	if trimmed := strings.TrimSpace(configuredPlaygroundsDir); trimmed != "" {
		if abs, err := filepath.Abs(trimmed); err == nil {
			return abs
		}
		return filepath.Clean(trimmed)
	}
	if strings.TrimSpace(dataDir) == "" {
		cwd, _ := os.Getwd()
		dataDir = filepath.Join(cwd, "data")
	}
	id := strings.TrimSpace(fibeAgentID)
	if id == "" {
		id = strings.TrimSpace(conversationID)
	}
	if id == "" {
		id = "default"
	}
	joined := filepath.Join(dataDir, SanitizeConversationID(id), "playground")
	if abs, err := filepath.Abs(joined); err == nil {
		return abs
	}
	return filepath.Clean(joined)
}
