package checkpoints

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fibegg/fibe-agent-go/internal/types"
	"golang.org/x/sys/unix"
)

const (
	maxFileBytes   = 1024 * 1024       // 1 MiB per file (LIMIT in checkpoint-worktree.ts)
	maxEntries     = 12000             // tracked + untracked + ignored entry cap
	maxTotalBytes  = 96 * maxFileBytes // 96 MiB total text budget
	maxDirtyBytes  = 6 * maxFileBytes  // 6 MiB dirty/untracked text budget
	maxPathDepth   = 64                // len(parts) < 64
	gitCmdTimeout  = 3 * time.Second
	scanTimeout    = 3 * time.Second
	restoreTimeout = 30 * time.Second
)

var (
	errCheckpointUnavailable = errors.New("checkpoint unavailable")
	errPathNotAllowed        = errors.New("path not allowed")
	errNestedGitRepo         = errors.New("nested git repository")
	errFileExcluded          = errors.New("file excluded or unsafe")
	errBudgetExceeded        = errors.New("checkpoint budget exceeded")
	errIdentityMismatch      = errors.New("worktree identity mismatch")
	errVerificationFailed    = errors.New("file verification failed")
	errRestoreIncomplete     = errors.New("restore left changed files")
)

// VersionKind distinguishes absent, excluded/unsafe, and valid file versions,
// matching TypeScript's `FileVersion | null | false` tri-state union.
type VersionKind uint8

const (
	// VersionAbsent corresponds to `null` in TS (file does not exist in worktree).
	VersionAbsent VersionKind = iota
	// VersionExcluded corresponds to `false` in TS (present but excluded or unsafe to diff/restore).
	VersionExcluded
	// VersionPresent corresponds to a valid UTF-8 regular FileVersion.
	VersionPresent
)

// FileVersion captures the hash, permission bits, and recovery reference of a worktree file.
type FileVersion struct {
	Hash string `json:"hash"`
	Mode int    `json:"mode"`
	// Clean tracked files reuse the existing Git blob OID instead of duplicating bytes in memory.
	Blob string `json:"blob,omitempty"`
	// Dirty or untracked files store base64-encoded bytes in memory.
	Data string `json:"data,omitempty"`

	// In-memory scan accounting. Checkpoint JSON and revision fingerprints
	// are independent of this metadata.
	size    int
	indexed bool
}

// Version represents a tri-state worktree file version (absent, excluded, or present).
type Version struct {
	Kind VersionKind
	File *FileVersion
}

// AbsentVersion returns a Version representing an absent file (`null`).
func AbsentVersion() Version {
	return Version{Kind: VersionAbsent}
}

// ExcludedVersion returns a Version representing an excluded/unsafe file (`false`).
func ExcludedVersion() Version {
	return Version{Kind: VersionExcluded}
}

// PresentVersion returns a Version wrapping a non-nil FileVersion.
func PresentVersion(fv *FileVersion) Version {
	if fv == nil {
		return AbsentVersion()
	}
	return Version{Kind: VersionPresent, File: fv}
}

// MarshalJSON encodes Version identically to TS (`null`, `false`, or `FileVersion` object)
// so memory-budget byte accounting matches Buffer.byteLength(JSON.stringify(content)).
func (v Version) MarshalJSON() ([]byte, error) {
	switch v.Kind {
	case VersionAbsent:
		return []byte("null"), nil
	case VersionExcluded:
		return []byte("false"), nil
	case VersionPresent:
		if v.File == nil {
			return []byte("null"), nil
		}
		return json.Marshal(v.File)
	default:
		return []byte("false"), nil
	}
}

// Snapshot captures a verified point-in-time Git worktree and index view.
type Snapshot struct {
	Identity string             `json:"identity"`
	Files    map[string]Version `json:"files"`
	Ignored  []string           `json:"ignored"`
}

// FileChange captures a transition from Current to Target for a single relative path.
type FileChange struct {
	Path    string  `json:"path"`
	Current Version `json:"current"`
	Target  Version `json:"target"`
}

// VersionAt returns the Version of relPath within snap, treating ignored paths
// and paths under ignored directory prefixes as ExcludedVersion so .gitignore
// edits can never appear as file creations or deletions.
func VersionAt(snap *Snapshot, relPath string) Version {
	if snap == nil {
		return AbsentVersion()
	}
	if v, ok := snap.Files[relPath]; ok {
		return v
	}
	for _, p := range snap.Ignored {
		if p == relPath || (strings.HasSuffix(p, "/") && strings.HasPrefix(relPath, p)) {
			return ExcludedVersion()
		}
	}
	return AbsentVersion()
}

// versionFingerprint returns a comparable value matching JS `version && version.hash + '/' + version.mode`:
// nil for VersionAbsent, false for VersionExcluded, and "<hash>/<mode>" for VersionPresent.
func versionFingerprint(v Version) any {
	switch v.Kind {
	case VersionAbsent:
		return nil
	case VersionExcluded:
		return false
	case VersionPresent:
		if v.File == nil {
			return nil
		}
		return v.File.Hash + "/" + strconv.Itoa(v.File.Mode)
	default:
		return false
	}
}

// ChangesBetween computes the deterministic list of diffable changes from before (target)
// to after (current), excluding any path that is excluded/unsafe in either snapshot.
func ChangesBetween(before, after *Snapshot) []FileChange {
	pathSet := make(map[string]struct{}, len(before.Files)+len(after.Files))
	for p := range before.Files {
		pathSet[p] = struct{}{}
	}
	for p := range after.Files {
		pathSet[p] = struct{}{}
	}
	paths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	changes := make([]FileChange, 0)
	for _, p := range paths {
		target := VersionAt(before, p)
		current := VersionAt(after, p)
		if target.Kind == VersionExcluded || current.Kind == VersionExcluded {
			continue
		}
		if versionFingerprint(target) == versionFingerprint(current) {
			continue
		}
		changes = append(changes, FileChange{
			Path:    p,
			Current: current,
			Target:  target,
		})
	}
	return changes
}

// PreviewRestore computes the per-file restore actions ("delete" | "replace" | "recreate" | "blocked")
// and a deterministic SHA-256 revision hash bound to checkpointID and current worktree state.
// If snapshot is non-nil (manual checkpoint), candidate changes are computed against now;
// otherwise recordedChanges (turn/restore checkpoint) are evaluated against now.
func PreviewRestore(
	checkpointID string,
	snapshot *Snapshot,
	recordedChanges []FileChange,
	now *Snapshot,
) (types.CheckpointPreview, map[string]FileChange) {
	changes := recordedChanges
	if snapshot != nil {
		changes = ChangesBetween(snapshot, now)
	}
	files := make([]types.CheckpointPreviewFile, 0, len(changes))
	available := make(map[string]FileChange, len(changes))
	h := sha256.New()
	h.Write([]byte(checkpointID))

	for _, ch := range changes {
		actual := VersionAt(now, ch.Path)
		actualFP := versionFingerprint(actual)
		if actualFP == versionFingerprint(ch.Target) {
			continue
		}
		h.Write(marshalNoEscapeHTML([]any{ch.Path, actualFP}))
		if actualFP != versionFingerprint(ch.Current) {
			files = append(files, types.CheckpointPreviewFile{
				Path:   ch.Path,
				Action: "blocked",
			})
			continue
		}
		available[ch.Path] = FileChange{
			Path:    ch.Path,
			Current: actual,
			Target:  ch.Target,
		}
		action := "replace"
		if ch.Target.Kind == VersionAbsent {
			action = "delete"
		} else if actual.Kind == VersionAbsent {
			action = "recreate"
		}
		files = append(files, types.CheckpointPreviewFile{
			Path:   ch.Path,
			Action: action,
		})
	}

	return types.CheckpointPreview{
		Revision: hex.EncodeToString(h.Sum(nil)),
		Files:    files,
	}, available
}

func marshalNoEscapeHTML(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b
}

// isAllowedPath enforces the checkpoint path admission rules matching checkpoint-worktree.ts `allowed(name)`.
func isAllowedPath(name string) bool {
	if !utf8.ValidString(name) {
		return false
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 32 || name[i] == 127 {
			return false
		}
	}
	parts := strings.Split(strings.ToLower(name), "/")
	if len(parts) >= maxPathDepth {
		return false
	}
	for _, p := range parts {
		switch p {
		case "", ".", "..", ".git", ".ssh", ".aws", ".gnupg", ".npmrc", ".netrc",
			"credentials", "credentials.json", "id_rsa", "id_ed25519":
			return false
		}
		if strings.HasPrefix(p, ".env") {
			return false
		}
		if strings.HasSuffix(p, ".pem") ||
			strings.HasSuffix(p, ".key") ||
			strings.HasSuffix(p, ".p12") ||
			strings.HasSuffix(p, ".pfx") {
			return false
		}
	}
	return true
}

func openatRetry(dirFD int, name string, flags int, mode uint32) (int, error) {
	for {
		fd, err := unix.Openat(dirFD, name, flags, mode)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return fd, err
	}
}

func openDirNoFollow(parentFD int, name string) (int, error) {
	return openatRetry(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// openParentNoFollow walks every parent directory component of relPath relative to root
// using O_NOFOLLOW | O_CLOEXEC descriptors, rejecting symlinks and nested .git repositories.
// The caller owns and must close the returned directory file descriptor when err == nil.
func openParentNoFollow(root string, relPath string, create bool) (int, string, error) {
	if !isAllowedPath(relPath) {
		return -1, "", errPathNotAllowed
	}
	var fd int
	var err error
	for {
		fd, err = unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return -1, "", err
	}

	parts := strings.Split(relPath, "/")
	for _, part := range parts[:len(parts)-1] {
		if create {
			if mkErr := unix.Mkdirat(fd, part, 0o777); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
				_ = unix.Close(fd)
				return -1, "", mkErr
			}
		}
		child, openErr := openDirNoFollow(fd, part)
		_ = unix.Close(fd)
		if openErr != nil {
			return -1, "", openErr
		}
		fd = child

		// Submodule / nested repository guard: reject any intermediate dir containing .git.
		var gitSt unix.Stat_t
		statErr := unix.Fstatat(fd, ".git", &gitSt, unix.AT_SYMLINK_NOFOLLOW)
		if statErr == nil {
			_ = unix.Close(fd)
			return -1, "", errNestedGitRepo
		}
		if !errors.Is(statErr, unix.ENOENT) {
			_ = unix.Close(fd)
			return -1, "", statErr
		}
	}

	return fd, parts[len(parts)-1], nil
}

// readFileAt reads leaf relative to dirFD without following symlinks, verifying regular file type,
// nlink == 1, no setuid/setgid/sticky bits, size <= 1 MiB, no NUL bytes, and valid UTF-8.
// Returns (nil, nil, nil) if leaf does not exist (ENOENT).
func readFileAt(dirFD int, leaf string) (*FileVersion, []byte, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG || st.Size < 0 || st.Size > maxFileBytes {
		return nil, nil, errFileExcluded
	}

	f, err := openatRetry(dirFD, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	defer func() { _ = unix.Close(f) }()

	var fst unix.Stat_t
	if err := unix.Fstat(f, &fst); err != nil {
		return nil, nil, err
	}
	if uint32(fst.Mode)&unix.S_IFMT != unix.S_IFREG ||
		uint64(fst.Nlink) != 1 ||
		uint32(fst.Mode)&0o7000 != 0 {
		return nil, nil, errFileExcluded
	}

	capHint := int(fst.Size)
	if capHint < 0 || capHint > maxFileBytes {
		capHint = maxFileBytes
	}
	data := make([]byte, 0, capHint)
	var chunk [32 * 1024]byte
	for {
		n, rErr := unix.Read(f, chunk[:])
		if errors.Is(rErr, unix.EINTR) {
			continue
		}
		if n > 0 {
			if len(data)+n > maxFileBytes {
				return nil, nil, errFileExcluded
			}
			data = append(data, chunk[:n]...)
		}
		if rErr != nil {
			return nil, nil, rErr
		}
		if n == 0 {
			break
		}
	}

	if len(data) > maxFileBytes || bytes.Contains(data, []byte{0}) || !utf8.Valid(data) {
		return nil, nil, errFileExcluded
	}

	sum := sha256.Sum256(data)
	return &FileVersion{
		Hash: hex.EncodeToString(sum[:]),
		Mode: int(uint32(fst.Mode) & 0o777),
	}, data, nil
}

func resolveRealRoot(root string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", errCheckpointUnavailable
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	return filepath.Abs(realRoot)
}

func runGit(ctx context.Context, realRoot string, args ...string) ([]byte, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, gitCmdTimeout)
	defer cancel()

	fullArgs := make([]string, 0, len(args)+1)
	fullArgs = append(fullArgs, "--no-optional-locks")
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(cmdCtx, "git", fullArgs...)
	cmd.Dir = realRoot
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

func worktreeIdentity(ctx context.Context, realRoot string, indexBytes []byte) (string, error) {
	topOut, err := runGit(ctx, realRoot, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	topLevel := string(bytes.TrimRight(topOut, "\n"))
	if topLevel != realRoot {
		return "", errIdentityMismatch
	}
	headOut, err := runGit(ctx, realRoot, "rev-parse", "--revs-only", "HEAD")
	if err != nil {
		return "", err
	}
	branchOut, err := runGit(ctx, realRoot, "branch", "--show-current")
	if err != nil {
		return "", err
	}
	var st unix.Stat_t
	if err := unix.Stat(realRoot, &st); err != nil {
		return "", err
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "(%d, %d)", uint64(st.Dev), uint64(st.Ino))
	h.Write(headOut)
	h.Write(branchOut)
	h.Write(indexBytes)
	return hex.EncodeToString(h.Sum(nil)), nil
}

func splitNULRecords(raw []byte) [][]byte {
	if len(raw) == 0 {
		return nil
	}
	parts := bytes.Split(raw, []byte{0})
	// git -z outputs a trailing NUL after the final entry.
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	return parts
}

func matchesGitBlobOID(oid string, data []byte) bool {
	var h hash.Hash
	switch len(oid) {
	case 40:
		h = sha1.New()
	case 64:
		h = sha256.New()
	default:
		return false
	}
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil)) == oid
}

func isValidHexOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for i := 0; i < len(oid); i++ {
		c := oid[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

type indexEntry struct {
	oid      string
	excluded bool
}

// ScanWorktree captures a verified snapshot of tracked and untracked non-ignored files
// inside the git repository rooted at root, enforcing all path, safety, and size budgets.
func ScanWorktree(ctx context.Context, root string) (*Snapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	scanCtx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()

	realRoot, err := resolveRealRoot(root)
	if err != nil {
		return nil, err
	}

	indexBytes, err := runGit(scanCtx, realRoot, "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	key, err := worktreeIdentity(scanCtx, realRoot, indexBytes)
	if err != nil {
		return nil, err
	}

	entries := make(map[string]indexEntry)
	for _, rec := range splitNULRecords(indexBytes) {
		fieldsRaw, nameRaw, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok || !utf8.Valid(nameRaw) {
			return nil, errCheckpointUnavailable
		}
		fields := bytes.Fields(fieldsRaw)
		if len(fields) != 3 {
			return nil, errCheckpointUnavailable
		}
		mode, oid, stage := fields[0], fields[1], fields[2]
		if string(stage) != "0" {
			// Any unmerged index conflict stage (1/2/3) aborts the scan.
			return nil, errCheckpointUnavailable
		}
		name := string(nameRaw)
		if bytes.HasPrefix(mode, []byte("100")) {
			entries[name] = indexEntry{oid: string(oid)}
		} else {
			entries[name] = indexEntry{excluded: true}
		}
	}

	othersOut, err := runGit(scanCtx, realRoot, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	for _, nameRaw := range splitNULRecords(othersOut) {
		if !utf8.Valid(nameRaw) {
			return nil, errCheckpointUnavailable
		}
		entries[string(nameRaw)] = indexEntry{}
	}

	ignoredOut, err := runGit(scanCtx, realRoot, "ls-files", "--others", "--ignored", "--directory", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	ignoredRecs := splitNULRecords(ignoredOut)
	ignored := make([]string, 0, len(ignoredRecs))
	for _, nameRaw := range ignoredRecs {
		if !utf8.Valid(nameRaw) {
			return nil, errCheckpointUnavailable
		}
		ignored = append(ignored, string(nameRaw))
	}

	if len(entries)+len(ignored) > maxEntries {
		return nil, errBudgetExceeded
	}

	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)

	files := make(map[string]Version, len(entries))
	total := 0
	dirty := 0

	for _, name := range names {
		if scanCtx.Err() != nil {
			return nil, scanCtx.Err()
		}
		ent := entries[name]
		if ent.excluded {
			files[name] = ExcludedVersion()
			continue
		}

		dirFD, leaf, openErr := openParentNoFollow(realRoot, name, false)
		if openErr != nil {
			if errors.Is(openErr, unix.ENOENT) {
				files[name] = AbsentVersion()
			} else {
				files[name] = ExcludedVersion()
			}
			continue
		}
		fv, data, readErr := readFileAt(dirFD, leaf)
		_ = unix.Close(dirFD)
		if readErr != nil {
			files[name] = ExcludedVersion()
			continue
		}
		if fv == nil {
			files[name] = AbsentVersion()
			continue
		}

		fv.size = len(data)
		fv.indexed = ent.oid != ""
		total += len(data)
		if ent.oid != "" && matchesGitBlobOID(ent.oid, data) {
			fv.Blob = ent.oid
		} else {
			dirty += len(data)
			fv.Data = base64.StdEncoding.EncodeToString(data)
		}
		if total > maxTotalBytes || dirty > maxDirtyBytes {
			return nil, errBudgetExceeded
		}
		files[name] = PresentVersion(fv)
	}

	// Re-verify identity at end of scan to reject concurrent branch/HEAD/index mutations.
	indexBytesAfter, err := runGit(scanCtx, realRoot, "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	keyAfter, err := worktreeIdentity(scanCtx, realRoot, indexBytesAfter)
	if err != nil || keyAfter != key {
		return nil, errIdentityMismatch
	}

	return &Snapshot{
		Identity: key,
		Files:    files,
		Ignored:  ignored,
	}, nil
}

// A partial restore can combine disjoint dirty files from two individually
// valid snapshots. Charge the proposed final tree before touching any path.
// The identity check pins the index, so clean blobs and indexed deletions
// have the same accounting on both sides.
func fitsAfterRestore(now *Snapshot, changes []FileChange) bool {
	entries := len(now.Files) + len(now.Ignored)
	total, dirty := 0, 0
	charge := func(v Version, sign int) {
		if v.Kind != VersionPresent {
			return
		}
		total += sign * v.File.size
		if v.File.Blob == "" {
			dirty += sign * v.File.size
		}
	}
	for _, v := range now.Files {
		charge(v, 1)
	}
	for _, ch := range changes {
		charge(ch.Current, -1)
		charge(ch.Target, 1)
		if ch.Current.Kind == VersionAbsent && ch.Target.Kind == VersionPresent && !ch.Target.File.indexed {
			entries++
		}
		if ch.Target.Kind == VersionAbsent && ch.Current.Kind == VersionPresent && !ch.Current.File.indexed {
			entries--
		}
	}
	return entries <= maxEntries && total <= maxTotalBytes && dirty <= maxDirtyBytes
}

func versionsMatch(actual, expected Version) bool {
	if actual.Kind == VersionAbsent && expected.Kind == VersionAbsent {
		return true
	}
	if actual.Kind == VersionPresent && expected.Kind == VersionPresent &&
		actual.File != nil && expected.File != nil &&
		actual.File.Hash == expected.File.Hash &&
		actual.File.Mode == expected.File.Mode {
		return true
	}
	return false
}

func loadVersionContents(ctx context.Context, realRoot string, v Version) ([]byte, error) {
	if v.Kind == VersionAbsent {
		return nil, nil
	}
	if v.Kind != VersionPresent || v.File == nil {
		return nil, errVerificationFailed
	}
	var data []byte
	var err error
	if v.File.Blob != "" {
		if !isValidHexOID(v.File.Blob) {
			return nil, errVerificationFailed
		}
		data, err = runGit(ctx, realRoot, "cat-file", "blob", v.File.Blob)
		if err != nil {
			return nil, err
		}
	} else {
		data, err = base64.StdEncoding.DecodeString(v.File.Data)
		if err != nil {
			return nil, err
		}
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != v.File.Hash {
		return nil, errVerificationFailed
	}
	return data, nil
}

func randomTempName() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return ".fibe-" + hex.EncodeToString(b[:]), nil
}

func writeAllFD(fd int, data []byte) error {
	for len(data) > 0 {
		n, err := unix.Write(fd, data)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func replaceFileAt(realRoot, relPath string, expected, target Version, data []byte) error {
	create := expected.Kind == VersionAbsent
	dirFD, leaf, err := openParentNoFollow(realRoot, relPath, create)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dirFD) }()

	if target.Kind == VersionAbsent {
		fv, _, readErr := readFileAt(dirFD, leaf)
		if readErr != nil {
			return readErr
		}
		if !versionsMatch(PresentVersion(fv), expected) {
			return errVerificationFailed
		}
		return unix.Unlinkat(dirFD, leaf, 0)
	}
	if target.Kind != VersionPresent || target.File == nil {
		return errVerificationFailed
	}

	tmp, err := randomTempName()
	if err != nil {
		return err
	}
	f, err := openatRetry(dirFD, tmp, unix.O_CREAT|unix.O_WRONLY|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	tmpExists := true
	defer func() {
		if tmpExists {
			_ = unix.Unlinkat(dirFD, tmp, 0)
		}
	}()

	writeErr := writeAllFD(f, data)
	if writeErr == nil {
		writeErr = unix.Fchmod(f, uint32(target.File.Mode&0o777))
	}
	closeErr := unix.Close(f)
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}

	fv, _, readErr := readFileAt(dirFD, leaf)
	if readErr != nil {
		return readErr
	}
	if !versionsMatch(PresentVersion(fv), expected) {
		return errVerificationFailed
	}

	if expected.Kind == VersionAbsent {
		// Linkat atomically fails with EEXIST if any file or symlink appeared at leaf.
		if err := unix.Linkat(dirFD, tmp, dirFD, leaf, 0); err != nil {
			return err
		}
		// Unlink temporary name so leaf has nlink == 1.
		tmpExists = false
		return unix.Unlinkat(dirFD, tmp, 0)
	}

	if err := unix.Renameat(dirFD, tmp, dirFD, leaf); err != nil {
		return err
	}
	tmpExists = false
	return nil
}

// fileHasVersion reports whether the file on disk is known to have this version.
func fileHasVersion(realRoot string, relPath string, expected Version) bool {
	dirFD, leaf, err := openParentNoFollow(realRoot, relPath, false)
	if err != nil {
		return errors.Is(err, unix.ENOENT) && expected.Kind == VersionAbsent
	}
	defer func() { _ = unix.Close(dirFD) }()
	fv, _, err := readFileAt(dirFD, leaf)
	return err == nil && versionsMatch(PresentVersion(fv), expected)
}

// RestoreWorktree atomically verifies and applies changes against expectedIdentity,
// performing best-effort reverse rollback if any file fails during application.
// The error wraps errRestoreIncomplete when a file may still differ from before.
func RestoreWorktree(ctx context.Context, root string, expectedIdentity string, changes []FileChange) error {
	return restoreWorktreeWithHook(ctx, root, expectedIdentity, changes, nil)
}

func restoreWorktreeWithHook(
	ctx context.Context,
	root string,
	expectedIdentity string,
	changes []FileChange,
	beforeApply func(index int, path string) error,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	restoreCtx, cancel := context.WithTimeout(ctx, restoreTimeout)
	defer cancel()

	realRoot, err := resolveRealRoot(root)
	if err != nil {
		return err
	}

	type preparedChange struct {
		path        string
		current     Version
		target      Version
		targetBytes []byte
		oldBytes    []byte
	}

	// Phase 1: Verify every target file and pre-load all recovery bytes before mutating disk.
	prepared := make([]preparedChange, 0, len(changes))
	for _, ch := range changes {
		if ch.Current.Kind == VersionExcluded || ch.Target.Kind == VersionExcluded {
			return errVerificationFailed
		}
		var actual Version
		var oldBytes []byte
		dirFD, leaf, openErr := openParentNoFollow(realRoot, ch.Path, false)
		if openErr != nil {
			if !errors.Is(openErr, unix.ENOENT) {
				return openErr
			}
			actual = AbsentVersion()
		} else {
			fv, data, readErr := readFileAt(dirFD, leaf)
			_ = unix.Close(dirFD)
			if readErr != nil {
				return readErr
			}
			if fv == nil {
				actual = AbsentVersion()
			} else {
				actual = PresentVersion(fv)
				oldBytes = data
			}
		}
		if !versionsMatch(actual, ch.Current) {
			return errVerificationFailed
		}
		targetBytes, err := loadVersionContents(restoreCtx, realRoot, ch.Target)
		if err != nil {
			return err
		}
		prepared = append(prepared, preparedChange{
			path:        ch.Path,
			current:     ch.Current,
			target:      ch.Target,
			targetBytes: targetBytes,
			oldBytes:    oldBytes,
		})
	}

	indexBytes, err := runGit(restoreCtx, realRoot, "ls-files", "-s", "-z")
	if err != nil {
		return err
	}
	curIdentity, err := worktreeIdentity(restoreCtx, realRoot, indexBytes)
	if err != nil || curIdentity != expectedIdentity {
		return errIdentityMismatch
	}

	// Phase 2: Apply each file change and roll back applied files in reverse order on failure.
	type appliedChange struct {
		path        string
		applied     Version
		previous    Version
		previousRaw []byte
	}
	done := make([]appliedChange, 0, len(prepared))
	rollBack := func(cause error, complete bool) error {
		for j := len(done) - 1; j >= 0; j-- {
			if replaceFileAt(realRoot, done[j].path, done[j].applied, done[j].previous, done[j].previousRaw) != nil {
				complete = false
			}
		}
		if complete {
			return cause
		}
		return fmt.Errorf("%w: %w", errRestoreIncomplete, cause)
	}
	for i, item := range prepared {
		if beforeApply != nil {
			if hookErr := beforeApply(i, item.path); hookErr != nil {
				return rollBack(hookErr, true)
			}
		}
		if err := replaceFileAt(realRoot, item.path, item.current, item.target, item.targetBytes); err != nil {
			return rollBack(err, fileHasVersion(realRoot, item.path, item.current))
		}
		done = append(done, appliedChange{
			path:        item.path,
			applied:     item.target,
			previous:    item.current,
			previousRaw: item.oldBytes,
		})
	}

	return nil
}
