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
	ignored := false
	for _, rule := range f.rules {
		if rule.pattern.MatchString(relativePath) {
			ignored = !rule.negated
		}
	}
	return ignored
}

type compositeGitignoreFilter struct {
	parent GitignoreFilter
	local  GitignoreFilter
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
		if parent != nil {
			return parent
		}
		return EmptyGitignoreFilter
	}

	local := ParseGitignore(content)
	if parent != nil && parent != EmptyGitignoreFilter {
		return &compositeGitignoreFilter{
			parent: parent,
			local:  local,
		}
	}
	return local
}
