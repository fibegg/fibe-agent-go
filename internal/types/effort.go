package types

import "strings"

const DefaultEffort = "max"

var EffortOptions = []string{"low", "medium", "high", "xhigh", "max"}

var EffortLabels = map[string]string{
	"low":    "Low",
	"medium": "Medium",
	"high":   "High",
	"xhigh":  "X High",
	"max":    "Max",
}

// NormalizeEffort returns the canonical lowercase effort value or "" if invalid.
func NormalizeEffort(value string) string {
	trimmed := strings.ToLower(strings.TrimSpace(value))
	for _, opt := range EffortOptions {
		if trimmed == opt {
			return opt
		}
	}
	return ""
}

// ResolveEffort returns NormalizeEffort(value) or fallback (defaulting to DefaultEffort).
func ResolveEffort(value string, fallback ...string) string {
	if norm := NormalizeEffort(value); norm != "" {
		return norm
	}
	if len(fallback) > 0 && fallback[0] != "" {
		return fallback[0]
	}
	return DefaultEffort
}
