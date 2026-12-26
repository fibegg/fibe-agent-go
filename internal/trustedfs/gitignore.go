package trustedfs

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

// GitignoreFilter evaluates whether a relative path is ignored by `.gitignore` rules.
type GitignoreFilter interface {
	Ignores(relativePath string) bool
}

type emptyGitignoreFilter struct{}

func (emptyGitignoreFilter) Ignores(string) bool { return false }

// EmptyGitignoreFilter matches nothing.
var EmptyGitignoreFilter GitignoreFilter = emptyGitignoreFilter{}

type gitignoreRule struct {
	pattern *regexp.Regexp
	negated bool
	dirOnly bool
}

type gitignoreFilterImpl struct {
	rules []gitignoreRule
}

func (f *gitignoreFilterImpl) Ignores(relativePath string) bool {
	ignored, _ := f.match(relativePath, true)
	return ignored
}

func (f *gitignoreFilterImpl) match(relativePath string, directory bool) (ignored, matched bool) {
	for i := len(f.rules) - 1; i >= 0; i-- {
		rule := f.rules[i]
		if rule.dirOnly && !directory {
			continue
		}
		if rule.pattern.MatchString(relativePath) {
			return !rule.negated, true
		}
	}
	return false, false
}

type compositeGitignoreFilter struct {
	parent    GitignoreFilter
	local     GitignoreFilter
	directory string
}

// IgnoresEntry checks a known child of a directory during a tree walk. An
// excluded parent directory is never entered. For an admitted directory, its
// last matching local rule takes precedence over inherited rules.
func IgnoresEntry(filter GitignoreFilter, name string, directory bool) bool {
	switch f := filter.(type) {
	case *compositeGitignoreFilter:
		if local, ok := f.local.(*gitignoreFilterImpl); ok {
			if ignored, matched := local.match(name, directory); matched {
				return ignored
			}
		}
		return IgnoresEntry(f.parent, f.directory+"/"+name, directory)
	case *gitignoreFilterImpl:
		ignored, _ := f.match(name, directory)
		return ignored
	case nil:
		return false
	default:
		return filter.Ignores(name)
	}
}

func directoryGitignore(dir string, parent, local GitignoreFilter) GitignoreFilter {
	if local == nil {
		local = EmptyGitignoreFilter
	}
	if parent == nil || parent == EmptyGitignoreFilter {
		return local
	}
	return &compositeGitignoreFilter{parent: parent, local: local, directory: filepath.Base(dir)}
}

func (c *compositeGitignoreFilter) Ignores(relativePath string) bool {
	if c.parent.Ignores(relativePath) {
		return true
	}
	return c.local.Ignores(relativePath)
}

func escapeGlobSegment(s string) string {
	parts := strings.Split(s, "*")
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	return strings.Join(parts, "[^/]*")
}

func parseGitignoreLine(line string) (gitignoreRule, bool) {
	trimmed := strings.TrimRightFunc(line, unicode.IsSpace)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return gitignoreRule{}, false
	}

	negated := false
	if strings.HasPrefix(trimmed, "!") {
		negated = true
		trimmed = trimmed[1:]
	}

	trimmed = strings.TrimLeftFunc(trimmed, unicode.IsSpace)
	if trimmed == "" {
		return gitignoreRule{}, false
	}

	dirOnly := strings.HasSuffix(trimmed, "/")
	if dirOnly {
		trimmed = trimmed[:len(trimmed)-1]
	}
	if trimmed == "" {
		return gitignoreRule{}, false
	}

	hasSlash := strings.Contains(trimmed, "/")
	anchored := strings.HasPrefix(trimmed, "/")
	if anchored {
		trimmed = trimmed[1:]
	}

	var expr string
	if hasSlash || anchored {
		parts := strings.Split(trimmed, "**")
		for i, part := range parts {
			parts[i] = escapeGlobSegment(part)
		}
		expr = "^" + strings.Join(parts, ".*") + "(/|$)"
	} else {
		expr = "(^|/)" + escapeGlobSegment(trimmed) + "(/|$)"
	}

	re, err := regexp.Compile(expr)
	if err != nil {
		return gitignoreRule{}, false
	}
	return gitignoreRule{
		pattern: re,
		negated: negated,
		dirOnly: dirOnly,
	}, true
}

// ParseGitignore parses one directory's `.gitignore` content into a GitignoreFilter.
func ParseGitignore(content string) GitignoreFilter {
	lines := strings.Split(content, "\n")
	rules := make([]gitignoreRule, 0, len(lines))
	for _, line := range lines {
		if r, ok := parseGitignoreLine(line); ok {
			rules = append(rules, r)
		}
	}
	return &gitignoreFilterImpl{rules: rules}
}

// LoadGitignore reads `<dir>/.gitignore` via readFn (or os.ReadFile if nil) and merges
// it with parent (if non-nil and non-empty), matching gitignore-utils.ts.
func LoadGitignore(dir string, parent GitignoreFilter, readFn func(path string) (string, error)) GitignoreFilter {
	if readFn == nil {
		readFn = func(path string) (string, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			return string(b), nil
		}
	}

	content, err := readFn(filepath.Join(dir, ".gitignore"))
	if err != nil {
		return directoryGitignore(dir, parent, nil)
	}
	return directoryGitignore(dir, parent, ParseGitignore(content))
}
