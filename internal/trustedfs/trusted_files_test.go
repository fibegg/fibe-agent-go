package trustedfs

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func setupTrustedFixture(t *testing.T) (fixture, workspace, repo, outside string) {
	t.Helper()
	fixture = t.TempDir()
	workspace = filepath.Join(fixture, "workspace")
	repo = filepath.Join(fixture, "selected-repo")
	outside = filepath.Join(fixture, "outside")
	for _, d := range []string{workspace, repo, outside} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "ordinary.txt"), []byte("ordinary"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "source.txt"), []byte("repository"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "private.txt"), []byte("outside sentinel"), 0o644))
	require.NoError(t, os.Symlink(repo, filepath.Join(workspace, "linked-repo")))
	require.NoError(t, os.Symlink(outside, filepath.Join(workspace, "escape")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "private.txt"), filepath.Join(workspace, "escape.txt")))
	require.NoError(t, os.Symlink(filepath.Join(workspace, "missing"), filepath.Join(workspace, "broken")))
	return fixture, workspace, repo, outside
}

func TestReadWriteTrustedFilesAndSymlinkAdmission(t *testing.T) {
	_, workspace, repo, outside := setupTrustedFixture(t)
	ctx := context.Background()
	scope := Scope{
		Root:         workspace,
		TrustedRoots: []string{repo},
		IgnoredNames: []string{".git", "node_modules"},
	}

	// Ordinary file & trusted repo symlink succeed.
	data, err := ReadTrustedFile(ctx, scope, "ordinary.txt")
	require.NoError(t, err)
	require.Equal(t, "ordinary", string(data))

	data, err = ReadTrustedFile(ctx, scope, "linked-repo/source.txt")
	require.NoError(t, err)
	require.Equal(t, "repository", string(data))

	// Write inside linked trusted repo & nested new directories.
	require.NoError(t, WriteTrustedFile(ctx, scope, "linked-repo/source.txt", []byte("edited")))
	got, err := os.ReadFile(filepath.Join(repo, "source.txt"))
	require.NoError(t, err)
	require.Equal(t, "edited", string(got))

	uploaded, err := UploadTrustedFile(ctx, scope, "linked-repo/new/deep", "asset.txt", strings.NewReader("asset"), MaxFileBytes)
	require.NoError(t, err)
	require.Equal(t, "linked-repo/new/deep/asset.txt", uploaded)
	got, err = os.ReadFile(filepath.Join(repo, "new/deep/asset.txt"))
	require.NoError(t, err)
	require.Equal(t, "asset", string(got))

	// Escape symlinks, broken links, traversal, NUL bytes, absolute paths, and ignored segments fail with 404.
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "config"), []byte("gitcfg"), 0o644))
	for _, bad := range []string{
		"escape.txt",
		"escape/private.txt",
		"broken",
		"../outside/private.txt",
		"/etc/hosts",
		"file\x00.txt",
		".git/config",
		"missing.txt",
		"linked-repo",
	} {
		_, rerr := ReadTrustedFile(ctx, scope, bad)
		require.Error(t, rerr, "read should fail for %q", bad)
		require.True(t, IsNotFound(rerr), "expected 404 for %q, got %v", bad, rerr)

		werr := WriteTrustedFile(ctx, scope, bad, []byte("must not write"))
		if bad != "missing.txt" {
			require.Error(t, werr, "write should fail for %q", bad)
		}
	}

	// Upload into outside symlink or ignored segment fails and leaves outside untouched.
	_, err = UploadTrustedFile(ctx, scope, "escape", "private.txt", strings.NewReader("overwrite"), MaxFileBytes)
	require.Error(t, err)
	_, err = UploadTrustedFile(ctx, scope, ".git", "config", strings.NewReader("overwrite"), MaxFileBytes)
	require.Error(t, err)
	outsideBytes, err := os.ReadFile(filepath.Join(outside, "private.txt"))
	require.NoError(t, err)
	require.Equal(t, "outside sentinel", string(outsideBytes))

	// Removing repo from TrustedRoots immediately denies linked-repo access.
	narrowScope := Scope{Root: workspace, IgnoredNames: []string{".git"}}
	_, err = ReadTrustedFile(ctx, narrowScope, "linked-repo/source.txt")
	require.True(t, IsNotFound(err))
}

func TestReadTrustedDirOmitsUntrustedAndBrokenLinks(t *testing.T) {
	_, workspace, repo, _ := setupTrustedFixture(t)
	ctx := context.Background()
	scope := Scope{
		Root:         workspace,
		TrustedRoots: []string{repo},
		IgnoredNames: []string{".git"},
	}

	snap, err := ReadTrustedDir(ctx, scope, "")
	require.NoError(t, err)
	require.NotEmpty(t, snap.Identity)

	names := make(map[string]EntryType)
	for _, e := range snap.Entries {
		names[e.Name] = e.Type
	}
	require.Equal(t, EntryTypeFile, names["ordinary.txt"])
	require.Equal(t, EntryTypeDirectory, names["linked-repo"])
	require.NotContains(t, names, "escape")
	require.NotContains(t, names, "escape.txt")
	require.NotContains(t, names, "broken")
}

func TestRealpathAllowMissingAndHopLimit(t *testing.T) {
	dir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)

	// Missing trailing segments through a valid symlink resolve ancestor symlink and preserve tail.
	targetDir := filepath.Join(dir, "real-sub")
	require.NoError(t, os.MkdirAll(targetDir, 0o755))
	require.NoError(t, os.Symlink(targetDir, filepath.Join(dir, "link-sub")))

	resolved, err := RealpathAllowMissing(filepath.Join(dir, "link-sub", "new", "deep", "file.txt"))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(realDir, "real-sub", "new", "deep", "file.txt"), resolved)

	// Symlink cycle triggers ELOOP beyond 40 hops.
	loopA := filepath.Join(dir, "loopA")
	loopB := filepath.Join(dir, "loopB")
	require.NoError(t, os.Symlink(loopB, loopA))
	require.NoError(t, os.Symlink(loopA, loopB))
	_, err = RealpathAllowMissing(filepath.Join(loopA, "child.txt"))
	require.Error(t, err)

	// Chain of 41 symlinks exceeds MaxSymlinkHops (40).
	chainDir := filepath.Join(dir, "chain")
	require.NoError(t, os.MkdirAll(chainDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(chainDir, "l0"), []byte("end"), 0o644))
	for i := 1; i <= MaxSymlinkHops+2; i++ {
		require.NoError(t, os.Symlink(filepath.Join(chainDir, fmt.Sprintf("l%d", i-1)), filepath.Join(chainDir, fmt.Sprintf("l%d", i))))
	}
	_, err = RealpathAllowMissing(filepath.Join(chainDir, fmt.Sprintf("l%d", MaxSymlinkHops+1)))
	require.Error(t, err)
}

func TestTOCTOURaceSwapRejected(t *testing.T) {
	ctx := context.Background()
	for _, action := range []string{"read", "write"} {
		for _, swapLeaf := range []bool{false, true} {
			name := fmt.Sprintf("%s_swap_%s", action, map[bool]string{true: "leaf", false: "ancestor"}[swapLeaf])
			t.Run(name, func(t *testing.T) {
				_, workspace, _, outside := setupTrustedFixture(t)
				parent := filepath.Join(workspace, "parent")
				require.NoError(t, os.MkdirAll(parent, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(parent, "private.txt"), []byte("inside"), 0o644))

				swapped := false
				if swapLeaf {
					activeTestHooks = &testHooks{
						beforeOpenLeaf: func(leaf string) {
							if !swapped && leaf == "private.txt" {
								swapped = true
								_ = os.Rename(filepath.Join(parent, "private.txt"), filepath.Join(workspace, "held"))
								_ = os.Symlink(filepath.Join(outside, "private.txt"), filepath.Join(parent, "private.txt"))
							}
						},
					}
				} else {
					activeTestHooks = &testHooks{
						beforeOpenPart: func(part string) {
							if !swapped && part == "parent" {
								swapped = true
								_ = os.Rename(parent, filepath.Join(workspace, "held"))
								_ = os.Symlink(outside, parent)
							}
						},
					}
				}
				t.Cleanup(func() { activeTestHooks = nil })

				scope := Scope{Root: workspace, IgnoredNames: []string{".git"}}
				if action == "read" {
					_, err := ReadTrustedFile(ctx, scope, "parent/private.txt")
					require.True(t, IsNotFound(err), "expected 404 on race, got %v", err)
				} else {
					err := WriteTrustedFile(ctx, scope, "parent/private.txt", []byte("outside overwrite forbidden"))
					require.True(t, IsNotFound(err), "expected 404 on race, got %v", err)
				}
				got, err := os.ReadFile(filepath.Join(outside, "private.txt"))
				require.NoError(t, err)
				require.Equal(t, "outside sentinel", string(got))
			})
		}
	}
}

func TestOversizedWriteAndReadAndStreamingUpload(t *testing.T) {
	_, workspace, _, _ := setupTrustedFixture(t)
	ctx := context.Background()
	scope := Scope{Root: workspace}

	// Oversized WriteTrustedFile rejected before modifying target.
	big := make([]byte, MaxFileBytes+1)
	err := WriteTrustedFile(ctx, scope, "ordinary.txt", big)
	require.True(t, IsTooLarge(err))
	require.Contains(t, err.Error(), "32 MiB")
	var tErr *Error
	require.ErrorAs(t, err, &tErr)
	require.Equal(t, http.StatusRequestEntityTooLarge, tErr.StatusCode)
	got, err := os.ReadFile(filepath.Join(workspace, "ordinary.txt"))
	require.NoError(t, err)
	require.Equal(t, "ordinary", string(got))

	// Oversized stream upload over existing file leaves existing file untouched.
	_, err = WriteTrustedFileFromReader(ctx, scope, "ordinary.txt", bytes.NewReader([]byte("too-big-stream")), 5)
	require.True(t, IsTooLarge(err))
	got, err = os.ReadFile(filepath.Join(workspace, "ordinary.txt"))
	require.NoError(t, err)
	require.Equal(t, "ordinary", string(got))

	// Oversized stream upload for new file cleans up partial file.
	_, err = WriteTrustedFileFromReader(ctx, scope, "brand-new.txt", bytes.NewReader([]byte("too-big-stream")), 5)
	require.True(t, IsTooLarge(err))
	_, statErr := os.Stat(filepath.Join(workspace, "brand-new.txt"))
	require.True(t, os.IsNotExist(statErr))

	// Binary round-trip and oversized read (sparse 32 MiB + 1 file).
	bin := make([]byte, 256*1024)
	for i := range bin {
		bin[i] = byte(i % 256)
	}
	require.NoError(t, WriteTrustedFile(ctx, scope, "binary.dat", bin))
	readBack, err := ReadTrustedFile(ctx, scope, "binary.dat")
	require.NoError(t, err)
	require.Equal(t, bin, readBack)

	f, err := os.Create(filepath.Join(workspace, "oversize.dat"))
	require.NoError(t, err)
	require.NoError(t, f.Truncate(MaxFileBytes+1))
	require.NoError(t, f.Close())

	_, err = ReadTrustedFile(ctx, scope, "oversize.dat")
	require.True(t, IsTooLarge(err))
	require.Contains(t, err.Error(), "size limit")
}

func TestWritePermissionErrorMapsTo403WithPath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write 0444 files")
	}
	_, workspace, _, _ := setupTrustedFixture(t)
	ctx := context.Background()
	target := filepath.Join(workspace, "ordinary.txt")
	require.NoError(t, os.Chmod(target, 0o444))
	t.Cleanup(func() { _ = os.Chmod(target, 0o644) })

	err := WriteTrustedFile(ctx, Scope{Root: workspace}, "ordinary.txt", []byte("edited"))
	require.True(t, IsForbidden(err))
	var tErr *Error
	require.ErrorAs(t, err, &tErr)
	require.Equal(t, http.StatusForbidden, tErr.StatusCode)
	require.Equal(t, "ForbiddenException", tErr.ErrName)
	require.Equal(t, "EACCES: permission denied, write 'ordinary.txt'", tErr.Message)
}

func TestConcurrentScopesIsolation(t *testing.T) {
	_, workspace, repo, _ := setupTrustedFixture(t)
	ctx := context.Background()

	var wg sync.WaitGroup
	allowedCount := 0
	deniedCount := 0
	var mu sync.Mutex

	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var tr []string
			if idx%2 == 0 {
				tr = []string{repo}
			}
			b, err := ReadTrustedFile(ctx, Scope{Root: workspace, TrustedRoots: tr, IgnoredNames: []string{".git"}}, "linked-repo/source.txt")
			mu.Lock()
			defer mu.Unlock()
			if err == nil && string(b) == "repository" {
				allowedCount++
			} else if IsNotFound(err) {
				deniedCount++
			}
		}(i)
	}
	wg.Wait()
	require.Equal(t, 20, allowedCount)
	require.Equal(t, 20, deniedCount)

	// Empty file write and read.
	scope := Scope{Root: workspace, TrustedRoots: []string{repo}, IgnoredNames: []string{".git"}}
	require.NoError(t, WriteTrustedFile(ctx, scope, "empty.txt", []byte{}))
	empty, err := ReadTrustedFile(ctx, scope, "empty.txt")
	require.NoError(t, err)
	require.Empty(t, empty)
}

func TestCountTrustedFileLinesAndBinaryDetection(t *testing.T) {
	_, workspace, repo, _ := setupTrustedFixture(t)
	ctx := context.Background()
	scope := Scope{Root: workspace, TrustedRoots: []string{repo}, IgnoredNames: []string{".git", "node_modules"}}

	cases := map[string]struct {
		content string
		lines   int
	}{
		"empty.txt":    {"", 1},
		"one.txt":      {"one", 1},
		"trailing.txt": {"a\nb\n", 3},
		"multi.txt":    {"a\nb\nc", 3},
		"unicode.txt":  {"h\u00e9llo\n\u4e16\u754c\n", 3},
	}
	for name, tc := range cases {
		require.NoError(t, os.WriteFile(filepath.Join(workspace, name), []byte(tc.content), 0o644))
		res, err := CountTrustedFileLines(ctx, scope, name)
		require.NoError(t, err)
		require.Equal(t, tc.lines, res.Lines, name)
		require.False(t, res.Binary)
		require.False(t, res.Skipped)
	}

	// Large multi-chunk text file (5 MB, 50,000 newlines -> 50,001 lines).
	line := strings.Repeat("x", 99) + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "big.txt"), []byte(strings.Repeat(line, 50_000)), 0o644))
	res, err := CountTrustedFileLines(ctx, scope, "big.txt")
	require.NoError(t, err)
	require.Equal(t, 50_001, res.Lines)

	// Binary file -> lines 0, binary true.
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "image.bin"), []byte{1, 10, 0, 10, 10}, 0o644))
	res, err = CountTrustedFileLines(ctx, scope, "image.bin")
	require.NoError(t, err)
	require.Equal(t, LineCountResult{Lines: 0, Binary: true, Skipped: false}, res)
	require.True(t, IsBinary([]byte{1, 0, 2}))
	require.False(t, IsUTF8Text([]byte{1, 0, 2}))
	require.False(t, IsUTF8Text([]byte{0xff, 0xfe}))
	require.True(t, IsUTF8Text([]byte("hello \u4e16\u754c")))

	// Over 8 MiB -> lines 0, skipped true.
	huge := bytes.Repeat([]byte{'\n'}, 9*1024*1024)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "huge.txt"), huge, 0o644))
	res, err = CountTrustedFileLines(ctx, scope, "huge.txt")
	require.NoError(t, err)
	require.Equal(t, LineCountResult{Lines: 0, Binary: false, Skipped: true}, res)

	// Refuses every invalid path.
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".git", "config"), []byte("ignored"), 0o644))
	for _, bad := range []string{"../outside/private.txt", "escape.txt", "escape/private.txt", "broken", ".git/config", "/etc/hosts", "missing.txt", "linked-repo"} {
		_, err := CountTrustedFileLines(ctx, scope, bad)
		require.True(t, IsNotFound(err), "expected 404 for %q", bad)
	}
}

func TestOpenTrustedFileAndInspect(t *testing.T) {
	_, workspace, repo, _ := setupTrustedFixture(t)
	ctx := context.Background()
	scope := Scope{Root: workspace, TrustedRoots: []string{repo}, IgnoredNames: []string{".git"}}

	opened, err := OpenTrustedFile(ctx, scope, "linked-repo/source.txt")
	require.NoError(t, err)
	defer opened.Close()

	require.Equal(t, int64(len("repository")), opened.Size)
	buf := make([]byte, opened.Size)
	n, err := opened.File.Read(buf)
	require.NoError(t, err)
	require.Equal(t, "repository", string(buf[:n]))

	inspected, err := InspectTrustedFile(ctx, scope, "linked-repo/source.txt")
	require.NoError(t, err)
	require.Equal(t, opened.CanonicalPath, inspected)
}
