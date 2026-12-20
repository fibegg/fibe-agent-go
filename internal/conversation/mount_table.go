package conversation

import (
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/fibegg/fibe-agent-go/internal/stores"
)

const defaultMountInfoPath = "/proc/self/mountinfo"

var mountInfoOctalEscapeRe = regexp.MustCompile(`\\([0-7]{3})`)

// MountTable represents mounts visible to the current process for safe in-place erasure.
type MountTable struct {
	points  map[string]struct{}
	mounted map[string]struct{}
}

// IsMountPoint reports whether a mount is attached at this exact path.
func (mt MountTable) IsMountPoint(path string) bool {
	if len(mt.points) == 0 {
		return false
	}
	_, ok := mt.points[path]
	return ok
}

// IsMounted reports whether path shares a device:inode identity with any active mount point
// (catching bind-mount sources whose contents may be cleared but whose directory must remain).
func (mt MountTable) IsMounted(path string) bool {
	if len(mt.mounted) == 0 {
		return false
	}
	id, ok := stores.DevInoString(path)
	if !ok {
		return false
	}
	_, found := mt.mounted[id]
	return found
}

// unescapeMountInfoField unescapes space (\040), tab (\011), newline (\012), backslash (\134),
// and any other 3-digit octal escape sequences used in /proc/self/mountinfo.
func unescapeMountInfoField(field string) string {
	return mountInfoOctalEscapeRe.ReplaceAllStringFunc(field, func(match string) string {
		val, err := strconv.ParseInt(match[1:], 8, 32)
		if err != nil {
			return match
		}
		return string(rune(val))
	})
}

// ReadMountTable parses /proc/self/mountinfo (or mountInfoPath if non-empty).
// On systems without /proc (such as macOS), returns an empty MountTable.
func ReadMountTable(mountInfoPath string) MountTable {
	path := mountInfoPath
	if path == "" {
		path = defaultMountInfoPath
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return MountTable{}
	}
	return ParseMountTable(string(raw))
}

// ParseMountTable builds a MountTable from the text contents of /proc/self/mountinfo.
func ParseMountTable(text string) MountTable {
	points := make(map[string]struct{})
	mounted := make(map[string]struct{})
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, " ")
		if len(fields) <= 4 || fields[4] == "" {
			continue
		}
		point := unescapeMountInfoField(fields[4])
		points[point] = struct{}{}
		// A bind mount exposes the same dev:ino as its source directory/file.
		if id, ok := stores.DevInoString(point); ok {
			mounted[id] = struct{}{}
		}
	}
	return MountTable{
		points:  points,
		mounted: mounted,
	}
}
