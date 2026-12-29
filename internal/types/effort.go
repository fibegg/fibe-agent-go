package types

import "strings"

const (
	EffortAuto    = "auto"
	DefaultEffort = EffortAuto
)

var EffortOptions = []string{EffortAuto, "low", "medium", "high", "xhigh", "max"}

var EffortLabels = map[string]string{
	EffortAuto: "Auto",
	"low":      "Low",
	"medium":   "Medium",
	"high":     "High",
	"xhigh":    "X High",
	"max":      "Max",
}

// EffortOverride leaves Auto to the provider and preserves provider-specific levels.
func EffortOverride(value string) string {
	value = strings.TrimSpace(value)
	if strings.EqualFold(value, EffortAuto) {
		return ""
	}
	return value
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
