package trustedfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	// MaxFileBytes is the 32 MiB ceiling enforced on read and write operations.
	MaxFileBytes = 32 * 1024 * 1024
	// LinesCap is the 8 MiB ceiling enforced on text line counting.
	LinesCap = 8 * 1024 * 1024
	// MaxListEntries is the maximum number of directory entries scanned per listing.
	MaxListEntries = 10_000
	// MaxSymlinkHops bounds symlink resolution depth to prevent loops.
	MaxSymlinkHops = 40
	// DefaultOperationTimeout is the default deadline applied to trustedfs operations.
	DefaultOperationTimeout = 10 * time.Second
	// BinaryDetectBytes is the prefix size inspected for NUL bytes.
	BinaryDetectBytes = 8192
	// linesChunkBytes is the streaming chunk size for line counting.
	linesChunkBytes = 1024 * 1024
)

// ErrorKind categorizes trustedfs failures for HTTP status mapping.
type ErrorKind string

const (
	ErrKindUnavailable ErrorKind = "unavailable"
	ErrKindTooLarge    ErrorKind = "too_large"
	ErrKindPermission  ErrorKind = "permission"
	ErrKindTimeout     ErrorKind = "timeout"
)

// Sentinel errors for errors.Is checks.
var (
	ErrUnavailable = errors.New("file not found or outside trusted roots")
	ErrTooLarge    = errors.New("file operation exceeds size limit")
	ErrPermission  = errors.New("permission denied")
	ErrTimeout     = errors.New("safe file operation failed")
)

// Error is a typed error carrying HTTP status code and NestJS exception class name.
type Error struct {
	Kind       ErrorKind
	StatusCode int
	ErrName    string
	Message    string
	Errno      string
	Err        error
}

func (e *Error) Error() string {
	return e.Message
}

func (e *Error) Unwrap() error {
	if e.Err != nil {
		return e.Err
	}
	switch e.Kind {
	case ErrKindTooLarge:
		return ErrTooLarge
	case ErrKindPermission:
		return ErrPermission
	case ErrKindTimeout:
		return ErrTimeout
	default:
		return ErrUnavailable
	}
}

func (e *Error) Is(target error) bool {
	switch target {
	case ErrUnavailable:
		return e.Kind == ErrKindUnavailable
	case ErrTooLarge:
		return e.Kind == ErrKindTooLarge
	case ErrPermission:
		return e.Kind == ErrKindPermission
	case ErrTimeout:
		return e.Kind == ErrKindTimeout
	default:
		return false
	}
}

func errUnavailable(cause error) *Error {
	return &Error{
		Kind:       ErrKindUnavailable,
		StatusCode: http.StatusNotFound,
		ErrName:    "NotFoundException",
		Message:    "File not found or outside trusted roots",
		Err:        cause,
	}
}

func errTooLarge(msg string) *Error {
	return &Error{
		Kind:       ErrKindTooLarge,
		StatusCode: http.StatusRequestEntityTooLarge,
		ErrName:    "PayloadTooLargeException",
		Message:    msg,
	}
}

func errWritePermission(errnoName, relPath string, cause error) *Error {
	if errnoName == "" {
		errnoName = "EACCES"
	}
	return &Error{
		Kind:       ErrKindPermission,
		StatusCode: http.StatusForbidden,
		ErrName:    "ForbiddenException",
		Message:    fmt.Sprintf("%s: permission denied, write '%s'", errnoName, relPath),
		Errno:      errnoName,
		Err:        cause,
	}
}

func errTimeout(cause error) *Error {
	return &Error{
		Kind:       ErrKindTimeout,
		StatusCode: http.StatusServiceUnavailable,
		ErrName:    "ServiceUnavailableException",
		Message:    "Safe file operation failed",
		Err:        cause,
	}
}

// IsNotFound reports whether err is a trustedfs 404 unavailable error.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrUnavailable)
}

// IsForbidden reports whether err is a trustedfs 403 permission error.
func IsForbidden(err error) bool {
	return errors.Is(err, ErrPermission)
}

// IsTooLarge reports whether err is a trustedfs 413 payload-too-large error.
func IsTooLarge(err error) bool {
	return errors.Is(err, ErrTooLarge)
}

// Scope defines the primary root, additional admitted target roots (such as linked
// playground repositories), and path segment blacklist for trusted file operations.
type Scope struct {
	Root         string
	TrustedRoots []string
	IgnoredNames []string
}

// TrustedFileScope is an alias for Scope matching TypeScript naming.
type TrustedFileScope = Scope

// EntryType identifies the kind of filesystem entry.
type EntryType string

const (
	EntryTypeFile      EntryType = "file"
	EntryTypeDirectory EntryType = "directory"
	EntryTypeSymlink   EntryType = "symlink"
	EntryTypeOther     EntryType = "other"
)

// DirectoryEntry represents one admitted entry in a directory listing.
type DirectoryEntry struct {
	Name  string    `json:"name"`
	Type  EntryType `json:"type"`
	Mtime float64   `json:"mtime"`
}

// DirectorySnapshot contains the entries and device:inode identity of an open directory fd.
type DirectorySnapshot struct {
	Identity string           `json:"identity"`
	Entries  []DirectoryEntry `json:"entries"`
}

// StatResult describes an admitted path's entry type and mtime (ms).
type StatResult struct {
	Type  EntryType `json:"type"`
	Mtime float64   `json:"mtime"`
}

// LineCountResult holds line count and binary/cap classification for a file.
type LineCountResult struct {
	Lines   int  `json:"lines"`
	Binary  bool `json:"binary"`
	Skipped bool `json:"skipped"`
}

// OpenedFile wraps a descriptor-walk-opened regular file ready for streaming (e.g. http.ServeContent).
// The caller is responsible for calling Close.
type OpenedFile struct {
	File          *os.File
	Size          int64
	ModTime       time.Time
	CanonicalPath string
}

// Close closes the underlying file descriptor.
func (o *OpenedFile) Close() error {
	if o == nil || o.File == nil {
		return nil
	}
	return o.File.Close()
}

// testHooks allows deterministic TOCTOU symlink-swap race tests without modifying production paths.
type testHooks struct {
	beforeOpenPart func(part string)
	beforeOpenLeaf func(leaf string)
}

// activeTestHooks is nil in production and only set by white-box race tests.
var activeTestHooks *testHooks

// IsBinary returns true when the prefix (up to 8 KiB) contains a NUL byte.
func IsBinary(data []byte) bool {
	n := len(data)
	if n > BinaryDetectBytes {
		n = BinaryDetectBytes
	}
	return bytes.IndexByte(data[:n], 0) >= 0
}

// IsUTF8Text returns true when data is non-binary and valid UTF-8.
func IsUTF8Text(data []byte) bool {
	return !IsBinary(data) && utf8.Valid(data)
}

var unsafeUploadCharsRe = regexp.MustCompile(`[^a-zA-Z0-9._-]`)

// SanitizeUploadFilename matches basename(filename).replace(/[^a-zA-Z0-9._-]/g, '_') || 'upload'.
func SanitizeUploadFilename(filename string) string {
	base := unixBasename(filename)
	safe := unsafeUploadCharsRe.ReplaceAllString(base, "_")
	if safe == "" {
		return "upload"
	}
	return safe
}

// unixBasename extracts the last path component using '/' (matching POSIX basename on Linux/macOS).
func unixBasename(p string) string {
	// Trim trailing slashes unless the entire string is slashes.
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndexByte(trimmed, '/'); idx >= 0 {
		return trimmed[idx+1:]
	}
	return trimmed
}

// RealpathAllowMissing resolves all existing symlinks along path while preserving
// trailing non-existent segments, matching Python's os.path.realpath behavior with
// an explicit MaxSymlinkHops (40) loop guard.
func RealpathAllowMissing(p string) (string, error) {
	if strings.ContainsRune(p, 0) {
		return "", unix.EINVAL
	}
	absPath, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	cleaned := filepath.Clean(absPath)
	if cleaned == "/" {
		return "/", nil
	}

	queue := splitPathSegments(cleaned)
	resolved := "/"
	hops := 0

	for len(queue) > 0 {
		seg := queue[0]
		queue = queue[1:]

		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			resolved = filepath.Dir(resolved)
			continue
		}

		next := filepath.Join(resolved, seg)
		info, err := os.Lstat(next)
		if err != nil {
			// Match Python posixpath._joinrealpath: if lstat fails (ENOENT, ENOTDIR, EACCES, etc.),
			// keep the segment unresolved and continue lexical resolution for remaining segments.
			// Actual openat will enforce permissions and missing parent checks.
			resolved = next
			continue
		}

		if info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > MaxSymlinkHops {
				return "", unix.ELOOP
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", err
			}
			targetSegs := splitPathSegments(target)
			if filepath.IsAbs(target) {
				resolved = "/"
			}
			// Prepend target segments before remaining queue.
			nextQueue := make([]string, 0, len(targetSegs)+len(queue))
			nextQueue = append(nextQueue, targetSegs...)
			nextQueue = append(nextQueue, queue...)
			queue = nextQueue
			continue
		}

		resolved = next
	}

	return resolved, nil
}

func splitPathSegments(p string) []string {
	trimmed := strings.TrimPrefix(p, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

func isInside(root, target string) bool {
	if root == "/" {
		return strings.HasPrefix(target, "/")
	}
	return target == root || strings.HasPrefix(target, root+"/")
}

func makeIgnoredSet(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return set
}

type admittedTarget struct {
	authority  string
	canonical  string
	parts      []string
	ignoredSet map[string]bool
}

// admit validates lexical containment, dangling symlinks, canonical root authority,
// and ignored segments without opening any descriptors yet.
func admit(scope Scope, action, relPath string) (*admittedTarget, error) {
	if strings.TrimSpace(scope.Root) == "" {
		return nil, errUnavailable(errors.New("empty root"))
	}
	if filepath.IsAbs(relPath) || strings.ContainsRune(relPath, 0) {
		return nil, errUnavailable(errors.New("invalid relative path"))
	}

	rootAbs, err := filepath.Abs(scope.Root)
	if err != nil {
		return nil, errUnavailable(err)
	}
	rootAbs = filepath.Clean(rootAbs)
	lexical := filepath.Clean(filepath.Join(rootAbs, relPath))

	if !isInside(rootAbs, lexical) {
		return nil, errUnavailable(errors.New("lexical path escape"))
	}

	ignoredSet := makeIgnoredSet(scope.IgnoredNames)
	relLex, err := filepath.Rel(rootAbs, lexical)
	if err != nil {
		return nil, errUnavailable(err)
	}
	for _, seg := range strings.Split(relLex, string(os.PathSeparator)) {
		if ignoredSet[seg] {
			return nil, errUnavailable(errors.New("ignored segment in lexical path"))
		}
	}

	// Reject dangling symlinks (lexists && !exists).
	if _, lerr := os.Lstat(lexical); lerr == nil {
		if _, serr := os.Stat(lexical); serr != nil {
			return nil, errUnavailable(serr)
		}
	}

	canonical, err := RealpathAllowMissing(lexical)
	if err != nil {
		return nil, errUnavailable(err)
	}

	roots := make([]string, 0, 1+len(scope.TrustedRoots))
	if r, err := RealpathAllowMissing(rootAbs); err == nil {
		roots = append(roots, r)
	} else {
		return nil, errUnavailable(err)
	}
	for _, tr := range scope.TrustedRoots {
		if strings.TrimSpace(tr) == "" {
			continue
		}
		if r, err := RealpathAllowMissing(tr); err == nil {
			roots = append(roots, r)
		}
	}

	var authority string
	for _, r := range roots {
		if isInside(r, canonical) {
			if len(r) > len(authority) {
				authority = r
			}
		}
	}
	if authority == "" {
		return nil, errUnavailable(errors.New("canonical path outside trusted roots"))
	}

	relCanonical, err := filepath.Rel(authority, canonical)
	if err != nil {
		return nil, errUnavailable(err)
	}
	parts := strings.Split(relCanonical, string(os.PathSeparator))
	for _, seg := range parts {
		if ignoredSet[seg] {
			return nil, errUnavailable(errors.New("ignored segment in canonical path"))
		}
	}

	if len(parts) == 1 && parts[0] == "." {
		if action != "list" && action != "stat" {
			return nil, errUnavailable(errors.New("action not allowed on root"))
		}
		parts = nil
	}

	return &admittedTarget{
		authority:  authority,
		canonical:  canonical,
		parts:      parts,
		ignoredSet: ignoredSet,
	}, nil
}

// openDirectoryNoFollow walks from "/" to dirPath using openat + O_NOFOLLOW + O_CLOEXEC.
func openDirectoryNoFollow(dirPath string) (int, error) {
	fd, err := openRetry("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	trimmed := strings.Trim(dirPath, "/")
	if trimmed == "" {
		return fd, nil
	}
	for _, part := range strings.Split(trimmed, "/") {
		if part == "" {
			continue
		}
		if activeTestHooks != nil && activeTestHooks.beforeOpenPart != nil {
			activeTestHooks.beforeOpenPart(part)
		}
		nextFd, err := openatRetry(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			_ = unix.Close(fd)
			return -1, err
		}
		_ = unix.Close(fd)
		fd = nextFd
	}
	return fd, nil
}

func openRetry(path string, flags int, mode uint32) (int, error) {
	for {
		fd, err := unix.Open(path, flags, mode)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return fd, err
	}
}

func openatRetry(dirFd int, path string, flags int, mode uint32) (int, error) {
	for {
		fd, err := unix.Openat(dirFd, path, flags, mode)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return fd, err
	}
}

func mkdiratRetry(dirFd int, path string, mode uint32) error {
	for {
		err := unix.Mkdirat(dirFd, path, mode)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

func walkParents(authorityFd int, parts []string, createMissing bool) (int, error) {
	fd := authorityFd
	for _, part := range parts {
		if createMissing {
			if err := mkdiratRetry(fd, part, 0o777); err != nil && !errors.Is(err, unix.EEXIST) {
				// Let openat report the exact errno unless mkdirat failed with permission error.
				if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
					_ = unix.Close(fd)
					return -1, err
				}
			}
		}
		if activeTestHooks != nil && activeTestHooks.beforeOpenPart != nil {
			activeTestHooks.beforeOpenPart(part)
		}
		nextFd, err := openatRetry(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			_ = unix.Close(fd)
			return -1, err
		}
		_ = unix.Close(fd)
		fd = nextFd
	}
	return fd, nil
}

func mapOSError(err error, action, relPath string) error {
	if err == nil {
		return nil
	}
	var te *Error
	if errors.As(err, &te) {
		return te
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return errTimeout(err)
	}
	var errno unix.Errno
	if errors.As(err, &errno) {
		if action == "write" && (errno == unix.EACCES || errno == unix.EPERM) {
			return errWritePermission(unix.ErrnoName(errno), relPath, err)
		}
	}
	return errUnavailable(err)
}

func modeToEntryType(mode uint32) EntryType {
	switch mode & unix.S_IFMT {
	case unix.S_IFDIR:
		return EntryTypeDirectory
	case unix.S_IFREG:
		return EntryTypeFile
	case unix.S_IFLNK:
		return EntryTypeSymlink
	default:
		return EntryTypeOther
	}
}

func checkCtx(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return errTimeout(err)
	}
	return nil
}

// StatTrustedPath resolves and stats a path inside scope without following races.
func StatTrustedPath(ctx context.Context, scope Scope, relPath string) (StatResult, error) {
	if err := checkCtx(ctx); err != nil {
		return StatResult{}, err
	}
	target, err := admit(scope, "stat", relPath)
	if err != nil {
		return StatResult{}, err
	}

	fd, err := openDirectoryNoFollow(target.authority)
	if err != nil {
		return StatResult{}, mapOSError(err, "stat", relPath)
	}

	if len(target.parts) == 0 {
		defer unix.Close(fd)
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return StatResult{}, mapOSError(err, "stat", relPath)
		}
		return StatResult{
			Type:  EntryTypeDirectory,
			Mtime: statMtimeMs(&st),
		}, nil
	}

	parentFd, err := walkParents(fd, target.parts[:len(target.parts)-1], false)
	if err != nil {
		return StatResult{}, mapOSError(err, "stat", relPath)
	}
	defer unix.Close(parentFd)

	leaf := target.parts[len(target.parts)-1]
	if activeTestHooks != nil && activeTestHooks.beforeOpenLeaf != nil {
		activeTestHooks.beforeOpenLeaf(leaf)
	}
	fileFd, err := openatRetry(parentFd, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return StatResult{}, mapOSError(err, "stat", relPath)
	}
	defer unix.Close(fileFd)

	var st unix.Stat_t
	if err := unix.Fstat(fileFd, &st); err != nil {
		return StatResult{}, mapOSError(err, "stat", relPath)
	}
	kind := modeToEntryType(uint32(st.Mode))
	if kind == EntryTypeSymlink {
		kind = EntryTypeOther
	}
	return StatResult{
		Type:  kind,
		Mtime: statMtimeMs(&st),
	}, nil
}

// ReadTrustedDir reads an admitted directory and returns its entries and dev:ino identity.
// Symlink entries are resolved recursively via StatTrustedPath; entries resolving outside
// scope, broken, or into ignored segments are silently omitted.
func ReadTrustedDir(ctx context.Context, scope Scope, relPath string) (DirectorySnapshot, error) {
	if err := checkCtx(ctx); err != nil {
		return DirectorySnapshot{}, err
	}
	target, err := admit(scope, "list", relPath)
	if err != nil {
		return DirectorySnapshot{}, err
	}

	fd, err := openDirectoryNoFollow(target.authority)
	if err != nil {
		return DirectorySnapshot{}, mapOSError(err, "list", relPath)
	}

	dirFd, err := walkParents(fd, target.parts, false)
	if err != nil {
		return DirectorySnapshot{}, mapOSError(err, "list", relPath)
	}
	defer unix.Close(dirFd)

	var dirSt unix.Stat_t
	if err := unix.Fstat(dirFd, &dirSt); err != nil {
		return DirectorySnapshot{}, mapOSError(err, "list", relPath)
	}

	dupFd, err := unix.FcntlInt(uintptr(dirFd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return DirectorySnapshot{}, mapOSError(err, "list", relPath)
	}
	dirFile := os.NewFile(uintptr(dupFd), "")
	defer dirFile.Close()

	entries := make([]DirectoryEntry, 0)
	index := 0

	for {
		if err := checkCtx(ctx); err != nil {
			return DirectorySnapshot{}, err
		}
		names, readErr := dirFile.Readdirnames(512)
		for _, name := range names {
			if index >= MaxListEntries {
				return DirectorySnapshot{}, errTooLarge("File operation exceeds the size limit")
			}
			index++
			if target.ignoredSet[name] {
				continue
			}

			var st unix.Stat_t
			if err := unix.Fstatat(dirFd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				return DirectorySnapshot{}, mapOSError(err, "list", relPath)
			}

			kind := modeToEntryType(uint32(st.Mode))
			mtime := statMtimeMs(&st)

			if kind == EntryTypeSymlink {
				childRel := name
				if relPath != "" && relPath != "." {
					childRel = filepath.Join(relPath, name)
				}
				resolved, statErr := StatTrustedPath(ctx, scope, childRel)
				if statErr != nil {
					continue
				}
				kind = resolved.Type
				mtime = resolved.Mtime
			}

			entries = append(entries, DirectoryEntry{
				Name:  name,
				Type:  kind,
				Mtime: mtime,
			})
		}

		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return DirectorySnapshot{}, mapOSError(readErr, "list", relPath)
		}
	}

	return DirectorySnapshot{
		Identity: statIdentity(&dirSt),
		Entries:  entries,
	}, nil
}

// ListTrustedDirectory returns only the entries of ReadTrustedDir.
func ListTrustedDirectory(ctx context.Context, scope Scope, relPath string) ([]DirectoryEntry, error) {
	snap, err := ReadTrustedDir(ctx, scope, relPath)
	if err != nil {
		return nil, err
	}
	return snap.Entries, nil
}

// openRegularFileForRead performs descriptor-walk openat and validates S_ISREG.
func openRegularFileForRead(ctx context.Context, scope Scope, action, relPath string) (int, unix.Stat_t, string, error) {
	var zero unix.Stat_t
	if err := checkCtx(ctx); err != nil {
		return -1, zero, "", err
	}
	target, err := admit(scope, action, relPath)
	if err != nil {
		return -1, zero, "", err
	}
	if len(target.parts) == 0 {
		return -1, zero, "", errUnavailable(errors.New("cannot read root"))
	}

	fd, err := openDirectoryNoFollow(target.authority)
	if err != nil {
		return -1, zero, "", mapOSError(err, action, relPath)
	}

	parentFd, err := walkParents(fd, target.parts[:len(target.parts)-1], false)
	if err != nil {
		return -1, zero, "", mapOSError(err, action, relPath)
	}
	defer unix.Close(parentFd)

	leaf := target.parts[len(target.parts)-1]
	if activeTestHooks != nil && activeTestHooks.beforeOpenLeaf != nil {
		activeTestHooks.beforeOpenLeaf(leaf)
	}
	fileFd, err := openatRetry(parentFd, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, zero, "", mapOSError(err, action, relPath)
	}

	var st unix.Stat_t
	if err := unix.Fstat(fileFd, &st); err != nil {
		_ = unix.Close(fileFd)
		return -1, zero, "", mapOSError(err, action, relPath)
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fileFd)
		return -1, zero, "", errUnavailable(errors.New("not a regular file"))
	}
	return fileFd, st, target.canonical, nil
}

// OpenTrustedFile opens an admitted regular file via O_NOFOLLOW descriptor walk and returns
// the live *os.File handle (suitable for zero-copy http.ServeContent without reopening paths).
// Files exceeding MaxFileBytes are rejected with 413.
func OpenTrustedFile(ctx context.Context, scope Scope, relPath string) (*OpenedFile, error) {
	fileFd, st, canonical, err := openRegularFileForRead(ctx, scope, "read", relPath)
	if err != nil {
		return nil, err
	}
	if st.Size > MaxFileBytes {
		_ = unix.Close(fileFd)
		return nil, errTooLarge("File operation exceeds the size limit")
	}
	_ = unix.SetNonblock(fileFd, false)
	return &OpenedFile{
		File:          os.NewFile(uintptr(fileFd), canonical),
		Size:          st.Size,
		ModTime:       statModTime(&st),
		CanonicalPath: canonical,
	}, nil
}

// ReadTrustedFile reads up to MaxFileBytes from an admitted regular file.
func ReadTrustedFile(ctx context.Context, scope Scope, relPath string) ([]byte, error) {
	opened, err := OpenTrustedFile(ctx, scope, relPath)
	if err != nil {
		return nil, err
	}
	defer opened.Close()

	data, err := io.ReadAll(io.LimitReader(opened.File, MaxFileBytes+1))
	if err != nil {
		return nil, mapOSError(err, "read", relPath)
	}
	if len(data) > MaxFileBytes {
		return nil, errTooLarge("File operation exceeds the size limit")
	}
	return data, nil
}

// InspectTrustedFile verifies a regular file inside scope and returns its canonical path
// for metadata purposes only. Callers must never reopen the returned path for content I/O.
func InspectTrustedFile(ctx context.Context, scope Scope, relPath string) (string, error) {
	fileFd, _, canonical, err := openRegularFileForRead(ctx, scope, "inspect", relPath)
	if err != nil {
		return "", err
	}
	_ = unix.Close(fileFd)
	return canonical, nil
}

// CountTrustedFileLines counts lines matching JS `content.split('\n').length` under the same
// admission rules as ReadTrustedFile. Binary files (NUL in first 8 KiB) and files > 8 MiB
// return Lines: 0 with Binary or Skipped set.
func CountTrustedFileLines(ctx context.Context, scope Scope, relPath string) (LineCountResult, error) {
	fileFd, st, canonical, err := openRegularFileForRead(ctx, scope, "lines", relPath)
	if err != nil {
		return LineCountResult{}, err
	}
	_ = unix.SetNonblock(fileFd, false)
	f := os.NewFile(uintptr(fileFd), canonical)
	defer f.Close()

	if st.Size > LinesCap {
		return LineCountResult{Lines: 0, Binary: false, Skipped: true}, nil
	}

	head := make([]byte, BinaryDetectBytes)
	n, readErr := readFullOrEOF(f, head)
	if readErr != nil {
		return LineCountResult{}, mapOSError(readErr, "lines", relPath)
	}
	head = head[:n]
	if bytes.IndexByte(head, 0) >= 0 {
		return LineCountResult{Lines: 0, Binary: true, Skipped: false}, nil
	}

	total := int64(len(head))
	newlines := bytes.Count(head, []byte{'\n'})

	if n == BinaryDetectBytes {
		buf := make([]byte, linesChunkBytes)
		for {
			if err := checkCtx(ctx); err != nil {
				return LineCountResult{}, err
			}
			cn, err := f.Read(buf)
			if cn > 0 {
				total += int64(cn)
				if total > LinesCap {
					return LineCountResult{Lines: 0, Binary: false, Skipped: true}, nil
				}
				newlines += bytes.Count(buf[:cn], []byte{'\n'})
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return LineCountResult{}, mapOSError(err, "lines", relPath)
			}
		}
	}

	return LineCountResult{
		Lines:   newlines + 1,
		Binary:  false,
		Skipped: false,
	}, nil
}

func readFullOrEOF(r io.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.Read(buf[total:])
		total += n
		if errors.Is(err, io.EOF) {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// WriteTrustedFile writes content to an admitted regular file, creating missing parent
// directories inside the admitted authority and rejecting writes over MaxFileBytes before
// modifying the target.
func WriteTrustedFile(ctx context.Context, scope Scope, relPath string, content []byte) error {
	if err := checkCtx(ctx); err != nil {
		return err
	}
	if len(content) > MaxFileBytes {
		return errTooLarge("File exceeds 32 MiB")
	}
	target, err := admit(scope, "write", relPath)
	if err != nil {
		return err
	}
	if len(target.parts) == 0 {
		return errUnavailable(errors.New("cannot write root"))
	}

	fd, err := openDirectoryNoFollow(target.authority)
	if err != nil {
		return mapOSError(err, "write", relPath)
	}

	parentFd, err := walkParents(fd, target.parts[:len(target.parts)-1], true)
	if err != nil {
		return mapOSError(err, "write", relPath)
	}
	defer unix.Close(parentFd)

	leaf := target.parts[len(target.parts)-1]
	fileFd, _, err := openLeafForWrite(parentFd, leaf)
	if err != nil {
		return mapOSError(err, "write", relPath)
	}
	defer unix.Close(fileFd)

	var st unix.Stat_t
	if err := unix.Fstat(fileFd, &st); err != nil {
		return mapOSError(err, "write", relPath)
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		return errUnavailable(errors.New("not a regular file"))
	}

	if err := ftruncateRetry(fileFd, 0); err != nil {
		return mapOSError(err, "write", relPath)
	}
	if err := writeAllFd(fileFd, content); err != nil {
		return mapOSError(err, "write", relPath)
	}
	return nil
}

// WriteTrustedFileFromReader streams from r into an admitted regular file capped at maxBytes
// (clamped to MaxFileBytes). If maxBytes <= 0, MaxFileBytes is used. Oversized streams
// never truncate an existing file and clean up newly created files.
func WriteTrustedFileFromReader(ctx context.Context, scope Scope, relPath string, r io.Reader, maxBytes int64) (int64, error) {
	if err := checkCtx(ctx); err != nil {
		return 0, err
	}
	limit := maxBytes
	if limit <= 0 || limit > MaxFileBytes {
		limit = MaxFileBytes
	}

	target, err := admit(scope, "write", relPath)
	if err != nil {
		return 0, err
	}
	if len(target.parts) == 0 {
		return 0, errUnavailable(errors.New("cannot write root"))
	}

	fd, err := openDirectoryNoFollow(target.authority)
	if err != nil {
		return 0, mapOSError(err, "write", relPath)
	}

	parentFd, err := walkParents(fd, target.parts[:len(target.parts)-1], true)
	if err != nil {
		return 0, mapOSError(err, "write", relPath)
	}
	defer unix.Close(parentFd)

	leaf := target.parts[len(target.parts)-1]
	fileFd, created, err := openLeafForWrite(parentFd, leaf)
	if err != nil {
		return 0, mapOSError(err, "write", relPath)
	}

	var st unix.Stat_t
	if err := unix.Fstat(fileFd, &st); err != nil {
		_ = unix.Close(fileFd)
		return 0, mapOSError(err, "write", relPath)
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fileFd)
		return 0, errUnavailable(errors.New("not a regular file"))
	}

	_ = unix.SetNonblock(fileFd, false)

	if created {
		// Newly created file: stream directly to disk and unlink if stream overflows limit.
		outFile := os.NewFile(uintptr(fileFd), target.canonical)
		n, copyErr := copyWithLimit(ctx, outFile, r, limit)
		closeErr := outFile.Close()
		if copyErr != nil {
			_ = unix.Unlinkat(parentFd, leaf, 0)
			return 0, mapOSError(copyErr, "write", relPath)
		}
		if closeErr != nil {
			_ = unix.Unlinkat(parentFd, leaf, 0)
			return 0, mapOSError(closeErr, "write", relPath)
		}
		return n, nil
	}

	// Existing file: spool stream first so oversized/failing reads never truncate existing content.
	defer unix.Close(fileFd)
	spool, err := os.CreateTemp("", "fibe-upload-*")
	if err != nil {
		return 0, mapOSError(err, "write", relPath)
	}
	spoolPath := spool.Name()
	defer func() {
		_ = spool.Close()
		_ = os.Remove(spoolPath)
	}()

	n, copyErr := copyWithLimit(ctx, spool, r, limit)
	if copyErr != nil {
		return 0, mapOSError(copyErr, "write", relPath)
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return 0, mapOSError(err, "write", relPath)
	}
	if err := ftruncateRetry(fileFd, 0); err != nil {
		return 0, mapOSError(err, "write", relPath)
	}
	buf := make([]byte, 32*1024)
	for {
		if err := checkCtx(ctx); err != nil {
			return 0, err
		}
		rn, rerr := spool.Read(buf)
		if rn > 0 {
			if werr := writeAllFd(fileFd, buf[:rn]); werr != nil {
				return 0, mapOSError(werr, "write", relPath)
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return 0, mapOSError(rerr, "write", relPath)
		}
	}
	return n, nil
}

// UploadTrustedFile sanitizes filename, joins it with relDir, and streams r into the target file.
// Returns the relative path written (matching PlaygroundsService.uploadFile / AgentFilesService.uploadFile).
func UploadTrustedFile(ctx context.Context, scope Scope, relDir, filename string, r io.Reader, maxBytes int64) (string, error) {
	safeName := SanitizeUploadFilename(filename)
	relPath := safeName
	if relDir != "" {
		relPath = relDir + "/" + safeName
	}
	if _, err := WriteTrustedFileFromReader(ctx, scope, relPath, r, maxBytes); err != nil {
		return "", err
	}
	return relPath, nil
}

func openLeafForWrite(parentFd int, leaf string) (fileFd int, created bool, err error) {
	if activeTestHooks != nil && activeTestHooks.beforeOpenLeaf != nil {
		activeTestHooks.beforeOpenLeaf(leaf)
	}
	flags := unix.O_WRONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	fileFd, err = openatRetry(parentFd, leaf, flags, 0)
	if err == nil {
		return fileFd, false, nil
	}
	if !errors.Is(err, unix.ENOENT) {
		return -1, false, err
	}
	fileFd, err = openatRetry(parentFd, leaf, flags|unix.O_CREAT|unix.O_EXCL, 0o666)
	if err != nil {
		return -1, false, err
	}
	return fileFd, true, nil
}

func ftruncateRetry(fd int, length int64) error {
	for {
		err := unix.Ftruncate(fd, length)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

func writeAllFd(fd int, data []byte) error {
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

func copyWithLimit(ctx context.Context, dst io.Writer, src io.Reader, limit int64) (int64, error) {
	buf := make([]byte, 32*1024)
	var total int64
	for {
		if err := checkCtx(ctx); err != nil {
			return total, err
		}
		rn, rerr := src.Read(buf)
		if rn > 0 {
			if total+int64(rn) > limit {
				return total, errTooLarge("File exceeds 32 MiB")
			}
			written := 0
			for written < rn {
				wn, werr := dst.Write(buf[written:rn])
				written += wn
				if werr != nil {
					return total + int64(written), werr
				}
			}
			total += int64(rn)
		}
		if errors.Is(rerr, io.EOF) {
			return total, nil
		}
		if rerr != nil {
			return total, rerr
		}
	}
}
