package trustedfs

import (
	"path/filepath"
	"strings"
)

// GeneratedWorkspaceNames matches generated-workspace-paths.ts.
// Directories with these names are pruned from tree listings, stats, folder reads,
// and file watchers, while remaining directly accessible via explicit file read/write.
var GeneratedWorkspaceNames = map[string]bool{
	"node_modules":  true,
	".git":          true,
	"build":         true,
	".gradle":       true,
	".expo":         true,
	".next":         true,
	"dist":          true,
	".cache":        true,
	"cache":         true,
	"caches":        true,
	".turbo":        true,
	".parcel-cache": true,
	"coverage":      true,
}

// IsGeneratedWorkspaceName reports whether a single path segment is a generated directory name.
func IsGeneratedWorkspaceName(name string) bool {
	return GeneratedWorkspaceNames[name]
}

// IsGeneratedWorkspacePath reports whether any segment of targetPath relative to root
// is a generated workspace directory name.
func IsGeneratedWorkspacePath(root, targetPath string) bool {
	rel, err := filepath.Rel(root, targetPath)
	if err != nil {
		return false
	}
	for _, seg := range strings.FieldsFunc(rel, func(r rune) bool { return r == '/' || r == '\\' }) {
		if IsGeneratedWorkspaceName(seg) {
			return true
		}
	}
	return false
}
